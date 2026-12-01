package postgres

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// A direct-mode statement is watched for the end of its context only once it has
// waited for a while (cancel.go, prepareRead and watchPastBound). These tests say
// what that means from the outside: a statement that answers at once arms
// nothing; one that waits is watched; a cancel ends a waiting statement within a
// bounded time and leaves the conn usable for the next one.

// A statement that is answered at once under a context that can end arms no watch.
func TestAQuickStatementUnderACancellableContextArmsNoWatch(t *testing.T) {
	f := startSilentPG(t, 0)
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT 1"); err != nil { // dial
		t.Fatal(err)
	}
	var armed atomic.Int64
	count := func() { armed.Add(1) }
	testHookCtxWatchArmed.Store(&count)
	t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tctx, cancelT := context.WithTimeout(context.Background(), time.Hour)
	defer cancelT()
	const n = 50
	for range n {
		for _, ctx := range []context.Context{cctx, tctx} {
			if _, err := p.ExecContext(ctx, "SELECT 1"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := armed.Load(); got != 0 {
		t.Fatalf("%d quick statements under a context that can end armed the watch %d times, want none", 2*n, got)
	}
}

// execWithin runs p.ExecContext in a goroutine and fails the test if the call has
// not returned after 5 s, so that a call that hangs fails the test where it stands
// and does not wait for go test's own timeout.
func execWithin(ctx context.Context, t *testing.T, p *Pool, query string, args ...any) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := p.ExecContext(ctx, query, args...); done <- err }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%q did not return within 5 s", query)
		return nil
	}
}

// A statement that waits well past any bound (the backend sends nothing until a
// cancel reaches it) is watched: the watch is armed once, and a cancel that lands
// while it waits ends the call promptly with the context's error.
func TestAStatementThatWaitsIsWatched(t *testing.T) {
	f := startSilentPG(t, 0)
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT 1"); err != nil { // dial
		t.Fatal(err)
	}
	var armed atomic.Int64
	count := func() { armed.Add(1) }
	testHookCtxWatchArmed.Store(&count)
	t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	err := execWithin(ctx, t, p, "SELECT slow")
	took := time.Since(start)
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if took > 300*time.Millisecond {
		t.Fatalf("a cancel at 100 ms ended the call after %v", took)
	}
	if got := armed.Load(); got != 1 {
		t.Fatalf("the watch was armed %d times for one waiting statement, want 1", got)
	}
}

// A cancel that lands at any instant of a waiting statement ends the call with the
// context's error within a bounded time, and the next statement on the same conn
// is answered, and can be cancelled in turn.
func TestACancelAtAnyInstantEndsAWaitingStatementWithinABound(t *testing.T) {
	f := startSilentPG(t, 0)
	p := openDirectPool(t, f.addr)
	rng := rand.New(rand.NewSource(1))
	const slack = 250 * time.Millisecond // the bound of the watch plus a loaded runner
	for i := range 60 {
		ctx, cancel := context.WithCancel(context.Background())
		after := time.Duration(rng.Int63n(int64(6 * time.Millisecond)))
		time.AfterFunc(after, cancel)
		start := time.Now()
		err := execWithin(ctx, t, p, "SELECT slow")
		took := time.Since(start)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("iteration %d: got %v, want context.Canceled", i, err)
		}
		if took > after+slack {
			t.Fatalf("iteration %d: a cancel at %v ended the call after %v", i, after, took)
		}
		if _, err := p.ExecContext(context.Background(), "SELECT 1"); err != nil {
			t.Fatalf("iteration %d: the next statement: %v", i, err)
		}
	}
}

// withBound sets ctxWatchBound for one test.
func withBound(t *testing.T, d time.Duration) {
	t.Helper()
	old := ctxWatchBound
	ctxWatchBound = d
	t.Cleanup(func() { ctxWatchBound = old })
}

// partialPG is a backend for the interleavings that a cancel drain can start in:
//
//	SELECT hang      no byte until a CancelRequest reaches it; then 57014 + ReadyForQuery
//	SELECT partial   a RowDescription 500 us after the statement arrives, then as hang
//	anything else    a row at once
type partialPG struct {
	addr   string
	cancel chan struct{}
	done   chan struct{}
}

func startPartialPG(t *testing.T) *partialPG {
	t.Helper()
	f := &partialPG{cancel: make(chan struct{}, 8), done: make(chan struct{})}
	f.addr = startFakePG(t, f.serve)
	t.Cleanup(func() { close(f.done) })
	return f
}

func (f *partialPG) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	var lenBuf [4]byte
	if _, err := readFull(c, lenBuf[:]); err != nil {
		return
	}
	n := int(uint32(lenBuf[0])<<24 | uint32(lenBuf[1])<<16 | uint32(lenBuf[2])<<8 | uint32(lenBuf[3]))
	body := make([]byte, n-4)
	if _, err := readFull(c, body); err != nil {
		return
	}
	if n == 16 && int32(uint32(body[0])<<24|uint32(body[1])<<16|uint32(body[2])<<8|uint32(body[3])) == cancelRequestCode {
		select {
		case f.cancel <- struct{}{}:
		default:
		}
		return
	}
	if writeAuthOK(c) != nil || writeBackendKeyData(c, 7, 9) != nil || writeReadyForQuery(c, 'I') != nil {
		return
	}
	for {
		typ, payload, err := readMsg(c)
		if err != nil || typ == protocol.MsgTerminate {
			return
		}
		if typ != protocol.MsgQuery {
			continue
		}
		q := string(bytes.TrimRight(payload, "\x00"))
		switch q {
		case "SELECT hang", "SELECT partial":
			for len(f.cancel) > 0 { // a cancel that found the backend idle is dropped
				<-f.cancel
			}
			if q == "SELECT partial" {
				time.Sleep(500 * time.Microsecond)
				_ = writeMsg(c, protocol.BackendRowDescription, markerRowDesc())
			}
			select {
			case <-f.cancel:
			case <-f.done:
				return
			}
			_ = writeMsg(c, protocol.BackendErrorResponse, []byte("SERROR\x00VERROR\x00C57014\x00Mcanceling statement due to user request\x00\x00"))
			_ = writeReadyForQuery(c, 'I')
		default:
			_ = writeMsg(c, protocol.BackendRowDescription, markerRowDesc())
			_ = writeMsg(c, protocol.BackendDataRow, markerDataRow("ok"))
			_ = writeCommandComplete(c, "SELECT 1")
			_ = writeReadyForQuery(c, 'I')
		}
	}
}

// hangUntilCancelled runs "SELECT hang" under a context that is cancelled after
// the given time, and returns how long the call took after the cancel.
func hangUntilCancelled(t *testing.T, p *Pool, after time.Duration) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := p.ExecContext(ctx, "SELECT hang"); done <- err }()
	time.Sleep(after)
	at := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled statement returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("a statement cancelled after %v did not return within 5 s of the cancel", after)
	}
	return time.Since(at)
}

// The rolling deadline must not survive a cancel drain. The path: the context
// ends, bytes of the reply wake the read, the loop sees the ended context and
// starts the drain while the rolling deadline is still ahead; the drain clears the
// socket's deadline. A conn that went on believing the rolling deadline was still
// on the socket would give the next statement no wake and no watch, and a cancel
// of it would never be noticed. The bound is long here so that the rolling deadline
// is certainly still ahead when the drain starts.
func TestTheRollingDeadlineDoesNotSurviveACancelDrain(t *testing.T) {
	withBound(t, 400*time.Millisecond)
	f := startPartialPG(t)
	p := openDirectPool(t, f.addr)
	for i := range 4 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		time.AfterFunc(200*time.Microsecond, cancel)
		_, err := p.ExecContext(ctx, "SELECT partial")
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("iteration %d: the statement cancelled while its reply arrived returned %v", i, err)
		}
		d := hangUntilCancelled(t, p, 10*time.Millisecond)
		if d > 2*time.Second {
			t.Fatalf("iteration %d: the next statement noticed its cancel after %v", i, d)
		}
	}
}

// The same for the reader that COPY runs on the conn: it sets deadlines of its own
// and clears the last one, and the statement after it must still be watched.
func TestTheRollingDeadlineDoesNotSurviveACopy(t *testing.T) {
	withBound(t, 400*time.Millisecond)
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	for i := range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		if _, err := marker(ctx, p, "a"); err != nil { // leaves the rolling deadline on the socket
			t.Fatal(err)
		}
		cancel()
		cctx, ccancel := context.WithCancel(context.Background())
		h := func(string) { time.Sleep(30 * time.Millisecond); ccancel() }
		f.afterReply.Store(&h)
		err := p.CopyTo(cctx, "SELECT copyout", func([]byte) error { return nil })
		f.afterReply.Store(nil)
		ccancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("iteration %d: CopyTo returned %v", i, err)
		}
		sctx, scancel := context.WithTimeout(context.Background(), time.Hour)
		time.AfterFunc(10*time.Millisecond, scancel)
		done := make(chan error, 1)
		go func() { _, err := p.ExecContext(sctx, "SELECT slow"); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("iteration %d: the statement after the COPY returned %v", i, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: the statement after the COPY, cancelled after 10 ms, did not return within 5 s", i)
		}
	}
}

// A statement under no context clears a rolling deadline an earlier statement left
// on the socket, so that it does not wake on it for nothing.
func TestABackgroundStatementClearsTheRollingDeadline(t *testing.T) {
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	l := logReadDeadlines(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if _, err := marker(ctx, p, "a"); err != nil {
		t.Fatal(err)
	}
	if got := l.describe(time.Time{}); !sameStrings(got, []string{"roll"}) {
		t.Fatalf("a quick statement under a timeout set %v, want the rolling deadline only", got)
	}
	if _, err := marker(context.Background(), p, "b"); err != nil {
		t.Fatal(err)
	}
	if got := l.describe(time.Time{}); !sameStrings(got, []string{"roll", "zero"}) {
		t.Fatalf("a statement under no context after it left %v, want the rolling deadline, then a clear", got)
	}
	if _, err := marker(context.Background(), p, "c"); err != nil {
		t.Fatal(err)
	}
	if got := l.describe(time.Time{}); len(got) != 2 {
		t.Fatalf("a second statement under no context set a deadline again: %v", got)
	}
}

// The rolling deadline is refreshed only when less than half the bound is left: quick
// statements under one context put it on the socket once.
func TestQuickStatementsSetTheRollingDeadlineOnce(t *testing.T) {
	withBound(t, 400*time.Millisecond)
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	l := logReadDeadlines(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	for i := range 20 {
		if _, err := marker(ctx, p, "q"); err != nil {
			t.Fatalf("statement %d: %v", i, err)
		}
	}
	if got := l.describe(time.Time{}); !sameStrings(got, []string{"roll"}) {
		t.Fatalf("20 quick statements under one context set %v, want the rolling deadline once", got)
	}
}

// A statement that takes less than half the bound is never watched, whenever in the
// life of the rolling deadline it starts: the deadline is refreshed before it can
// expire in the middle of one.
func TestAStatementShorterThanHalfTheBoundIsNeverWatched(t *testing.T) {
	withBound(t, 200*time.Millisecond)
	f := startSilentPG(t, 0)
	f.slowDelay = 60 * time.Millisecond
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT 1"); err != nil { // dial
		t.Fatal(err)
	}
	var armed atomic.Int64
	count := func() { armed.Add(1) }
	testHookCtxWatchArmed.Store(&count)
	t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := range 12 { // back to back: starts at 0, 60, 120 ms, ... across several lives of the deadline
		if _, err := p.ExecContext(ctx, "SELECT slow"); err != nil {
			t.Fatalf("statement %d: %v", i, err)
		}
	}
	if got := armed.Load(); got != 0 {
		t.Fatalf("statements of 60 ms under a bound of 200 ms armed the watch %d times, want none", got)
	}
}

// The documentation of the Pool says 2 ms.
func TestTheBoundIsTwoMilliseconds(t *testing.T) {
	if ctxWatchBound != 2*time.Millisecond {
		t.Fatalf("ctxWatchBound = %v: the Context section of the Pool documentation says 2 ms", ctxWatchBound)
	}
}

// A statement under no context clears the rolling deadline from the socket and must
// leave the conn knowing it: the next statement under a context is watched.
func TestTheRollingDeadlineDoesNotSurviveAStatementUnderNoContext(t *testing.T) {
	withBound(t, 400*time.Millisecond)
	f := startPartialPG(t)
	p := openDirectPool(t, f.addr)
	for i := range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		if _, err := p.ExecContext(ctx, "SELECT 1"); err != nil { // leaves the rolling deadline
			t.Fatal(err)
		}
		cancel()
		if _, err := p.ExecContext(context.Background(), "SELECT 2"); err != nil { // clears it
			t.Fatal(err)
		}
		if d := hangUntilCancelled(t, p, 10*time.Millisecond); d > 2*time.Second {
			t.Fatalf("iteration %d: the statement after one under no context noticed its cancel after %v", i, d)
		}
	}
}

// A conn that sat idle past the rolling deadline serves a statement under any
// context.
func TestAnIdleConnServesAnyContextAfterTheRollingDeadlineExpired(t *testing.T) {
	withBound(t, 5*time.Millisecond)
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	type kv struct{}
	for i := range 30 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		if got, err := marker(ctx, p, "a"); err != nil || got != "a" {
			t.Fatalf("iteration %d: %q, %v", i, got, err)
		}
		cancel()
		time.Sleep(8 * time.Millisecond) // past the rolling deadline
		var next context.Context
		var cancel2 context.CancelFunc = func() {}
		switch i % 3 {
		case 0:
			next = context.Background()
		case 1:
			next = context.WithValue(context.Background(), kv{}, 1)
		default:
			next, cancel2 = context.WithCancel(context.Background())
		}
		if got, err := marker(next, p, "b"); err != nil || got != "b" {
			t.Fatalf("iteration %d: the statement after the idle pause: %q, %v", i, got, err)
		}
		cancel2()
	}
}

// What the bound means for the caller. A cancel that lands inside it is noticed at
// the latest when the bound ends.
func TestACancelInsideTheBoundIsNoticedWhenTheBoundEnds(t *testing.T) {
	withBound(t, 60*time.Millisecond)
	f := startPartialPG(t)
	p := openDirectPool(t, f.addr)
	d := hangUntilCancelled(t, p, 5*time.Millisecond)
	if d > 60*time.Millisecond+250*time.Millisecond {
		t.Fatalf("a cancel inside a bound of 60 ms was noticed after %v", d)
	}
}

// A statement that finishes inside the window in which a cancel is not yet noticed
// returns its result: a result that arrived is a result.
func TestAStatementThatFinishesInsideTheBoundReturnsItsResult(t *testing.T) {
	withBound(t, 400*time.Millisecond)
	f := startSilentPG(t, 0)
	f.slowDelay = 30 * time.Millisecond
	p := openDirectPool(t, f.addr)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(5*time.Millisecond, cancel)
	_, err := p.ExecContext(ctx, "SELECT slow")
	cancel()
	if err != nil {
		t.Fatalf("a statement that finished inside the bound after its context was cancelled returned %v, want its result", err)
	}
	if _, err := p.ExecContext(context.Background(), "SELECT 1"); err != nil {
		t.Fatalf("the next statement: %v", err)
	}
}

// A deadline is not delayed by the bound. With a bound far longer than the
// deadline, the socket carries the context's deadline, and the call ends at it, not
// at the bound; with a bound shorter than the deadline, the watch armed once the
// statement has waited ends it at the deadline. Both for the standard library's
// timer context and for a value context over one (which takes the socket's
// deadline instead of the context's own timer).
func TestADeadlineIsNotDelayedByTheBound(t *testing.T) {
	const slack = 300 * time.Millisecond // a timer's lateness on a loaded runner
	type kv struct{}
	f := startPartialPG(t)
	p := openDirectPool(t, f.addr)
	for _, tc := range []struct {
		name  string
		bound time.Duration
		d     time.Duration
	}{
		{"inside a long bound, 30 ms", 1500 * time.Millisecond, 30 * time.Millisecond},
		{"inside a long bound, 200 ms", 1500 * time.Millisecond, 200 * time.Millisecond},
		{"beyond the bound, 300 ms", 100 * time.Millisecond, 300 * time.Millisecond},
	} {
		for _, wrapped := range []bool{false, true} {
			name := tc.name
			if wrapped {
				name += ", under a value context"
			}
			t.Run(name, func(t *testing.T) {
				withBound(t, tc.bound)
				timer, cancel := context.WithTimeout(context.Background(), tc.d)
				defer cancel()
				ctx := timer
				if wrapped {
					ctx = context.WithValue(timer, kv{}, 1)
				}
				dl, _ := ctx.Deadline()
				err := execWithin(ctx, t, p, "SELECT hang")
				ended := time.Now()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("got %v, want context.DeadlineExceeded", err)
				}
				if ended.Before(dl) || ended.Sub(dl) >= slack {
					t.Fatalf("a deadline of %v with a bound of %v ended the call %v after it", tc.d, tc.bound, ended.Sub(dl))
				}
			})
		}
	}
}

// Every read deadline on a direct conn's socket is set through the methods that
// keep the rolling-deadline flag true only while the socket carries it
// (cancel.go: setReadDeadline, setCtxDeadline, rollDeadline), apart from the three
// places listed here, each of which cannot leave the flag wrong.
func TestEveryReadDeadlineIsSetThroughTheMethods(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{
		"_ = tcp.SetReadDeadline(t)",                                       // setCtxReadDeadline, the callback's and the methods' one call
		"_ = c.tcp.SetReadDeadline(t)",                                     // setReadDeadline
		"_ = c.tcp.SetReadDeadline(time.Now().Add(50 * time.Millisecond))", // the COPY reader's own loop, flag off from startDirectReader on
		"_ = b.c.tcp.SetDeadline(time.Now())",                              // startupBound.abort: the conn is failed
		"_ = conn.SetDeadline(deadline)",                                   // sendCancelRequest: another socket
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(bytes.NewReader(data))
		for n := 1; sc.Scan(); n++ {
			line := strings.TrimSpace(sc.Text())
			if strings.HasPrefix(line, "//") || (!strings.Contains(line, ".SetReadDeadline(") && !strings.Contains(line, ".SetDeadline(")) {
				continue
			}
			ok := false
			for _, a := range allowed {
				if line == a {
					ok = true
				}
			}
			if !ok {
				t.Errorf("%s:%d sets a read deadline outside setReadDeadline, setCtxDeadline and rollDeadline: %s", name, n, line)
			}
		}
	}
}

// twoTripPG is a backend that answers the extended protocol in rounds, each ended by
// a Sync. A write with arguments (UPDATE ... $1) that the conn has not prepared takes
// two rounds in one call, as the driver prepares and caches it: Parse + Describe +
// Sync, then Bind + Execute + Sync.
//
//	the prepare round   answered after prepareDelay
//	the execute round   of a statement whose text contains "hang": no byte until a
//	                    CancelRequest reaches it; then 57014 + ReadyForQuery. Of any
//	                    other: answered at once
type twoTripPG struct {
	addr         string
	prepareDelay time.Duration
	syncs        atomic.Int64
	// executing is signalled each time an execute round that hangs begins.
	executing chan struct{}
	cancel    chan struct{}
	done      chan struct{}
}

func startTwoTripPG(t *testing.T, prepareDelay time.Duration) *twoTripPG {
	t.Helper()
	f := &twoTripPG{prepareDelay: prepareDelay, executing: make(chan struct{}, 16), cancel: make(chan struct{}, 8), done: make(chan struct{})}
	f.addr = startFakePG(t, f.serve)
	t.Cleanup(func() { close(f.done) })
	return f
}

func twoTripCstr(b []byte) (string, []byte) {
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		return string(b), nil
	}
	return string(b[:i]), b[i+1:]
}

func (f *twoTripPG) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	var lenBuf [4]byte
	if _, err := readFull(c, lenBuf[:]); err != nil {
		return
	}
	n := int(binary.BigEndian.Uint32(lenBuf[:]))
	body := make([]byte, n-4)
	if _, err := readFull(c, body); err != nil {
		return
	}
	if n == 16 && int32(binary.BigEndian.Uint32(body[:4])) == cancelRequestCode {
		select {
		case f.cancel <- struct{}{}:
		default:
		}
		return
	}
	if writeAuthOK(c) != nil || writeBackendKeyData(c, 7, 9) != nil || writeReadyForQuery(c, 'I') != nil {
		return
	}
	stmts := map[string]string{} // statement name -> text
	var out []byte
	add := func(typ byte, payload []byte) {
		out = append(out, typ, 0, 0, 0, 0)
		binary.BigEndian.PutUint32(out[len(out)-4:], uint32(4+len(payload)))
		out = append(out, payload...)
	}
	var bound string // text of the statement of the last Bind of this round
	for {
		typ, payload, err := readMsg(c)
		if err != nil || typ == protocol.MsgTerminate {
			return
		}
		switch typ {
		case protocol.MsgParse:
			name, rest := twoTripCstr(payload)
			text, _ := twoTripCstr(rest)
			stmts[name] = text
			add(protocol.BackendParseComplete, nil)
		case protocol.MsgDescribe:
			add(protocol.BackendParameterDesc, []byte{0, 1, 0, 0, 0, 23})
			add(protocol.BackendNoData, nil)
		case protocol.MsgBind:
			_, rest := twoTripCstr(payload)
			name, _ := twoTripCstr(rest)
			bound = stmts[name]
			add(protocol.BackendBindComplete, nil)
		case protocol.MsgExecute:
			add(protocol.BackendCommandComplete, append([]byte("SELECT 0"), 0))
		case protocol.MsgSync:
			f.syncs.Add(1)
			switch {
			case bound == "": // the prepare round
				select {
				case <-time.After(f.prepareDelay):
				case <-f.done:
					return
				}
			case strings.Contains(bound, "hang"):
				for len(f.cancel) > 0 {
					<-f.cancel
				}
				select {
				case f.executing <- struct{}{}:
				default:
				}
				if len(out) > 0 {
					_, _ = c.Write(out)
					out = out[:0]
				}
				select {
				case <-f.cancel:
				case <-f.done:
					return
				}
				_ = writeMsg(c, protocol.BackendErrorResponse, []byte("SERROR\x00VERROR\x00C57014\x00Mcanceling statement due to user request\x00\x00"))
			}
			add(protocol.BackendReadyForQuery, []byte{'I'})
			_, _ = c.Write(out)
			out = out[:0]
			bound = ""
		}
	}
}

// A call with two rounds, each slower than the bound, is watched in the second round
// as in the first. A cancel during the second round ends the call: inside the bound
// of that round at the latest when the bound ends, after it at once.
func TestACancelDuringTheSecondOfTwoSlowRoundsEndsTheCall(t *testing.T) {
	const bound = 50 * time.Millisecond
	withBound(t, bound)
	f := startTwoTripPG(t, 3*bound) // the prepare round is slower than the bound
	p := openDirectPool(t, f.addr)
	// The setup: an ordinary statement with an argument takes two rounds.
	before := f.syncs.Load()
	if err := execWithin(context.Background(), t, p, "UPDATE ok SET v = $1 /*setup*/", 1); err != nil {
		t.Fatal(err)
	}
	if got := f.syncs.Load() - before; got != 2 {
		t.Fatalf("a statement with an argument took %d rounds, the test needs 2", got)
	}
	for i, tc := range []struct {
		name  string
		after time.Duration // into the second round
		max   time.Duration // the call must end within this after the cancel
	}{
		{"inside the bound of the second round", 10 * time.Millisecond, bound + 250*time.Millisecond},
		{"after the bound of the second round", 3 * bound, 250 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := p.ExecContext(ctx, fmt.Sprintf("UPDATE hang SET v = $1 /*%d*/", i), 1); done <- err }()
			select {
			case <-f.executing:
			case <-time.After(5 * time.Second):
				t.Fatal("the second round never began")
			}
			time.Sleep(tc.after)
			at := time.Now()
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want context.Canceled", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("a cancel during the second round did not end the call within 5 s")
			}
			if took := time.Since(at); took > tc.max {
				t.Fatalf("a cancel %v into the second round ended the call after %v, want within %v", tc.after, took, tc.max)
			}
			if err := execWithin(context.Background(), t, p, "UPDATE ok SET v = $1 /*next*/", 1); err != nil {
				t.Fatalf("the next statement: %v", err)
			}
		})
	}
}

// A deadline that falls inside the second of two slow rounds is not delayed: the call
// ends at the deadline, inside the bound of that round (the socket's deadline) and
// after it (the watch). For the standard library's timer context and a value context.
func TestADeadlineInsideTheSecondOfTwoSlowRoundsIsNotDelayed(t *testing.T) {
	const bound = 50 * time.Millisecond
	const slack = 300 * time.Millisecond
	const prepare = 3 * bound
	withBound(t, bound)
	f := startTwoTripPG(t, prepare)
	p := openDirectPool(t, f.addr)
	type kv struct{}
	n := 0
	for _, tc := range []struct {
		name string
		d    time.Duration // from the start of the call
	}{
		{"inside the bound of the second round", prepare + bound/3},
		{"after the bound of the second round", prepare + 3*bound},
	} {
		for _, wrapped := range []bool{false, true} {
			name := tc.name
			if wrapped {
				name += ", under a value context"
			}
			t.Run(name, func(t *testing.T) {
				n++
				timer, cancel := context.WithTimeout(context.Background(), tc.d)
				defer cancel()
				ctx := timer
				if wrapped {
					ctx = context.WithValue(timer, kv{}, 1)
				}
				dl, _ := ctx.Deadline()
				err := execWithin(ctx, t, p, fmt.Sprintf("UPDATE hang SET v = $1 /*d%d*/", n), 1)
				ended := time.Now()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("got %v, want context.DeadlineExceeded", err)
				}
				if ended.Before(dl) || ended.Sub(dl) >= slack {
					t.Fatalf("a deadline of %v ended the call %v after it", tc.d, ended.Sub(dl))
				}
			})
		}
	}
}
