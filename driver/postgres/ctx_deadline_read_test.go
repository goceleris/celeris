package postgres

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// minAllocsPerRun is the smallest of several testing.AllocsPerRun rounds.
// AllocsPerRun counts every allocation of the process, not only f's: another
// goroutine (a backend, a leftover of an earlier test, the runtime under -race or
// -cover) can only add to a round, never take from it, so the smallest round is the
// one closest to f's own cost. The runs per round are many so that the average,
// which AllocsPerRun truncates to a whole number, absorbs a stray allocation or two.
func minAllocsPerRun(rounds, runs int, f func()) float64 {
	m := testing.AllocsPerRun(runs, f)
	for range rounds - 1 {
		m = min(m, testing.AllocsPerRun(runs, f))
	}
	return m
}

// What a statement pays for the watch of its context, by kind of context: a
// context that can never end (Background, a value context over it) registers
// nothing and allocates nothing; a context that can end pays context.AfterFunc's
// registration, visibly, and no more than that.
//
// It measures the watch itself, armCtxWatch and settleCtxWatch (what every
// statement runs and what its end runs), on a bare conn, and not a whole statement
// through the pool: a whole statement is a count of the process, with the backend
// of the test serving it in the same process, and what it allocates varies by a few
// from run to run, which is as much as the registration costs.
func TestAContextThatCannotEndAllocatesNothingExtra(t *testing.T) {
	type kv struct{}
	c := &pgConn{}
	watch := func(ctx context.Context) func() {
		return func() {
			c.armCtxWatch(ctx)
			c.settleCtxWatch()
		}
	}
	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	vctx := context.WithValue(context.Background(), kv{}, 1)
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		armed bool
	}{
		{"background", context.Background(), false},
		{"value", vctx, false},
		{"cancel-only", cctx, true},
	} {
		if got := c.armCtxWatch(tc.ctx); got != tc.armed {
			t.Fatalf("%s: armCtxWatch reported %v, want %v", tc.name, got, tc.armed)
		}
		c.settleCtxWatch()
	}
	const rounds, runs = 5, 1000
	watch(cctx)() // the callback, the map of the context's children
	bg := minAllocsPerRun(rounds, runs, watch(context.Background()))
	val := minAllocsPerRun(rounds, runs, watch(vctx))
	cancelOnly := minAllocsPerRun(rounds, runs, watch(cctx))
	t.Logf("allocs per watch: background %v, with a value %v, cancel-only %v", bg, val, cancelOnly)
	if bg != 0 || val != 0 {
		t.Fatalf("allocs per watch: background %v, with a value %v: a context that can never end must register nothing and cost nothing", bg, val)
	}
	if cancelOnly < 1 {
		t.Fatalf("allocs per watch: background %v, cancel-only %v: the registration is not visible, the test no longer measures the watch", bg, cancelOnly)
	}
	if cancelOnly > 3 { // AfterFunc: the registration and its stop func
		t.Fatalf("allocs per watch: background %v, cancel-only %v: more than context.AfterFunc's registration", bg, cancelOnly)
	}
}

// A statement through the pool reaches the watch: each one under a context that
// can end, and that waits past the bound of the watch, arms it. The backend answers
// only when the watch has been armed (slowGate, sent by the hook of the arming), so
// the statement waits past the bound however slow the machine is. This asserts only
// that the arming happened at least once per statement (the hook is process-wide, so
// a statement of another test can add, never take away); that a statement under a
// context that cannot end arms none is the test above, and that a statement answered
// at once arms none is the test of ctx_lazy_watch_test.go.
func TestAStatementThatWaitsUnderACancellableContextArmsItsWatch(t *testing.T) {
	f := startSilentPG(t, 0)
	f.slowGate = make(chan struct{}, 1)
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT 1"); err != nil { // dial
		t.Fatal(err)
	}
	var armed atomic.Int64
	count := func() {
		armed.Add(1)
		select {
		case f.slowGate <- struct{}{}:
		default:
		}
	}
	testHookCtxWatchArmed.Store(&count)
	t.Cleanup(func() { testHookCtxWatchArmed.Store(nil) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const n = 10
	for range n {
		if err := execWithin(ctx, t, p, "SELECT slow"); err != nil {
			t.Fatal(err)
		}
	}
	if got := armed.Load(); got < n {
		t.Fatalf("%d statements that waited under a cancellable context armed the watch %d times", n, got)
	}
}

// A statement under a deadline sets the socket's read deadline and clears it
// when it ends: the next statement, under no deadline, must not time out on the
// previous one's deadline.
func TestTheReadDeadlineOfAStatementIsClearedWhenItEnds(t *testing.T) {
	f := startSilentPG(t, 0)
	p := openDirectPool(t, f.addr)
	for i := range 8 {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		// The statement itself is not what this test checks: a loaded runner may let
		// its deadline pass, which is fine.
		if _, err := p.ExecContext(ctx, "SELECT 1"); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("iteration %d: %v", i, err)
		}
		cancel()
		time.Sleep(250 * time.Millisecond) // past the previous statement's deadline
		if _, err := p.ExecContext(context.Background(), "SELECT 2"); err != nil {
			t.Fatalf("iteration %d: the next statement hit the previous one's deadline: %v", i, err)
		}
	}
}

// A deadline that passes just as the statement finishes, in both orders, leaves
// the conn usable.
func TestADeadlineRacingTheEndOfTheStatementLeavesTheConnUsable(t *testing.T) {
	f := startSilentPG(t, 0)
	p := openDirectPool(t, f.addr)
	for i := range 300 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%7)*100*time.Microsecond)
		_, _ = p.ExecContext(ctx, "SELECT 1") // may or may not be cut by the deadline
		cancel()
		if _, err := p.ExecContext(context.Background(), "SELECT 2"); err != nil {
			t.Fatalf("iteration %d: the next statement failed: %v", i, err)
		}
	}
}
