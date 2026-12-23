package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A statement under a context that is exactly the standard library's timer
// context (context.WithTimeout, context.WithDeadline) does not put the context's
// deadline on the socket, unless the deadline is inside the bound of the watch
// (ctxWatchBound): the context.AfterFunc of armCtxWatch, armed once the statement
// has waited past the bound, fires at the deadline and wakes the read, as it does
// for an explicit cancel. Every other context keeps the socket deadline. Until the
// statement has waited past the bound the socket carries a rolling deadline
// (prepareRead), which is the "roll" below. These tests observe the deadlines a
// statement's context sets with testHookReadDeadline.

// readDeadlineLog records every read deadline a statement's context sets on the
// socket (testHookReadDeadline), in order.
type readDeadlineLog struct {
	mu   sync.Mutex
	got  []time.Time
	wake int // the number of deadlines recorded when the watch's callback started; -1: it did not
}

// logReadDeadlines starts a log, and installs testHookCtxWatch to mark where the
// callback of the watch started (markWake): the deadline it sets is the next one
// recorded. A test that installs a hook of its own after this calls markWake in it.
// The log describes the rolling-deadline mode ("roll"), so it puts the test in that
// mode (rollingReadDeadline true) whatever the platform's default;
// logReadDeadlinesAsIs leaves the mode alone.
func logReadDeadlines(t *testing.T) *readDeadlineLog {
	t.Helper()
	withRolling(t, true)
	return logReadDeadlinesAsIs(t)
}

// logReadDeadlinesAsIs is logReadDeadlines in the mode the test is in.
func logReadDeadlinesAsIs(t *testing.T) *readDeadlineLog {
	t.Helper()
	l := &readDeadlineLog{wake: -1}
	h := func(d time.Time) {
		l.mu.Lock()
		l.got = append(l.got, d)
		l.mu.Unlock()
	}
	testHookReadDeadline.Store(&h)
	t.Cleanup(func() { testHookReadDeadline.Store(nil) })
	mark := l.markWake
	testHookCtxWatch.Store(&mark)
	t.Cleanup(func() { testHookCtxWatch.Store(nil) })
	return l
}

// markWake notes that the callback of the watch has started: the next deadline
// recorded is its wake.
func (l *readDeadlineLog) markWake() {
	l.mu.Lock()
	l.wake = len(l.got)
	l.mu.Unlock()
}

func (l *readDeadlineLog) all() []time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Time(nil), l.got...)
}

// describe names each recorded deadline: "zero" (a clear), "dl" (the context's
// deadline), "now" (from the one the callback of the watch sets: it started before
// it was recorded, see markWake), or "roll" (anything else: the rolling deadline).
// It is told by the order of events and not by a clock: a clock that a stalled
// runner can overtake would take the rolling deadline, a bound into the future of
// the moment it is set, for the callback's wake.
func (l *readDeadlineLog) describe(dl time.Time) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for i, d := range l.got {
		switch {
		case d.IsZero():
			out = append(out, "zero")
		case d.Equal(dl):
			out = append(out, "dl")
		case l.wake >= 0 && i >= l.wake:
			out = append(out, "now")
		default:
			out = append(out, "roll")
		}
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// lookalikeCtx has the method set of a timer context and the deadline and Done of
// a real one, and is not one: only its type differs.
type lookalikeCtx struct{ inner context.Context }

func (c lookalikeCtx) Deadline() (time.Time, bool) { return c.inner.Deadline() }
func (c lookalikeCtx) Done() <-chan struct{}       { return c.inner.Done() }
func (c lookalikeCtx) Err() error                  { return c.inner.Err() }
func (c lookalikeCtx) Value(k any) any             { return c.inner.Value(k) }

// endsAtItsDeadline is a type identity, not a method-set test, and allocates
// nothing.
func TestEndsAtItsDeadlineIsTheTypeOfTheStandardTimerContext(t *testing.T) {
	type kv struct{}
	timer, cancelT := context.WithTimeout(context.Background(), time.Hour)
	defer cancelT()
	dline, cancelD := context.WithDeadline(context.Background(), time.Now().Add(time.Hour))
	defer cancelD()
	cause, cancelC := context.WithTimeoutCause(context.Background(), time.Hour, errors.New("cause"))
	defer cancelC()
	cancelOnly, cancelO := context.WithCancel(context.Background())
	defer cancelO()
	early, cancelE := context.WithTimeout(context.Background(), time.Minute)
	defer cancelE()
	later, cancelL := context.WithTimeout(early, time.Hour) // a cancelCtx: the parent's deadline is earlier
	defer cancelL()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"WithTimeout", timer, true},
		{"WithDeadline", dline, true},
		{"WithTimeoutCause", cause, true},
		{"Background", context.Background(), false},
		{"WithCancel", cancelOnly, false},
		{"a value over a timer context", context.WithValue(timer, kv{}, 1), false},
		{"WithTimeout under an earlier deadline", later, false},
		{"a type with the method set of a timer context", lookalikeCtx{timer}, false},
		{"a foreign context with a deadline", &deadlineCtx{done: make(chan struct{}), dl: time.Now().Add(time.Hour)}, false},
	} {
		if got := endsAtItsDeadline(tc.ctx); got != tc.want {
			t.Errorf("%s: endsAtItsDeadline = %v, want %v", tc.name, got, tc.want)
		}
	}
	if n := testing.AllocsPerRun(1000, func() { _ = endsAtItsDeadline(timer) }); n != 0 {
		t.Fatalf("endsAtItsDeadline allocates %v per call, want 0", n)
	}
}

// A statement under a timer context that answers in time puts nothing of the
// context's on the socket: not its deadline, and no clear, only the rolling
// deadline of the bound; and the context's expiry after the statement touches
// nothing. The statement after it, under no context, clears the rolling deadline.
//
// The bound is 100 ms and the deadline 600 ms (the bound is shorter than the deadline,
// which is what puts the rolling deadline on the socket and not the context's own):
// a quick statement here is one answered within 100 ms (the default 2 ms is too
// little for a loaded machine), and the three of them are inside the deadline
// unless the client did not run for half a second.
func TestTimerCtxStatementThatAnswersPutsOnlyTheRollingDeadlineOnTheSocket(t *testing.T) {
	withBound(t, 100*time.Millisecond)
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	l := logReadDeadlines(t)
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	for i := range 3 {
		want := fmt.Sprintf("m%d", i)
		if got, err := marker(ctx, p, want); err != nil || got != want {
			t.Fatalf("statement %d: %q, %v", i, got, err)
		}
	}
	dl, _ := ctx.Deadline()
	rolls := l.describe(dl)
	if len(rolls) == 0 || len(rolls) > 3 {
		t.Fatalf("socket deadlines set = %v, want the rolling deadline (once, or again if the runner was slow)", rolls)
	}
	for _, d := range rolls {
		if d != "roll" {
			t.Fatalf("a timer-context statement that answered set %v on the socket, want only the rolling deadline", rolls)
		}
	}
	// the context's deadline passes between statements: nothing happens to the conn
	time.Sleep(650 * time.Millisecond)
	if got, err := marker(context.Background(), p, "after"); err != nil || got != "after" {
		t.Fatalf("the statement after the expiry: %q, %v", got, err)
	}
	if got := l.describe(dl); !sameStrings(got, append(rolls, "zero")) {
		t.Fatalf("socket deadlines set = %v, want %v and a clear for the statement under no context", got, rolls)
	}
	if got := f.sessionCount(); got != 1 {
		t.Fatalf("sessions = %d, want 1", got)
	}
}

// A timer context ends a statement at its deadline without its deadline on the
// socket: the call returns the context's error at (not before) the deadline; the
// deadlines set on the socket are the rolling deadline, its clear when the
// statement has waited past the bound, the callback's "now", and the clear that
// follows.
func TestTimerCtxEndsTheCallAtItsDeadlineWithoutItsDeadlineOnTheSocket(t *testing.T) {
	for _, mk := range []struct {
		name string
		mk   func() (context.Context, context.CancelFunc)
	}{
		{"WithTimeout", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		}},
		{"WithDeadline", func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(100*time.Millisecond))
		}},
	} {
		for _, stmt := range []string{"exec", "query"} {
			t.Run(mk.name+"/"+stmt, func(t *testing.T) {
				f := startSilentPG(t, 100*time.Millisecond)
				p := openDirectPool(t, f.addr)
				if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil {
					t.Fatal(err)
				}
				l := logReadDeadlines(t)
				ctx, cancel := mk.mk()
				defer cancel()
				dl, _ := ctx.Deadline()
				errc := make(chan error, 1)
				goStatement(t, cancel, func() { errc <- runSlow(ctx, p, stmt == "query") })
				var err error
				select {
				case err = <-errc:
				case <-time.After(3 * time.Second):
					t.Fatalf("the deadline passed mid-statement and the call did not return\n%s", allStacks())
				}
				ended := time.Now()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("err = %v, want context.DeadlineExceeded", err)
				}
				if ended.Before(dl) {
					t.Fatalf("the call returned %v before the deadline", dl.Sub(ended))
				}
				if got, want := l.describe(dl), []string{"roll", "zero", "now", "zero"}; !sameStrings(got, want) {
					t.Fatalf("socket deadlines set = %v, want %v (the context's own deadline must not be put on the socket)", got, want)
				}
				if wake := l.all()[2]; wake.Before(dl) {
					t.Fatalf("the wake was set %v before the deadline", dl.Sub(wake))
				}
				if _, err := p.ExecContext(context.Background(), "SELECT next"); err != nil {
					t.Fatalf("the next statement failed: %v", err)
				}
				if got := f.sessionCount(); got != 1 {
					t.Fatalf("sessions = %d, want 1 (%v)", got, f.events())
				}
			})
		}
	}
}

// Every other context that ends mid-statement keeps what it had once the
// statement has waited past the bound: the socket deadline is its deadline (a
// context without one sets none; its cancel is the callback's "now").
func TestOtherContextsKeepTheSocketDeadline(t *testing.T) {
	type kv struct{}
	const d = 100 * time.Millisecond
	for _, tc := range []struct {
		name string
		mk   func() (context.Context, context.CancelFunc)
		// want: the deadlines set, first and last (the middle may hold the callback's
		// wake, which races the socket deadline for a context whose Done closes at
		// its deadline)
		hasDL bool
	}{
		{"a value over a timer context", func() (context.Context, context.CancelFunc) {
			c, cancel := context.WithTimeout(context.Background(), d)
			return context.WithValue(c, kv{}, 1), cancel
		}, true},
		{"WithTimeout under an earlier deadline (a cancelCtx)", func() (context.Context, context.CancelFunc) {
			parent, cancelP := context.WithTimeout(context.Background(), d)
			c, cancel := context.WithTimeout(parent, time.Hour)
			return c, func() { cancel(); cancelP() }
		}, true},
		{"a type with the method set of a timer context", func() (context.Context, context.CancelFunc) {
			c, cancel := context.WithTimeout(context.Background(), d)
			return lookalikeCtx{c}, cancel
		}, true},
		{"a foreign context whose Done never closes", func() (context.Context, context.CancelFunc) {
			return &deadlineCtx{done: make(chan struct{}), dl: time.Now().Add(d)}, func() {}
		}, true},
		{"a cancel without a deadline", func() (context.Context, context.CancelFunc) {
			c, cancel := context.WithCancel(context.Background())
			time.AfterFunc(d, cancel)
			return c, cancel
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startSilentPG(t, 100*time.Millisecond)
			p := openDirectPool(t, f.addr)
			if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil {
				t.Fatal(err)
			}
			l := logReadDeadlines(t)
			ctx, cancel := tc.mk()
			defer cancel()
			dl, _ := ctx.Deadline()
			errc := make(chan error, 1)
			goStatement(t, cancel, func() { errc <- runSlow(ctx, p, false) })
			var err error
			select {
			case err = <-errc:
			case <-time.After(3 * time.Second):
				t.Fatalf("the context ended mid-statement and the call did not return\n%s", allStacks())
			}
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want the context's error", err)
			}
			got := l.describe(dl)
			if len(got) < 2 || got[len(got)-1] != "zero" {
				t.Fatalf("socket deadlines set = %v, want them cleared at the end", got)
			}
			if got[0] != "roll" {
				t.Fatalf("socket deadlines set = %v, want the rolling deadline first", got)
			}
			if tc.hasDL && got[1] != "dl" {
				t.Fatalf("socket deadlines set = %v, want the context's deadline once the statement waited past the bound", got)
			}
			if !tc.hasDL && !sameStrings(got, []string{"roll", "zero", "now", "zero"}) {
				t.Fatalf("socket deadlines set = %v, want [roll zero now zero]", got)
			}
			if _, err := p.ExecContext(context.Background(), "SELECT next"); err != nil {
				t.Fatalf("the next statement failed: %v", err)
			}
			if got := f.sessionCount(); got != 1 {
				t.Fatalf("sessions = %d, want 1 (%v)", got, f.events())
			}
		})
	}
}

// A deadline that is already in the past when the statement starts (the pool
// refuses such a context before it takes a conn, so the statement is run on the
// conn itself): the context has ended, nothing is armed, and the statement takes
// the socket deadline and the cancel path as it always did: the same error, the
// same deadlines set (the deadline, then its clear), the conn reused after the
// confirmed cancel.
func TestTimerCtxAlreadyPastItsDeadlineWhenTheStatementStarts(t *testing.T) {
	f := startSilentPG(t, 100*time.Millisecond)
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil {
		t.Fatal(err)
	}
	c, err := p.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer p.release(c)
	l := logReadDeadlines(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if !endsAtItsDeadline(ctx) {
		t.Fatal("the test needs a timer context")
	}
	dl, _ := ctx.Deadline()
	start := time.Now()
	watchdog(t, 5*time.Second, "the statement under a deadline in the past", func() { _, err = c.ExecContext(ctx, "SELECT slow", nil) })
	el := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	t.Logf("a deadline in the past: the call took %v", el)
	if el > 2*time.Second {
		t.Fatalf("the call took %v", el)
	}
	if got, want := l.describe(dl), []string{"dl", "zero"}; !sameStrings(got, want) {
		t.Fatalf("socket deadlines set = %v, want %v", got, want)
	}
	if f.index("cancel-request") < 0 {
		t.Fatalf("no CancelRequest was sent: %v", f.events())
	}
	if _, err := c.ExecContext(context.Background(), "SELECT next", nil); err != nil {
		t.Fatalf("the next statement failed: %v", err)
	}
	if got := f.sessionCount(); got != 1 {
		t.Fatalf("sessions = %d, want 1 (%v)", got, f.events())
	}
}

// The wake that the context's end sets off, for a deadline and for an explicit
// cancel alike: the callback of context.AfterFunc (cancel.go, armCtxWatch) runs
// once, on a goroutine of its own, while the caller is blocked in the socket read,
// and sets the read deadline of the conn to "now"; the read returns
// os.ErrDeadlineExceeded, driveDirect sees ctx.Err() != nil and takes
// cancelDrainDirect (the CancelRequest exchange and the drain); endCtxWatch clears
// the deadline. The backend sends nothing until the cancel, so nothing else can
// wake the read.
func TestTimerCtxDeadlineWakesTheBlockedReadLikeAnExplicitCancel(t *testing.T) {
	var shapes [2][]string
	for i, kind := range []string{"deadline", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			f := startSilentPG(t, 100*time.Millisecond)
			p := openDirectPool(t, f.addr)
			if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil {
				t.Fatal(err)
			}
			var ran atomic.Int64
			l := logReadDeadlines(t)
			count := func() { ran.Add(1); l.markWake() }
			testHookCtxWatch.Store(&count)
			var ctx context.Context
			var cancel context.CancelFunc
			if kind == "deadline" {
				ctx, cancel = ctxEnds(kind, 100*time.Millisecond)
			} else {
				// The cancel is made by the arming of the watch, so that it lands once
				// the statement has waited past the bound and is watched, whatever the
				// speed of the machine (a timer of 100 ms lands before the watch is
				// armed on a machine that did not run the client for 98 ms). The
				// deadline is a timer by nature: it has 98 ms over the 2 ms bound.
				ctx, cancel = context.WithCancel(context.Background())
				onArm := func() { cancel() }
				testHookCtxWatchArmed.Store(&onArm)
				t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
			}
			defer cancel()
			dl, _ := ctx.Deadline()
			errc := make(chan error, 1)
			goStatement(t, cancel, func() { errc <- runSlow(ctx, p, false) })
			var err error
			select {
			case err = <-errc:
			case <-time.After(3 * time.Second):
				t.Fatalf("the context ended mid-statement and the call did not return\n%s", allStacks())
			}
			if want := ctx.Err(); !errors.Is(err, want) {
				t.Fatalf("err = %v, want the context's error (%v)", err, want)
			}
			if ran.Load() != 1 {
				t.Fatalf("the watch's callback ran %d times, want 1: it is what wakes the read", ran.Load())
			}
			if f.index("cancel-request") < 0 {
				t.Fatalf("no CancelRequest was sent: %v", f.events())
			}
			shapes[i] = l.describe(dl)
			if want := []string{"roll", "zero", "now", "zero"}; !sameStrings(shapes[i], want) {
				t.Fatalf("socket deadlines set = %v, want %v", shapes[i], want)
			}
			if _, err := p.ExecContext(context.Background(), "SELECT next"); err != nil {
				t.Fatalf("the next statement failed: %v", err)
			}
			if got := f.sessionCount(); got != 1 {
				t.Fatalf("sessions = %d, want 1 (%v)", got, f.events())
			}
		})
	}
	if !sameStrings(shapes[0], shapes[1]) {
		t.Fatalf("a deadline and a cancel wake the read differently: %v against %v", shapes[0], shapes[1])
	}
}

// The end of a timer context reaches the statement through the callback, so the
// callback held in flight when the statement's reply arrives is the case the settle
// handshake is for: the call must not return before the callback has run to its
// end. Otherwise the callback could set its deadline during the next statement on
// the conn, which is clean and returns its own marker.
//
// The order of events is made by events, and no timer or bound is in it:
//   - the context is the standard library's timer context (a deadline of an hour),
//     ended by its cancel function when the watch has been armed, which is when the
//     statement has waited past the bound and the callback is registered;
//   - the callback signals that it has started and is held until the test releases
//     it (testHookCtxWatch);
//   - the backend answers when the callback has started, and the test releases the
//     callback after the backend has written the reply: the callback is in flight
//     when the reply arrives, on any machine;
//   - the call must still be waiting for the callback when the reply is written; it
//     is waited for a short while to see that it does not return (a window that can
//     only make the test pass without checking, never fail), and returns once the
//     callback is released.
//
// The context's end, for the call, is the end of the context whatever made it: the
// call returns the context's error, or its result when the whole reply came first;
// either is the outcome the same race has for an explicit cancel. The sequence of
// socket deadlines is the rolling deadline, its clear when the statement is watched,
// the callback's wake, and the clear of the end of the statement; the callback is
// told from the others by the moment it started (after two deadlines were set), not
// by a clock.
func TestTimerCtxCallbackInFlightAcrossTheStatementsEnd(t *testing.T) {
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	if _, err := marker(context.Background(), p, "warm"); err != nil {
		t.Fatal(err)
	}
	l := logReadDeadlines(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	rel := sync.OnceFunc(func() { close(release) })
	var ran, setBeforeStart atomic.Int64
	hold := func() {
		ran.Add(1)
		setBeforeStart.Store(int64(len(l.all())))
		started <- struct{}{}
		<-release
	}
	testHookCtxWatch.Store(&hold)
	t.Cleanup(func() { testHookCtxWatch.Store(nil) })
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if !endsAtItsDeadline(ctx) {
		t.Fatal("the test needs a timer context")
	}
	onArm := func() { cancel() }
	testHookCtxWatchArmed.Store(&onArm)
	t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
	replied := make(chan struct{}, 1)
	slowReply := func(q string) {
		if q == "SELECT held" {
			select {
			case <-started:
			case <-time.After(5 * time.Second): // a failure only: the checks below report it
			}
		}
	}
	f.onQuery.Store(&slowReply)
	afterReply := func(q string) {
		if q == "SELECT held" {
			replied <- struct{}{}
		}
	}
	f.afterReply.Store(&afterReply)
	t.Cleanup(func() { f.onQuery.Store(nil); f.afterReply.Store(nil) })
	var err error
	done := goStatement(t, func() { cancel(); rel() }, func() { _, err = marker(ctx, p, "held") })
	select {
	case <-replied:
	case <-time.After(5 * time.Second): // a failure only
		t.Fatalf("the backend never answered: the callback of the watch did not start\n%s", allStacks())
	}
	select {
	case <-done:
		t.Fatal("the call returned before the held callback had run to its end: it could run during the next statement")
	case <-time.After(100 * time.Millisecond): // a window that can only make this check pass without checking
	}
	rel()
	select {
	case <-done:
	case <-time.After(5 * time.Second): // a failure only
		t.Fatalf("the call did not return after the callback was released\n%s", allStacks())
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if ran.Load() != 1 {
		t.Fatalf("the callback ran %d times, want 1", ran.Load())
	}
	got := l.all()
	if len(got) != 4 || setBeforeStart.Load() != 2 || got[0].IsZero() || !got[1].IsZero() || got[2].IsZero() || !got[3].IsZero() {
		t.Fatalf("socket deadlines set = %v, the callback started after %d of them, want the rolling deadline, its clear, the callback's wake (started after two), cleared", got, setBeforeStart.Load())
	}
	f.onQuery.Store(nil)
	f.afterReply.Store(nil)
	requireCleanOrReplaced(t, f, p, 1, false)
}

// A timer context whose deadline passes around the instant the reply arrives, so
// that the context's timer, the callback of the watch, the read and the end of the
// statement race. No statement fails but with the context's error, and the one
// after it, on a background context, returns its own marker, with no deadline of
// the old context left on the socket. Whether the conn was reused or replaced is
// logged.
func TestTimerCtxDeadlineRacingTheReplyNeverPoisonsTheNextStatement(t *testing.T) {
	iters := 3000
	if testing.Short() {
		iters = 500
	}
	f := startMarkerPG(t)
	p := openMarkerPool(t, f)
	var cut, done, other int
	var first error
	watchdog(t, 200*time.Second, "the race loop", func() {
		for i := range iters {
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%9)*50*time.Microsecond)
			want := fmt.Sprintf("a%d", i)
			got, err := marker(ctx, p, want)
			cancel()
			switch {
			case err == nil && got == want:
				done++
			case errors.Is(err, context.DeadlineExceeded):
				cut++
			default:
				other++
				if first == nil {
					first = fmt.Errorf("iteration %d: got %q, %v", i, got, err)
				}
			}
			want = fmt.Sprintf("b%d", i)
			got, err = marker(context.Background(), p, want)
			if err != nil || got != want {
				other++
				if first == nil {
					first = fmt.Errorf("iteration %d: the next statement returned %q, %v (want %q)", i, got, err, want)
				}
				break
			}
		}
	})
	t.Logf("%d iterations: %d returned a result, %d the deadline's error; sessions %d, cancel requests %d", iters, done, cut, f.sessionCount(), f.cancelCount())
	if other > 0 {
		t.Fatalf("%d statements failed or returned a wrong marker; the first: %v", other, first)
	}
}
