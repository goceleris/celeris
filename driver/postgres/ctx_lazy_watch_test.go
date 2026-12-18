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
	"runtime"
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
//
// The bound is longBound here (withBound): what is asserted is that a statement
// answered inside the bound arms nothing, not how fast a loaded machine answers;
// with the default 2 ms a runner that did not run the client for 2 ms between the
// write and the reply would make a quick statement a waiting one.
func TestAQuickStatementUnderACancellableContextArmsNoWatch(t *testing.T) {
	withBound(t, longBound)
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

// allStacks is the stack of every goroutine, for a test that fails because a call did
// not return: what the statement's goroutine, and the backend's, were waiting in.
func allStacks() []byte {
	buf := make([]byte, 1<<20)
	return buf[:runtime.Stack(buf, true)]
}

// goStatement runs fn, a statement of the test, on a goroutine of its own and returns
// a channel that is closed when it has ended. The test does not end before it has:
// a cleanup, registered here and so run before the ones registered earlier (those
// that restore a package variable such as withBound's, and close the pool and the
// backend), calls stop (it ends the statement's context, and releases whatever
// holds it) and waits for the goroutine. A test that fails with its statement still
// inside the driver would otherwise restore ctxWatchBound under it, and the race
// detector would report that on top of the failure.
func goStatement(t *testing.T, stop func(), fn func()) <-chan struct{} {
	t.Helper()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		fn()
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-exited:
		case <-time.After(2 * time.Minute): // a failure only: the statement ends by the context, or by the cancel drain's own 30 s
			t.Error("a statement of the test was still running 2 minutes after its context ended")
		}
	})
	return exited
}

// execWithin runs p.ExecContext in a goroutine and fails the test if the call has
// not returned after 5 s, so that a call that hangs fails the test where it stands
// and does not wait for go test's own timeout.
func execWithin(ctx context.Context, t *testing.T, p *Pool, query string, args ...any) error {
	t.Helper()
	done := make(chan error, 1)
	goStatement(t, func() {}, func() { _, err := p.ExecContext(ctx, query, args...); done <- err })
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%q did not return within 5 s\n%s", query, allStacks())
		return nil
	}
}

// A statement that waits well past any bound (the backend sends nothing until a
// cancel reaches it) is watched: the watch is armed once, and a cancel that lands
// while it waits ends the call promptly with the context's error. The cancel is
// made by the arming of the watch (testHookCtxWatchArmed), so it lands while the
// statement waits and the watch is armed, whatever the speed of the machine: a
// timer would land before the statement was sent, or before the watch was armed,
// on a machine that did not run the client for as long as the timer.
func TestAStatementThatWaitsIsWatched(t *testing.T) {
	f := startSilentPG(t, 0)
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT 1"); err != nil { // dial
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var armed atomic.Int64
	cancelOnArm := func() {
		armed.Add(1)
		cancel()
	}
	testHookCtxWatchArmed.Store(&cancelOnArm)
	t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
	err := execWithin(ctx, t, p, "SELECT slow")
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if got := armed.Load(); got != 1 {
		t.Fatalf("the watch was armed %d times for one waiting statement, want 1", got)
	}
}

// A cancel that lands at any instant of a waiting statement ends the call with the
// context's error, and the next statement on the same conn is answered, and can be
// cancelled in turn.
//
// The instant is the point of this test: a cancel 0 to 6 ms after the backend
// received the statement, on both sides of the 2 ms bound, so that the cancel is
// noticed by the check before the read, by the read's timeout on the bound, or by
// the watch. It is a timer, counted from the event of the backend's receipt (so that
// it cannot land before the statement is sent). What is asserted is that the call
// ends: a statement that is never woken fails after 5 s (execWithin). How soon after
// the cancel it ends is asserted by TestACancelInsideTheBoundIsNoticedWhenTheBoundEnds,
// with a bound that is long compared to what a stalled runner adds.
func TestACancelAtAnyInstantEndsAWaitingStatementWithinABound(t *testing.T) {
	f := startSilentPG(t, 0)
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil { // dial and startup, not under a context that ends
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	for i := range 60 {
		ctx, cancel := context.WithCancel(context.Background())
		after := time.Duration(rng.Int63n(int64(6 * time.Millisecond)))
		go func() {
			select {
			case <-f.slowSeen:
				time.Sleep(after)
				cancel()
			case <-f.done:
			}
		}()
		err := execWithin(ctx, t, p, "SELECT slow")
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("iteration %d: got %v, want context.Canceled", i, err)
		}
		if _, err := p.ExecContext(context.Background(), "SELECT 1"); err != nil {
			t.Fatalf("iteration %d: the next statement: %v", i, err)
		}
	}
}

// longBound is a bound that no statement of a test comes near: the tests that
// assert what a statement answered INSIDE the bound does or does not do use it, so
// that they depend on no timer. It is shorter than the hour of the deadlines some of
// them use, as a deadline inside the bound is put on the socket as it is.
const longBound = 10 * time.Minute

// withBound sets ctxWatchBound for one test, and puts the test in the rolling-deadline
// mode (rollingReadDeadline true) whatever the platform's default: a test that
// sets a bound asserts the behaviour of the bound, which exists in that mode only
// (Windows runs the other one in production: ctx_norolling_test.go).
func withBound(t *testing.T, d time.Duration) {
	t.Helper()
	withRolling(t, true)
	old := ctxWatchBound
	ctxWatchBound = d
	t.Cleanup(func() { ctxWatchBound = old })
}

// partialPG is a backend for the interleavings that a cancel drain can start in:
//
//	SELECT hang      no byte until a CancelRequest of its own conn reaches it; then
//	                 57014 + ReadyForQuery
//	SELECT partial   a RowDescription 500 us after the statement arrives, then as hang
//	anything else    a row at once
//
// A CancelRequest is routed to the conn whose key it carries (fakeSessions), and one
// that reaches the backend before it has read the statement waits for it and cancels
// it: it is never dropped. A conn that the client closes ends its goroutine.
//
// seen receives one value each time "SELECT hang" or "SELECT partial" has been
// received, before the backend answers it or waits for a cancel (a value that finds
// it full is dropped).
type partialPG struct {
	addr string
	keys fakeSessions
	seen chan struct{}
	done chan struct{}
}

func startPartialPG(t *testing.T) *partialPG {
	t.Helper()
	f := &partialPG{seen: make(chan struct{}, 16), done: make(chan struct{})}
	f.addr = startFakePG(t, f.serve)
	t.Cleanup(func() { close(f.done) })
	return f
}

func (f *partialPG) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	c := &pushConn{Conn: conn}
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
		f.keys.deliver(cancelKey(body))
		return
	}
	pid, secret, tokens := f.keys.open()
	defer f.keys.close(pid)
	if writeAuthOK(c) != nil || writeBackendKeyData(c, pid, secret) != nil || writeReadyForQuery(c, 'I') != nil {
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
			select {
			case f.seen <- struct{}{}:
			default:
			}
			if q == "SELECT partial" {
				time.Sleep(500 * time.Microsecond)
				_ = writeMsg(c, protocol.BackendRowDescription, markerRowDesc())
			}
			gone, stop := c.watchClose()
			select {
			case <-tokens:
			case <-gone:
				return
			case <-f.done:
				return
			}
			stop()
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

// hangUntilCancelled runs "SELECT hang" under a context that is cancelled when the
// backend has received the statement (an event, not a timer), and returns how long
// the call took after the cancel.
func hangUntilCancelled(t *testing.T, f *partialPG, p *Pool) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	goStatement(t, cancel, func() { _, err := p.ExecContext(ctx, "SELECT hang"); done <- err })
	select {
	case <-f.seen:
	case <-time.After(5 * time.Second): // a failure only
		t.Fatalf("the backend did not receive the statement within 5 s\n%s", allStacks())
	}
	at := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled statement returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("a cancelled statement did not return within 5 s of the cancel\n%s", allStacks())
	}
	return time.Since(at)
}

// cancelWhenSeen cancels when the backend has received a statement: the cancel lands
// while the statement is in flight, whatever the speed of the machine.
func cancelWhenSeen(f *partialPG, cancel context.CancelFunc) {
	go func() {
		select {
		case <-f.seen:
			cancel()
		case <-f.done:
		}
	}()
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
	if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil { // dial and startup, not under a context that ends
		t.Fatal(err)
	}
	for i := range 4 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cancelWhenSeen(f, cancel) // the cancel lands while the statement's reply (500 us after it arrives) is on its way
		_, err := p.ExecContext(ctx, "SELECT partial")
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("iteration %d: the statement cancelled while its reply arrived returned %v", i, err)
		}
		d := hangUntilCancelled(t, f, p)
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
		h := func(string) { ccancel() } // the backend has sent the rows and waits: the cancel lands now
		f.afterReply.Store(&h)
		err := p.CopyTo(cctx, "SELECT copyout", func([]byte) error { return nil })
		f.afterReply.Store(nil)
		ccancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("iteration %d: CopyTo returned %v", i, err)
		}
		sctx, scancel := context.WithTimeout(context.Background(), time.Hour)
		// the cancel lands when the backend has the statement and waits for it
		hs := func(q string) {
			if q == "waiting" {
				scancel()
			}
		}
		f.afterReply.Store(&hs)
		done := make(chan error, 1)
		goStatement(t, scancel, func() { _, err := p.ExecContext(sctx, "SELECT slow"); done <- err })
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("iteration %d: the statement after the COPY returned %v", i, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: the statement after the COPY, cancelled while it waited, did not return within 5 s\n%s", i, allStacks())
		}
		f.afterReply.Store(nil)
		scancel()
	}
}

// A statement under no context clears a rolling deadline an earlier statement left
// on the socket, so that it does not wake on it for nothing.
func TestABackgroundStatementClearsTheRollingDeadline(t *testing.T) {
	withBound(t, longBound) // a statement answered inside the bound: see TestAQuickStatementUnderACancellableContextArmsNoWatch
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
	// The deadline is refreshed once half the bound has passed: with longBound the
	// 20 statements are inside the first half unless the client did not run for 5
	// minutes.
	withBound(t, longBound)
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
	// A statement starts with at least half the bound (300 ms) left on the rolling
	// deadline and takes 60 ms: it is watched only if the client was kept from
	// reading its reply for 240 ms more.
	withBound(t, 600*time.Millisecond)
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
		t.Fatalf("statements of 60 ms under a bound of 600 ms armed the watch %d times, want none", got)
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
		if d := hangUntilCancelled(t, f, p); d > 2*time.Second {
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
	if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil { // dial and startup, not under a context that ends
		t.Fatal(err)
	}
	d := hangUntilCancelled(t, f, p)
	if d > 60*time.Millisecond+250*time.Millisecond {
		t.Fatalf("a cancel inside a bound of 60 ms was noticed after %v", d)
	}
}

// A statement that finishes inside the window in which a cancel is not yet noticed
// returns its result: a result that arrived is a result.
//
// The order of events is made by events, and no timer is in it. The conn is dialled
// and started up by a call under context.Background() first, so that no dial is
// under the context (a cancel that lands during the dial ends the call before any
// statement is sent, which is correct and is not what this test is about). The
// context is cancelled when the backend reports that it has received the statement,
// and the backend answers only when the test has cancelled the context (slowGate):
// so the cancel lands while the statement is in flight and before its reply, on any
// machine. The bound is longBound (10 minutes): the cancel is noticed only if the read
// times out on the rolling deadline before the reply is read, which would take a
// client that did not run for the 10 minutes.
//
// One instant is not covered by the backend's report: the client writes the
// statement and only then reaches the check of its context that precedes its first
// read (driveDirect, the top of the loop), and a client that loses the CPU between
// the two lets the backend report, and the cancel land, before that check. The call
// then returns context.Canceled at once, which is correct (the context had ended
// before the statement was waited for), and the attempt did not have its premise.
// Such an attempt is told by its outcome and is made again; the test fails if none
// of 100 attempts returned the result, which is what a conn that notices a cancel
// at once does in every one of them.
func TestAStatementThatFinishesInsideTheBoundReturnsItsResult(t *testing.T) {
	withBound(t, longBound)
	f := startSilentPG(t, 0)
	f.slowGate = make(chan struct{}, 1)
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil { // dial and startup
		t.Fatal(err)
	}
	const attempts = 100
	var cancelled int
	for range attempts {
		ctx, cancel := context.WithCancel(context.Background())
		landed := make(chan struct{})
		go func() {
			defer close(landed)
			select {
			case <-f.slowSeen:
				cancel()
				f.slowGate <- struct{}{} // the backend answers now that the cancel has landed
			case <-f.done:
			}
		}()
		_, err := p.ExecContext(ctx, "SELECT slow")
		select {
		case <-landed:
		case <-time.After(5 * time.Second): // a failure only
			t.Fatalf("the backend reported no statement\n%s", allStacks())
		}
		cancel()
		if _, nerr := p.ExecContext(context.Background(), "SELECT 1"); nerr != nil {
			t.Fatalf("the next statement: %v", nerr)
		}
		switch {
		case err == nil:
			return // the cancel landed while the statement was in flight, and the result came
		case errors.Is(err, context.Canceled):
			cancelled++ // the cancel landed before the client began to wait: another attempt
		default:
			t.Fatalf("a statement whose context was cancelled while it was in flight returned %v, want its result", err)
		}
	}
	t.Fatalf("a statement that finished inside the bound after its context was cancelled returned context canceled in %d of %d attempts, want its result", cancelled, attempts)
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
	if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil { // dial and startup, not under a deadline
		t.Fatal(err)
	}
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
//	the prepare round   answered after prepareDelay; of a statement whose text
//	                    contains "hang" and when prepareGate is set: answered when a
//	                    value is sent on prepareGate, and not before
//	the execute round   of a statement whose text contains "hang": no byte until a
//	                    CancelRequest reaches it; then 57014 + ReadyForQuery. Of any
//	                    other: answered at once
type twoTripPG struct {
	addr         string
	prepareDelay time.Duration
	prepareGate  chan struct{}
	syncs        atomic.Int64
	// executing is signalled each time an execute round that hangs begins.
	executing chan struct{}
	keys      fakeSessions
	done      chan struct{}
}

func startTwoTripPG(t *testing.T, prepareDelay time.Duration) *twoTripPG {
	t.Helper()
	f := &twoTripPG{prepareDelay: prepareDelay, executing: make(chan struct{}, 16), done: make(chan struct{})}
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

func (f *twoTripPG) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	c := &pushConn{Conn: conn}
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
		f.keys.deliver(cancelKey(body))
		return
	}
	pid, secret, tokens := f.keys.open()
	defer f.keys.close(pid)
	if writeAuthOK(c) != nil || writeBackendKeyData(c, pid, secret) != nil || writeReadyForQuery(c, 'I') != nil {
		return
	}
	stmts := map[string]string{} // statement name -> text
	var out []byte
	add := func(typ byte, payload []byte) {
		out = append(out, typ, 0, 0, 0, 0)
		binary.BigEndian.PutUint32(out[len(out)-4:], uint32(4+len(payload)))
		out = append(out, payload...)
	}
	var bound string  // text of the statement of the last Bind of this round
	var parsed string // text of the statement of the last Parse of this round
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
			parsed = text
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
				// A cancel that reaches the backend during this round finds nothing to
				// cancel (the round is not a statement that can be), and is spent.
				if f.prepareGate != nil && strings.Contains(parsed, "hang") {
					select {
					case <-f.prepareGate:
					case <-f.done:
						return
					}
				} else {
					select {
					case <-time.After(f.prepareDelay):
					case <-f.done:
						return
					}
				}
				for len(tokens) > 0 {
					<-tokens
				}
			case strings.Contains(bound, "hang"):
				select {
				case f.executing <- struct{}{}:
				default:
				}
				if len(out) > 0 {
					_, _ = c.Write(out)
					out = out[:0]
				}
				gone, stop := c.watchClose()
				select {
				case <-tokens:
				case <-gone:
					return
				case <-f.done:
					return
				}
				stop()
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
//
// The order of events is made by events. The prepare round of the statement is
// answered when its watch has been armed (the hook of the arming sends on
// prepareGate), which is what makes it slower than the bound on any machine; the
// cancel of the first case lands when the backend reports that the second round
// began, and that of the second when the watch of the second round has been armed.
// What remains of time is the bound itself, the thing under test: the second case
// waits for the read of the second round to time out on it, and the first must end
// within the bound plus 250 ms of its cancel.
func TestACancelDuringTheSecondOfTwoSlowRoundsEndsTheCall(t *testing.T) {
	const bound = 50 * time.Millisecond
	withBound(t, bound)
	f := startTwoTripPG(t, 0)
	f.prepareGate = make(chan struct{}, 1)
	p := openDirectPool(t, f.addr)
	armedCh := make(chan struct{}, 16)
	onArm := func() {
		select {
		case armedCh <- struct{}{}:
		default:
		}
		select {
		case f.prepareGate <- struct{}{}:
		default:
		}
	}
	testHookCtxWatchArmed.Store(&onArm)
	t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
	// The setup: an ordinary statement with an argument takes two rounds.
	before := f.syncs.Load()
	if err := execWithin(context.Background(), t, p, "UPDATE ok SET v = $1 /*setup*/", 1); err != nil {
		t.Fatal(err)
	}
	if got := f.syncs.Load() - before; got != 2 {
		t.Fatalf("a statement with an argument took %d rounds, the test needs 2", got)
	}
	for i, tc := range []struct {
		name       string
		afterArmed bool          // the cancel lands when the second round is watched, not when it begins
		max        time.Duration // the call must end within this after the cancel
	}{
		{"inside the bound of the second round", false, bound + 250*time.Millisecond},
		{"after the bound of the second round", true, 250 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for len(f.prepareGate) > 0 { // the arming of the previous call's second round
				<-f.prepareGate
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			goStatement(t, cancel, func() { _, err := p.ExecContext(ctx, fmt.Sprintf("UPDATE hang SET v = $1 /*%d*/", i), 1); done <- err })
			select {
			case <-f.executing:
			case <-time.After(5 * time.Second): // a failure only
				t.Fatalf("the second round never began\n%s", allStacks())
			}
			if tc.afterArmed {
				for len(armedCh) > 0 { // the arming of the first round, which came before the second began
					<-armedCh
				}
				select {
				case <-armedCh:
				case <-time.After(5 * time.Second): // a failure only
					t.Fatalf("the second round was never watched\n%s", allStacks())
				}
			}
			at := time.Now()
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want context.Canceled", err)
				}
			case <-time.After(5 * time.Second): // a failure only
				t.Fatalf("a cancel during the second round did not end the call within 5 s\n%s", allStacks())
			}
			if took := time.Since(at); took > tc.max {
				t.Fatalf("a cancel during the second round ended the call after %v, want within %v", took, tc.max)
			}
			for len(armedCh) > 0 {
				<-armedCh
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
	// dial and startup, and the first of two rounds of a statement with an argument,
	// not under a deadline: this backend does not answer a statement without one
	if err := execWithin(context.Background(), t, p, "UPDATE ok SET v = $1 /*setup*/", 1); err != nil {
		t.Fatal(err)
	}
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
