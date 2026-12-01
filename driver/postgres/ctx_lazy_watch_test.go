package postgres

import (
	"context"
	"errors"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"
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
	_, err := p.ExecContext(ctx, "SELECT slow")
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
		_, err := p.ExecContext(ctx, "SELECT slow")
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
