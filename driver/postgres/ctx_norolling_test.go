package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// Without the rolling read deadline (rollingReadDeadline false: the mode of every
// platform that has no MSG_DONTWAIT peek of the socket, Windows; cancel.go,
// prepareRead) a direct statement puts the context's own deadline on the socket and
// arms the context's watch when it starts, and sets no other read deadline. These
// tests run in that mode on every platform. The tests of the bound (ctxWatchBound)
// and of the rolling deadline put themselves in the other one (withRolling, through
// withBound and logReadDeadlines), so that they mean the same wherever they run.

// withRolling sets rollingReadDeadline for one test.
func withRolling(t *testing.T, on bool) {
	t.Helper()
	old := rollingReadDeadline
	rollingReadDeadline = on
	// On a platform with no peek (Windows) rolling() needs the override, or a test
	// that pins the rolling mode would run the other one.
	if on && !platformHasPeek {
		testRollingWithoutPeek.Store(true)
		t.Cleanup(func() { testRollingWithoutPeek.Store(false) })
	}
	t.Cleanup(func() { rollingReadDeadline = old })
}

// countArmed counts the arming of the watch (testHookCtxWatchArmed) for one test.
func countArmed(t *testing.T) *atomic.Int64 {
	t.Helper()
	var armed atomic.Int64
	count := func() { armed.Add(1) }
	testHookCtxWatchArmed.Store(&count)
	t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
	return &armed
}

// A quick statement under a context that can end arms the watch at once, and sets no
// read deadline at all: not a rolling one, not the context's (a stdlib timer context
// closes Done at its deadline), not a clear.
func TestWithoutRollingAStatementArmsTheWatchAtOnceAndSetsNoDeadline(t *testing.T) {
	withRolling(t, false)
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	armed := countArmed(t)
	l := logReadDeadlinesAsIs(t)
	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tctx, cancelT := context.WithTimeout(context.Background(), time.Hour)
	defer cancelT()
	const n = 20
	for i := range n {
		for _, ctx := range []context.Context{cctx, tctx} {
			want := fmt.Sprintf("m%d", i)
			if got, err := marker(ctx, p, want); err != nil || got != want {
				t.Fatalf("statement %d: %q, %v", i, got, err)
			}
		}
	}
	if got := armed.Load(); got != 2*n {
		t.Fatalf("the watch was armed %d times for %d statements under contexts that can end, want once each", got, 2*n)
	}
	if got := l.all(); len(got) != 0 {
		t.Fatalf("socket deadlines set = %v, want none (no rolling deadline, and a timer context's deadline stays off the socket)", got)
	}
}

// A context with a deadline that is not a stdlib timer context puts its deadline on
// the socket once per statement, at the start, and the statement's end clears it; no
// rolling deadline is set.
func TestWithoutRollingTheContextsDeadlineIsPutOnTheSocketOncePerStatement(t *testing.T) {
	withRolling(t, false)
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	armed := countArmed(t)
	l := logReadDeadlinesAsIs(t)
	inner, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	ctx := lookalikeCtx{inner} // has a deadline and is not the stdlib's timer context
	dl, _ := ctx.Deadline()
	const n = 3
	for i := range n {
		if _, err := marker(ctx, p, "q"); err != nil {
			t.Fatalf("statement %d: %v", i, err)
		}
	}
	want := []string{"dl", "zero", "dl", "zero", "dl", "zero"}
	if got := l.describe(dl); !sameStrings(got, want) {
		t.Fatalf("socket deadlines set = %v, want %v (the deadline of the context at the start, its clear at the end, per statement)", got, want)
	}
	for i, d := range l.all() {
		if i%2 == 0 && !d.Equal(dl) {
			t.Fatalf("deadline %d = %v, want the context's %v", i, d, dl)
		}
	}
	if got := armed.Load(); got != n {
		t.Fatalf("the watch was armed %d times for %d statements, want once each", got, n)
	}
}

// A statement under context.Background() (and under a context that can never end,
// context.TODO()) sets no deadline and arms no watch.
func TestWithoutRollingBackgroundAndTODOSetNothing(t *testing.T) {
	withRolling(t, false)
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	armed := countArmed(t)
	l := logReadDeadlinesAsIs(t)
	for i := range 10 {
		for _, ctx := range []context.Context{context.Background(), context.TODO()} {
			if _, err := marker(ctx, p, "q"); err != nil {
				t.Fatalf("statement %d: %v", i, err)
			}
		}
	}
	if got := armed.Load(); got != 0 {
		t.Fatalf("a context that can never end armed the watch %d times", got)
	}
	if got := l.all(); len(got) != 0 {
		t.Fatalf("socket deadlines set = %v, want none", got)
	}
}

// A context that ends mid-statement ends the call with its error and the cancel
// drain runs as before: the cancel request reaches the server, the call returns, and
// the SAME conn serves the next statement (the drain read the cancelled statement's
// Error and ReadyForQuery; a conn it had failed would be a second session).
func TestWithoutRollingACtxEndingMidStatementCancelsAndDrains(t *testing.T) {
	for _, c := range []struct {
		name        string
		want        error
		cancelOnArm bool // the context is cancelled by the arming of the watch (else it ends by its deadline)
		mk          func() (context.Context, context.CancelFunc)
	}{
		{"cancel", context.Canceled, true, func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}},
		{"timer deadline", context.DeadlineExceeded, false, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		}},
		{"deadline put on the socket", context.DeadlineExceeded, false, func() (context.Context, context.CancelFunc) {
			inner, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			return lookalikeCtx{inner}, cancel
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			withRolling(t, false)
			f := startSilentPG(t, 0)
			p := openDirectPool(t, f.addr)
			if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := c.mk()
			defer cancel()
			var armed atomic.Int64
			onArm := func() {
				armed.Add(1)
				if c.cancelOnArm {
					cancel()
				}
			}
			testHookCtxWatchArmed.Store(&onArm)
			t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
			err := execWithin(ctx, t, p, "SELECT slow")
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if got := armed.Load(); got != 1 {
				t.Fatalf("the watch was armed %d times for one statement, want 1", got)
			}
			if f.index("cancel-request") < 0 {
				t.Fatalf("no CancelRequest reached the backend: %v", f.events())
			}
			if _, err := p.ExecContext(context.Background(), "SELECT next"); err != nil {
				t.Fatalf("the next statement failed: %v", err)
			}
			if got := f.sessionCount(); got != 1 {
				t.Fatalf("sessions = %d, want 1: the cancel drain failed the conn (%v)", got, f.events())
			}
		})
	}
}

// resetServer is a backend that answers every statement with the first half of a
// CommandComplete, after a delay that sweeps 1.0 to 2.4 ms across the conns it
// accepts (around the rolling bound of the old read path), and then resets the
// connection (SetLinger(0), Close: an RST). Every call against it must end with a
// connection-loss error.
func resetServer(t *testing.T) string {
	t.Helper()
	var conns atomic.Int32
	return startFakePG(t, func(c net.Conn) {
		n := int(conns.Add(1)) - 1
		delay := time.Duration(1000+(n*7)%1400) * time.Microsecond
		fakePGTrustStartupB(t, c, 1, 2, func(c net.Conn) {
			for {
				typ, _, err := readMsg(c)
				if err != nil || typ == protocol.MsgTerminate {
					return
				}
				if typ != protocol.MsgQuery {
					continue
				}
				cc := pgMsg(protocol.BackendCommandComplete, append([]byte("SELECT 1"), 0))
				time.Sleep(delay)
				_, _ = c.Write(cc[:len(cc)/2])
				if tc, ok := c.(*net.TCPConn); ok {
					_ = tc.SetLinger(0)
				}
				_ = c.Close()
				return
			}
		})
	})
}

// A context that never ends does not make a call wait for ever for a reset. A
// statement whose reply, cut off, is followed by a reset at about the time of the
// old rolling bound (2 ms) must return a connection-loss error: on a platform whose
// poller could miss the reset after a read timed out on the rolling deadline (Windows,
// #1673) the call waited for the end of a context that has none. Each call is
// watched by a goroutine that fails the test after 3 s.
//
// It runs in the platform's own mode. On Windows it is the test that tells the old
// read path (rolling deadline) from the new one: the old path fails it after 3 s; on
// unix both pass (the MSG_DONTWAIT peek finds the reset: see
// TestANeverEndingContextDoesNotWaitForeverForAResetWithoutTheRollingDeadline).
func TestANeverEndingContextDoesNotWaitForeverForAReset1673(t *testing.T) {
	neverEndingContextGetsTheReset(t)
}

// The same in the mode without the rolling deadline, on the platforms where the
// default is the other one (there it is the same test as above).
func TestANeverEndingContextDoesNotWaitForeverForAResetWithoutTheRollingDeadline(t *testing.T) {
	if !rollingReadDeadline {
		t.Skip("the platform's own mode is this one: TestANeverEndingContextDoesNotWaitForeverForAReset1673")
	}
	withRolling(t, false)
	neverEndingContextGetsTheReset(t)
}

func neverEndingContextGetsTheReset(t *testing.T) {
	t.Helper()
	addr := resetServer(t)
	host, port, _ := net.SplitHostPort(addr)
	p, err := Open("postgres://u@"+host+":"+port+"/d?sslmode=disable", WithMaxOpen(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// A call that never returned holds its conn: do not wait for the pool then.
		done := make(chan struct{})
		go func() { _ = p.Close(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	never, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		iters int
	}{
		{"WithCancel never cancelled", never, 200},
		{"TODO", context.TODO(), 100},
	} {
		for i := range tc.iters {
			errc := make(chan error, 1)
			go func() { _, err := p.ExecContext(tc.ctx, "SELECT 1"); errc <- err }()
			select {
			case err := <-errc:
				if err == nil || !errors.Is(err, ErrClosed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%s, iteration %d: got %v, want a connection-loss error (ErrClosed)", tc.name, i, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s, iteration %d: the call waited forever for a reset that never reached the socket\n%s", tc.name, i, allStacks())
			}
		}
	}
}
