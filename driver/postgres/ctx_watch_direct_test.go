package postgres

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// markerPG is a backend whose every reply carries the marker of its own
// statement, so that a crossed reply (the answer of one statement handed to the
// next one on the conn) and a conn that is not clean are visible, which a reply
// that is the same for every statement hides. Like a real backend it acts on a
// CancelRequest only while a statement is running (one that waits for it); a cancel
// that reaches an idle backend is dropped. A CancelRequest is routed to the conn whose
// key it carries (fakeSessions), a cancel that reaches the backend after it has read
// a statement that waits is not lost whenever it arrives, and a conn that the client
// closes ends its goroutine. Statements:
//
//	SELECT <x>         one row, x, at once
//	SELECT slow        no byte until a cancel; then 57014 + ReadyForQuery
//	SELECT drip        a RowDescription and a row, then as slow
//	SELECT drip2       as drip, with one more row 80 ms after the first, and the
//	                   57014 drainDelay after the cancel
//	SELECT draindelay  as slow, but the 57014 comes drainDelay after the cancel
//	SELECT copyout     CopyOutResponse and a few CopyData rows, then as slow
//	COPY ... FROM STDIN  CopyInResponse, then it reads CopyData until CopyDone or
//	                     CopyFail, and answers the way a backend does (57014 after
//	                     a CopyFail), or when a cancel arrives
type markerPG struct {
	addr       string
	drainDelay time.Duration
	// cancelHold: how long the cancel socket stays open after the request (a
	// backend's exit); the client waits for the close.
	cancelHold time.Duration

	// onQuery and afterReply run on the backend's goroutine: when a statement
	// reaches it (before any reply) and after its reply was written (for a
	// statement that waits for a cancel: when it is waiting).
	onQuery    atomic.Pointer[func(q string)]
	afterReply atomic.Pointer[func(q string)]
	// onCancel runs on the goroutine of a cancel request once the request has been
	// delivered to its session, before its socket is closed.
	onCancel atomic.Pointer[func()]

	mu       sync.Mutex
	log      []string
	sessions int
	cancels  int
	keys     fakeSessions
	done     chan struct{}
}

func startMarkerPG(t *testing.T) *markerPG {
	t.Helper()
	f := &markerPG{done: make(chan struct{})}
	f.keys.dropIdle = true
	f.addr = startFakePG(t, f.serve)
	t.Cleanup(func() { close(f.done) })
	return f
}

func (f *markerPG) record(ev string) {
	f.mu.Lock()
	f.log = append(f.log, ev)
	f.mu.Unlock()
}

func (f *markerPG) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *markerPG) has(ev string) bool {
	for _, e := range f.events() {
		if e == ev {
			return true
		}
	}
	return false
}

func (f *markerPG) sessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions
}

func (f *markerPG) cancelCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancels
}

// waitCancel blocks until a cancel of this conn reaches the backend (one that
// arrived since the statement was read is already there), and reports false when the
// conn ends first.
func (f *markerPG) waitCancel(c *pushConn, tokens <-chan struct{}) bool {
	gone, stop := c.watchClose()
	if h := f.afterReply.Load(); h != nil {
		(*h)("waiting")
	}
	select {
	case <-tokens:
		stop()
		return true
	case <-gone:
		return false
	case <-f.done:
		return false
	}
}

func (f *markerPG) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	c := &pushConn{Conn: conn}
	var lenBuf [4]byte
	if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
		return
	}
	n := int(binary.BigEndian.Uint32(lenBuf[:]))
	if n < 8 {
		return
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(c, body); err != nil {
		return
	}
	if n == 16 && int32(binary.BigEndian.Uint32(body[0:4])) == cancelRequestCode {
		f.mu.Lock()
		f.cancels++
		f.mu.Unlock()
		f.record("cancel-request")
		f.keys.deliver(cancelKey(body))
		if h := f.onCancel.Load(); h != nil {
			(*h)()
		}
		if f.cancelHold > 0 {
			select {
			case <-time.After(f.cancelHold):
			case <-f.done:
			}
		}
		f.record("cancel-closed")
		return
	}
	f.mu.Lock()
	f.sessions++
	f.mu.Unlock()
	pid, secret, tokens := f.keys.open()
	defer f.keys.close(pid)
	if writeAuthOK(c) != nil || writeBackendKeyData(c, pid, secret) != nil || writeReadyForQuery(c, 'I') != nil {
		return
	}
	// end: the statement is over, the backend is idle, and a cancel that came for it
	// and was not needed is spent
	end := func() {
		f.keys.setBusy(pid, false)
		for len(tokens) > 0 {
			<-tokens
		}
	}
	for {
		typ, payload, err := readMsg(c)
		if err != nil || typ == protocol.MsgTerminate {
			return
		}
		if typ != protocol.MsgQuery {
			continue
		}
		f.keys.setBusy(pid, true)
		q := string(bytes.TrimRight(payload, "\x00"))
		f.record("query:" + q)
		if h := f.onQuery.Load(); h != nil {
			(*h)(q)
		}
		switch {
		case q == "SELECT slow", q == "SELECT drip", q == "SELECT drip2", q == "SELECT draindelay":
			if q == "SELECT drip" || q == "SELECT drip2" {
				_ = writeMsg(c, protocol.BackendRowDescription, markerRowDesc())
				_ = writeMsg(c, protocol.BackendDataRow, markerDataRow("partial"))
			}
			if q == "SELECT drip2" {
				// more bytes 80 ms later: the blocked read returns then
				select {
				case <-time.After(80 * time.Millisecond):
				case <-f.done:
					return
				}
				_ = writeMsg(c, protocol.BackendDataRow, markerDataRow("more"))
			}
			if !f.waitCancel(c, tokens) {
				return
			}
			if q == "SELECT draindelay" || q == "SELECT drip2" {
				select {
				case <-time.After(f.drainDelay):
				case <-f.done:
					return
				}
			}
			f.writeCancelled(c)
			end()
		case q == "SELECT copyout":
			_ = writeMsg(c, protocol.BackendCopyOutResponse, []byte{0, 0, 1, 0, 0})
			for i := range 3 {
				_ = writeMsg(c, protocol.BackendCopyData, fmt.Appendf(nil, "row%d\n", i))
			}
			if !f.waitCancel(c, tokens) {
				return
			}
			f.writeCancelled(c)
			end()
		case len(q) > 4 && q[:4] == "COPY" && bytes.Contains([]byte(q), []byte("FROM STDIN")):
			if !f.serveCopyIn(c, tokens) {
				return
			}
			end()
		default:
			marker := q
			if len(q) > 7 && q[:7] == "SELECT " {
				marker = q[7:]
			}
			_ = writeMsg(c, protocol.BackendRowDescription, markerRowDesc())
			_ = writeMsg(c, protocol.BackendDataRow, markerDataRow(marker))
			_ = writeCommandComplete(c, "SELECT 1")
			_ = writeReadyForQuery(c, 'I')
			end()
			if h := f.afterReply.Load(); h != nil {
				(*h)(q)
			}
		}
	}
}

func (f *markerPG) writeCancelled(c net.Conn) {
	_ = writeMsg(c, protocol.BackendErrorResponse, []byte("SERROR\x00VERROR\x00C57014\x00Mcanceling statement due to user request\x00\x00"))
	_ = writeReadyForQuery(c, 'I')
}

// serveCopyIn runs a COPY FROM STDIN: it reads the client's frames until CopyDone
// (CommandComplete), CopyFail (57014) or a cancel. It reports whether the session
// goes on.
func (f *markerPG) serveCopyIn(c net.Conn, tokens <-chan struct{}) bool {
	_ = writeMsg(c, protocol.BackendCopyInResponse, []byte{0, 0, 1, 0, 0})
	if h := f.afterReply.Load(); h != nil {
		(*h)("copyin")
	}
	frames := make(chan byte, 64)
	go func() {
		defer close(frames)
		for {
			typ, _, err := readMsg(c)
			if err != nil {
				return
			}
			frames <- typ
			if typ == protocol.MsgCopyDone || typ == protocol.MsgCopyFail {
				return
			}
		}
	}()
	for {
		select {
		case <-tokens:
			f.writeCancelled(c)
			// the reader goroutine still takes the frames the client sends until
			// it ends its copy; wait for it
			for range frames {
			}
			return true
		case typ, ok := <-frames:
			if !ok {
				return false
			}
			switch typ {
			case protocol.MsgCopyDone:
				_ = writeCommandComplete(c, "COPY 1")
				_ = writeReadyForQuery(c, 'I')
				return true
			case protocol.MsgCopyFail:
				f.writeCancelled(c)
				return true
			}
		case <-f.done:
			return false
		}
	}
}

func markerRowDesc() []byte {
	var b []byte
	b = binary.BigEndian.AppendUint16(b, 1)
	b = append(b, "m\x00"...)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint32(b, 25) // text
	b = binary.BigEndian.AppendUint16(b, 0xffff)
	b = binary.BigEndian.AppendUint32(b, 0xffffffff)
	b = binary.BigEndian.AppendUint16(b, 0)
	return b
}

func markerDataRow(v string) []byte {
	var b []byte
	b = binary.BigEndian.AppendUint16(b, 1)
	b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
	return append(b, v...)
}

// watchdog runs fn and fails the test, with the stacks of every goroutine, when
// it does not return within d.
func watchdog(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		t.Fatalf("watchdog: %s did not return within %v\n%s", what, d, buf)
	}
}

func openMarkerPool(t *testing.T, f *markerPG) *Pool {
	t.Helper()
	return openDirectPool(t, f.addr)
}

// marker runs "SELECT <want>" on a background context and returns the marker the
// backend answered with (the statement's own).
func marker(ctx context.Context, p *Pool, want string) (string, error) {
	rows, err := p.QueryContext(ctx, "SELECT "+want)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	var got string
	n := 0
	for rows.Next() {
		if err := rows.Scan(&got); err != nil {
			return "", err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if n != 1 {
		return "", fmt.Errorf("%d rows, want 1", n)
	}
	return got, nil
}

// requireCleanOrReplaced is the postcondition of every cancel point: the conn is
// either CLEAN (the same session, and the next statement returns ITS OWN marker,
// with no deadline of the old context on the socket) or CLOSED AND REPLACED (a
// session more, the same marker check). Never a third state.
func requireCleanOrReplaced(t *testing.T, f *markerPG, p *Pool, sessionsBefore int, wantReplaced bool) {
	t.Helper()
	var got string
	var err error
	watchdog(t, 10*time.Second, "the statement after the cancel", func() {
		got, err = marker(context.Background(), p, "next-statement")
	})
	if err != nil {
		t.Fatalf("the statement after the cancelled one failed (a stale deadline, a crossed reply or a conn left half-drained): %v", err)
	}
	if got != "next-statement" {
		t.Fatalf("the next statement returned %q, not its own marker (a crossed reply)", got)
	}
	s := f.sessionCount()
	switch {
	case wantReplaced && s != sessionsBefore+1:
		t.Fatalf("sessions = %d, want %d: the conn was to be discarded and replaced (%v)", s, sessionsBefore+1, f.events())
	case !wantReplaced && s != sessionsBefore:
		t.Fatalf("sessions = %d, want %d: the conn was to be reused (%v)", s, sessionsBefore, f.events())
	}
	c, err := p.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer p.release(c)
	if c.cw.stop != nil {
		t.Fatal("a context watch is still armed on an idle conn")
	}
}

// A cancel at each point of a statement's life, on a direct Pool, by Exec and by
// Query: the call ends with the context's error (or, for the points after the
// statement's end, with a result) and the conn is clean or replaced.
func TestDirectCancelAtEachPointOfAStatement(t *testing.T) {
	for _, stmt := range []string{"exec", "query"} {
		run := func(ctx context.Context, p *Pool, q string) error {
			if stmt == "exec" {
				_, err := p.ExecContext(ctx, q)
				return err
			}
			rows, err := p.QueryContext(ctx, q)
			if err != nil {
				return err
			}
			for rows.Next() {
			}
			err = rows.Err()
			_ = rows.Close()
			return err
		}
		t.Run(stmt+"/before-send", func(t *testing.T) {
			f := startMarkerPG(t)
			p := openMarkerPool(t, f)
			if _, err := marker(context.Background(), p, "warm"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := run(ctx, p, "SELECT slow")
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if f.has("query:SELECT slow") {
				t.Fatalf("a statement of a context that had ended was sent: %v", f.events())
			}
			requireCleanOrReplaced(t, f, p, 1, false)
		})
		t.Run(stmt+"/while-the-server-works", func(t *testing.T) {
			f := startMarkerPG(t)
			p := openMarkerPool(t, f)
			if _, err := marker(context.Background(), p, "warm"); err != nil {
				t.Fatal(err)
			}
			// The start is read before the cancel's timer starts, so a pause of
			// the runner between the two cannot shorten el (#1659).
			start := time.Now()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			time.AfterFunc(80*time.Millisecond, cancel)
			var err error
			watchdog(t, 5*time.Second, "the cancelled statement", func() { err = run(ctx, p, "SELECT slow") })
			if ctx.Err() == nil {
				t.Fatalf("returned (%v) before the cancel", err)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if el := time.Since(start); el < 60*time.Millisecond {
				t.Fatalf("returned after %v, before the cancel", el)
			}
			if !f.has("cancel-request") {
				t.Fatalf("no CancelRequest reached the backend: the statement is still running there (%v)", f.events())
			}
			requireCleanOrReplaced(t, f, p, 1, false)
		})
		t.Run(stmt+"/mid-result", func(t *testing.T) {
			f := startMarkerPG(t)
			p := openMarkerPool(t, f)
			if _, err := marker(context.Background(), p, "warm"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// the backend has sent the first row when it cancels the context
			h := func(string) { time.Sleep(20 * time.Millisecond); cancel() }
			f.afterReply.Store(&h)
			var err error
			watchdog(t, 5*time.Second, "the cancelled statement", func() { err = run(ctx, p, "SELECT drip") })
			f.afterReply.Store(nil)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			requireCleanOrReplaced(t, f, p, 1, false)
		})
		t.Run(stmt+"/during-the-drain", func(t *testing.T) {
			// The deadline ends the statement; the backend takes 300 ms to answer
			// the cancel; cancel() of the same context at 100 ms, in the middle of
			// the drain, must not touch the drain.
			f := startMarkerPG(t)
			f.drainDelay = 300 * time.Millisecond
			p := openMarkerPool(t, f)
			if _, err := marker(context.Background(), p, "warm"); err != nil {
				t.Fatal(err)
			}
			// The start is read before the context's timer starts, so a pause
			// of the runner between the two cannot shorten el (#1659).
			start := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			dl, _ := ctx.Deadline()
			time.AfterFunc(100*time.Millisecond, cancel)
			var err error
			watchdog(t, 5*time.Second, "the cancelled statement", func() { err = run(ctx, p, "SELECT draindelay") })
			if early := time.Until(dl); early > 0 {
				t.Fatalf("returned %v before the ctx deadline (err = %v)", early, err)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", err)
			}
			if el := time.Since(start); el < 250*time.Millisecond {
				t.Fatalf("returned after %v: the drain (300 ms) was cut short", el)
			}
			requireCleanOrReplaced(t, f, p, 1, false)
		})
		t.Run(stmt+"/after-ReadyForQuery", func(t *testing.T) {
			// The backend answers and the context ends right after: the call
			// returns a result or the context's error, and either way the conn is
			// clean for the next statement.
			f := startMarkerPG(t)
			p := openMarkerPool(t, f)
			if _, err := marker(context.Background(), p, "warm"); err != nil {
				t.Fatal(err)
			}
			for i := range 200 {
				ctx, cancel := context.WithCancel(context.Background())
				h := func(q string) {
					if q == fmt.Sprintf("SELECT late%d", i) {
						cancel()
					}
				}
				f.afterReply.Store(&h)
				err := run(ctx, p, fmt.Sprintf("SELECT late%d", i))
				f.afterReply.Store(nil)
				cancel()
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("iteration %d: err = %v", i, err)
				}
				if got, err := marker(context.Background(), p, fmt.Sprintf("n%d", i)); err != nil || got != fmt.Sprintf("n%d", i) {
					t.Fatalf("iteration %d: the next statement returned %q, %v", i, got, err)
				}
			}
			requireCleanOrReplaced(t, f, p, f.sessionCount(), false)
		})
	}
}

// A callback of the context watch held in flight across the end of the statement:
// the call does not return before the callback has run to its end, and the deadline
// it set is cleared, so the next statement on the conn is not poisoned. The held
// callback is the one case in which stopping the watch fails (the context ended
// first), so this is the test of the wait.
//
// The order of events is made by events, and no timer or bound is in it. The watch is
// armed once a statement has waited past the bound (ctxWatchBound), and the backend
// holds the statement's reply back until the watch has been armed (the hook of the
// arming), so the callback is registered when the context ends. The callback is
// held (testHookCtxWatch) from the moment it signals that it has started until the
// test releases it. In the first case the backend ends the context itself when the
// watch has been armed and answers when the callback has started, so that the
// callback is in flight when the reply is written. Even then the callback is not
// certain to start: the context's Err is set (and Done closed) before the context
// reaches the callback's registration, and a statement that sees Err at the top of
// driveDirect's loop in between stops the watch (stop() returns true), settles
// nothing and goes to the cancel drain. The backend therefore also answers when the
// cancel request reaches it (that request is sent only after the watch is settled,
// and a callback that started is held until the test releases it, so a cancel
// request before "started" means the watch was stopped), and the attempt, which
// must return the context's error on a clean conn, is made again (#1592). In the
// second the context ends as the reply is written, and whether the callback has
// started before the statement's end stops the watch is a race of the two: such an
// attempt is told by what happened (the call returned with no callback started: the
// watch was stopped, nothing to wait for) and made again, up to 200 times. When the callback
// is in flight the call must still be waiting for it when the reply is written (it is
// waited for a short while to see that it does not return, a window that can only
// make the check pass without checking, never fail), and returns once the callback
// is released.
func TestDirectCancelWatchCallbackInFlightAcrossTheStatementsEnd(t *testing.T) {
	for _, tc := range []struct {
		name        string
		beforeReply bool // the context ends before the reply is written, not as it is written
	}{
		{"cancel-before-the-reply", true},
		{"cancel-after-the-reply", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startMarkerPG(t)
			p := openMarkerPool(t, f)
			if _, err := marker(context.Background(), p, "warm"); err != nil {
				t.Fatal(err)
			}
			armedCh := make(chan struct{}, 4)
			onArm := func() {
				select {
				case armedCh <- struct{}{}:
				default:
				}
			}
			testHookCtxWatchArmed.Store(&onArm)
			t.Cleanup(func() {
				testHookCtxWatchArmed.Store(nil)
				testHookCtxWatch.Store(nil)
				f.onQuery.Store(nil)
				f.afterReply.Store(nil)
				f.onCancel.Store(nil)
			})
			for attempt := 0; ; attempt++ {
				if attempt == 200 {
					t.Fatal("no attempt put the callback in flight across the end of the statement")
				}
				for len(armedCh) > 0 {
					<-armedCh
				}
				ctx, cancel := context.WithCancel(context.Background())
				started := make(chan struct{})
				release := make(chan struct{})
				rel := sync.OnceFunc(func() { close(release) })
				t.Cleanup(rel)
				hold := func() { close(started); <-release }
				testHookCtxWatch.Store(&hold)
				cancelSeen := make(chan struct{})
				onCancel := sync.OnceFunc(func() { close(cancelSeen) })
				f.onCancel.Store(&onCancel)
				onQuery := func(q string) {
					if q != "SELECT held" {
						return
					}
					select {
					case <-armedCh:
					case <-time.After(5 * time.Second): // a failure only: the checks below report it
						return
					}
					if tc.beforeReply {
						cancel()
						select {
						case <-started:
						case <-cancelSeen: // the statement saw the end first and stopped the watch
						case <-time.After(5 * time.Second): // a failure only
						}
					}
				}
				f.onQuery.Store(&onQuery)
				if !tc.beforeReply {
					afterReply := func(q string) {
						if q == "SELECT held" {
							cancel()
						}
					}
					f.afterReply.Store(&afterReply)
				}
				done := make(chan error, 1)
				goStatement(t, func() { cancel(); rel() }, func() { _, err := p.ExecContext(ctx, "SELECT held"); done <- err })
				var err error
				select {
				case err = <-done:
					cancel()
					if err != nil && !errors.Is(err, context.Canceled) {
						t.Fatalf("err = %v", err)
					}
					if tc.beforeReply {
						// The watch was stopped after the context ended and before the
						// end reached the callback: the call must have taken the cancel
						// drain and returned the context's error.
						select {
						case <-cancelSeen:
						default:
							t.Fatal("the context ended with the watch armed, no callback started, and no cancel was sent")
						}
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("the watch was stopped and the cancel sent, but err = %v", err)
						}
					}
					requireCleanOrReplaced(t, f, p, 1, false)
					continue // the watch was stopped: another attempt
				case <-started:
				case <-time.After(5 * time.Second): // a failure only
					t.Fatalf("the statement neither returned nor had its callback start\n%s", allStacks())
				}
				select {
				case <-done:
					rel()
					t.Fatal("the call returned before the held callback had run to its end: it could run during the next statement")
				case <-time.After(100 * time.Millisecond): // a window that can only make this check pass without checking
				}
				rel()
				select {
				case err = <-done:
				case <-time.After(5 * time.Second): // a failure only
					t.Fatalf("the call did not return after the callback was released\n%s", allStacks())
				}
				cancel()
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v", err)
				}
				requireCleanOrReplaced(t, f, p, 1, false)
				return
			}
		})
	}
}

// The callback of the watch is in flight (it sleeps 100 ms) when the loop of
// driveDirect first sees the ended context, and the cancel drain begins: the
// context ends 40 ms into a statement whose second packet arrives at 80 ms, so
// the read returns at 80 ms with the callback still asleep until about 140 ms.
// settleCtxWatch at the top of cancelDrainDirect waits for it BEFORE the drain
// sets its own read deadline; a callback that ran after that would replace the
// drain's deadline with "now", the drain would fail and the conn would be
// discarded (sessions would be 2).
func TestDirectCancelWatchCallbackInFlightWhenTheDrainBegins(t *testing.T) {
	f := startMarkerPG(t)
	f.drainDelay = 200 * time.Millisecond // the drain outlasts the callback's remaining sleep
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	var ran atomic.Int64
	hold := func() { ran.Add(1); time.Sleep(100 * time.Millisecond) }
	testHookCtxWatch.Store(&hold)
	t.Cleanup(func() { testHookCtxWatch.Store(nil) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := func(q string) {
		if q == "SELECT drip2" {
			time.AfterFunc(40*time.Millisecond, cancel)
		}
	}
	f.onQuery.Store(&h)
	var err error
	start := time.Now()
	watchdog(t, 5*time.Second, "the cancelled statement", func() { _, err = p.ExecContext(ctx, "SELECT drip2") })
	el := time.Since(start)
	f.onQuery.Store(nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if ran.Load() != 1 {
		t.Fatalf("the callback ran %d times, want 1", ran.Load())
	}
	if el < 130*time.Millisecond {
		t.Fatalf("returned after %v: the call did not wait for the callback (held until ~140 ms)", el)
	}
	requireCleanOrReplaced(t, f, p, 1, false)
}

// The context ends around the instant the reply arrives, 20,000 times, so that
// the callback of the watch, the read and the end of the statement race. After
// each statement the next one, on a background context, returns ITS OWN marker; no
// statement fails but with the context's error. Whether the conn was reused or
// replaced is logged, not asserted.
//
// A third of the iterations (mode 0) end the context from the backend after the
// statement has arrived and the watch is armed (gated on testHookCtxWatchArmed, so
// the order does not depend on how the runner schedules the two goroutines) and
// before the reply is written: stopping the watch then almost always fails, so the
// callback runs and settleCtxWatch must wait for it. The other two thirds (the
// context ends right after the reply, and 10 us after) are the free race. Every
// iteration is asserted for correctness (own marker, only the context's error);
// the number of callbacks is logged, and only a sanity floor is asserted (see the
// end). The earlier form of this test asserted that half of ALL iterations ran the
// callback, which is a race outcome (about 45% in a loaded linux container) and
// failed the test without a bug.
func TestDirectStaleCancelNeverPoisonsTheNextStatement(t *testing.T) {
	iters := 20000
	if testing.Short() {
		iters = 2000
	}
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	var ran atomic.Int64
	count := func() { ran.Add(1) }
	testHookCtxWatch.Store(&count)
	t.Cleanup(func() { testHookCtxWatch.Store(nil) })
	armedCh := make(chan struct{}, 1)
	armed := func() {
		select {
		case armedCh <- struct{}{}:
		default:
		}
	}
	testHookCtxWatchArmed.Store(&armed)
	t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
	var cur atomic.Pointer[context.CancelFunc]
	var mode atomic.Int64
	var gateTimedOut atomic.Bool
	// What the backend does for the statement it is serving is fixed when the
	// statement reaches it: the backend finishes the reply (afterReply) while the
	// client is already starting the next iteration, so reading cur or mode there
	// would act on the next statement.
	type plan struct {
		cf   context.CancelFunc
		mode int64
	}
	var serving atomic.Pointer[plan]
	onQuery := func(q string) {
		cf := cur.Load()
		if cf == nil { // the innocent statement: a background context, never armed
			serving.Store(nil)
			return
		}
		pl := &plan{cf: *cf, mode: mode.Load()}
		serving.Store(pl)
		if pl.mode == 0 {
			select {
			case <-armedCh:
			case <-time.After(10 * time.Second):
				gateTimedOut.Store(true)
			}
			pl.cf()
		}
	}
	afterReply := func(q string) {
		pl := serving.Load()
		if pl == nil {
			return
		}
		switch pl.mode {
		case 1:
			pl.cf()
		case 2:
			spin(10 * time.Microsecond)
			pl.cf()
		}
	}
	f.onQuery.Store(&onQuery)
	f.afterReply.Store(&afterReply)
	var cancelled, succeeded, other, gated, gatedRan int
	var firstOther error
	fail := func(err error) {
		other++
		if firstOther == nil {
			firstOther = err
		}
	}
	watchdog(t, 280*time.Second, "the stale-cancel loop", func() {
		for i := range iters {
			mode.Store(int64(i % 3))
			select { // an arming left over from the previous iteration
			case <-armedCh:
			default:
			}
			ctx, cancel := context.WithCancel(context.Background())
			cur.Store(&cancel)
			want := fmt.Sprintf("a%d", i)
			before := ran.Load()
			got, err := marker(ctx, p, want)
			cancel()
			switch {
			case err == nil && got == want:
				succeeded++
			case errors.Is(err, context.Canceled):
				cancelled++
			default:
				fail(fmt.Errorf("iteration %d: got %q, %v", i, got, err))
			}
			if i%3 == 0 {
				gated++
				if ran.Load() > before {
					gatedRan++
				}
			}
			cur.Store(nil)
			// the innocent statement
			want = fmt.Sprintf("b%d", i)
			got, err = marker(context.Background(), p, want)
			if err != nil || got != want {
				fail(fmt.Errorf("iteration %d: the next statement returned %q, %v (want %q)", i, got, err, want))
				break
			}
		}
	})
	t.Logf("%d iterations: %d returned a result, %d the context's error; the callback ran in %d (all %d of %d gated iterations); sessions %d, cancel requests %d",
		iters, succeeded, cancelled, ran.Load(), gatedRan, gated, f.sessionCount(), f.cancelCount())
	if gateTimedOut.Load() {
		t.Fatal("the watch was not armed within 10 s of the statement reaching the backend")
	}
	if other > 0 {
		t.Fatalf("%d statements failed or returned a wrong marker; the first: %v", other, firstOther)
	}
	// Sanity of the gate, not a measure of the race: in all but a few of the gated
	// iterations the callback runs (it does not when the first look of the loop at
	// the context, right after the watch is armed, lands inside cancel() itself,
	// after it set the error and before it cancelled the AfterFunc child: stop() then
	// wins; 9 of 6,667 in a loaded linux container). The bar is half of them, which
	// fails only if the gate stopped working; the wait of settleCtxWatch is asserted
	// deterministically by the in-flight tests above.
	if gatedRan*2 < gated {
		t.Fatalf("the callback ran in %d of %d gated iterations: the gate does not put the cancel after the arming", gatedRan, gated)
	}
}

func spin(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
	}
}

// Nothing is armed for a context that can never end, nor for a statement that is
// answered at once; a context that can end arms one watch per statement that
// waits past the bound (the backend holds the reply back until the watch is armed,
// which it is when the read has timed out on the bound) and leaves none behind. The
// statements answered at once run with a bound of longBound: what is asserted is
// that a statement answered inside the bound arms nothing, not how fast a loaded
// machine answers. Each case has a pool, and so a conn, of its own: the callback is
// built once per conn.
func TestDirectCtxWatchIsArmedOnlyForAContextThatCanEnd(t *testing.T) {
	type kv struct{}
	for _, tc := range []struct {
		name  string
		mk    func() (context.Context, context.CancelFunc)
		armed bool
		quick bool // answered at once, not after 100 ms
	}{
		{"background", func() (context.Context, context.CancelFunc) { return context.Background(), func() {} }, false, false},
		{"background with a value", func() (context.Context, context.CancelFunc) {
			return context.WithValue(context.Background(), kv{}, 1), func() {}
		}, false, false},
		{"cancel only", func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }, true, false},
		{"cancel only, answered at once", func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }, false, true},
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), time.Hour)
		}, true, false},
		{"deadline, answered at once", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), time.Hour)
		}, false, true},
		{"foreign with a deadline and no Done", func() (context.Context, context.CancelFunc) {
			return &noDoneCtx{dl: time.Now().Add(time.Hour)}, func() {}
		}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startMarkerPG(t)
			if tc.quick {
				withBound(t, longBound)
			} else if tc.armed {
				armedCh := make(chan struct{}, 4)
				onArm := func() {
					select {
					case armedCh <- struct{}{}:
					default:
					}
				}
				testHookCtxWatchArmed.Store(&onArm)
				t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
				hold := func(q string) {
					if q == "SELECT x" {
						select {
						case <-armedCh:
						case <-time.After(5 * time.Second): // a failure only: the assertion below reports it
						}
					}
				}
				f.onQuery.Store(&hold)
			}
			p := openMarkerPool(t, f)
			ctx, cancel := tc.mk()
			defer cancel()
			if _, err := marker(ctx, p, "x"); err != nil {
				t.Fatal(err)
			}
			c, err := p.acquire(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer p.release(c)
			if got := c.cw.fn != nil; got != tc.armed {
				t.Fatalf("watch built = %v, want %v", got, tc.armed)
			}
			if c.cw.stop != nil {
				t.Fatal("a watch is still armed after the statement")
			}
		})
	}
}

// noDoneCtx has a deadline and no Done channel: nothing can be registered with it.
type noDoneCtx struct{ dl time.Time }

func (c *noDoneCtx) Deadline() (time.Time, bool) { return c.dl, true }
func (c *noDoneCtx) Done() <-chan struct{}       { return nil }
func (c *noDoneCtx) Err() error                  { return nil }
func (c *noDoneCtx) Value(any) any               { return nil }

// COPY OUT: the context ends while the rows are being sent (the backend waits for
// the cancel after three rows). The call ends with the context's error, the
// backend got a CancelRequest, and the conn is clean for the next statement.
func TestDirectCancelDuringCopyTo(t *testing.T) {
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var rows atomic.Int64
	h := func(string) { time.Sleep(30 * time.Millisecond); cancel() }
	f.afterReply.Store(&h)
	var err error
	watchdog(t, 10*time.Second, "CopyTo", func() {
		err = p.CopyTo(ctx, "SELECT copyout", func([]byte) error { rows.Add(1); return nil })
	})
	f.afterReply.Store(nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if rows.Load() != 3 {
		t.Fatalf("dest ran %d times, want 3", rows.Load())
	}
	if !f.has("cancel-request") {
		t.Fatalf("no CancelRequest reached the backend: %v", f.events())
	}
	requireCleanOrReplaced(t, f, p, 1, false)
}

// iterSource is a CopyFromSource of n rows, or of rows without end (n < 0), that
// calls onRow(i) before it returns row i.
type iterSource struct {
	n, i  int
	onRow func(i int)
}

func (s *iterSource) Next() bool {
	if s.n >= 0 && s.i >= s.n {
		return false
	}
	s.i++
	if s.onRow != nil {
		s.onRow(s.i)
	}
	return true
}
func (s *iterSource) Values() ([]any, error) { return []any{int64(s.i)}, nil }
func (s *iterSource) Err() error             { return nil }

// COPY IN: the context ends while the rows are being sent. A source without end
// must not keep the call running after the context ended: the call ends with the
// context's error, and the conn is clean or replaced.
func TestDirectCancelDuringCopyFrom(t *testing.T) {
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &iterSource{n: -1, onRow: func(i int) {
		if i == 50 {
			cancel()
		}
		if i > 5_000_000 {
			panic("the source was asked for rows long after the context ended")
		}
	}}
	var err error
	watchdog(t, 20*time.Second, "CopyFrom", func() { _, err = p.CopyFrom(ctx, "t", nil, src) })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if src.i > 1000 {
		t.Fatalf("the source produced %d rows: the call kept streaming long after the context ended", src.i)
	}
	requireCleanOrReplaced(t, f, p, f.sessionCount(), false)
}

// COPY IN, the context ends before the rows start: the backend has sent
// CopyInResponse and waits.
func TestDirectCancelBeforeTheRowsOfCopyFrom(t *testing.T) {
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var err error
	// the context ends 20 ms after CopyInResponse; the source needs 100 ms for its
	// ten rows, so the per-row check sees the end before the rows are all sent
	h := func(string) { time.AfterFunc(20*time.Millisecond, cancel) }
	f.afterReply.Store(&h)
	watchdog(t, 20*time.Second, "CopyFrom", func() {
		src := &iterSource{n: 10, onRow: func(int) { time.Sleep(10 * time.Millisecond) }}
		_, err = p.CopyFrom(ctx, "t", nil, src)
	})
	f.afterReply.Store(nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	requireCleanOrReplaced(t, f, p, f.sessionCount(), false)
}

// A cancel exchange that is not confirmed replaces the conn: the cancel socket
// stays open, the exchange times out, the conn is failed and the next statement
// runs on a session of its own.
func TestDirectCancelWithoutConfirmationReplacesTheConn(t *testing.T) {
	old := cancelExchangeTimeout
	cancelExchangeTimeout = 150 * time.Millisecond
	t.Cleanup(func() { cancelExchangeTimeout = old })
	f := startMarkerPG(t)
	f.cancelHold = 10 * time.Second
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	var err error
	watchdog(t, 5*time.Second, "the cancelled statement", func() { _, err = p.ExecContext(ctx, "SELECT slow") })
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrBadConn) {
		t.Fatalf("err = %v, want the context's error and not ErrBadConn", err)
	}
	requireCleanOrReplaced(t, f, p, 1, true)
}

// A COPY whose request is done wins over a context that has ended: the wait
// returns the request's result and sends no CancelRequest for a statement that is
// over. (select picks at random when both are ready.)
func TestDirectAwaitPrefersACompletedRequestOverAnEndedContext(t *testing.T) {
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	c, err := p.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer p.release(c)
	for i := range 200 {
		req := &pgRequest{doneCh: make(chan struct{})}
		close(req.doneCh)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := c.awaitDirectWithCancel(ctx, req); err != nil {
			t.Fatalf("iteration %d: err = %v, want the (nil) result of the completed request", i, err)
		}
	}
	if n := f.cancelCount(); n != 0 {
		t.Fatalf("%d CancelRequests were sent for statements that were over", n)
	}
}
