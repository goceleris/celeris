package conn

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The stream gate's own states (celeris#1577), which need the adapter's gate word:
// the tests of what the gate is for are in h1_detach_inflight_1577_test.go.

// The roll-back of a Detach that panicked (SwapStreamHooks with detached false)
// gives the adapter back to ordinary requests: its calls are counted again, run
// on the restored hook, and a later Detach waits for them again.
func TestRolledBackDetachReopensTheGate1577(t *testing.T) {
	r := newRig1577(0)
	q := &qB1577{}
	r.state.SetWriteErrQuery(q)
	if err := r.state.rw.WriteHeader(nil, 200, nil); err != nil {
		t.Fatal(err)
	}
	swapHooks1577(r.state, r.new, &qB1577{}, true)
	if err := r.state.rw.Write(nil, []byte("x")); err != nil || r.newCalls.Load() != 1 {
		t.Fatalf("after the Detach: err=%v new hook %d calls, want 1", err, r.newCalls.Load())
	}
	swapHooks1577(r.state, r.old, q, false) // the roll-back
	if err := r.state.rw.Write(nil, []byte("y")); err != nil {
		t.Fatal(err)
	}
	if r.oldCalls.Load() != 2 || r.newCalls.Load() != 1 {
		t.Errorf("after the roll-back: old hook %d calls, new %d, want 2 and 1", r.oldCalls.Load(), r.newCalls.Load())
	}
	if g := r.state.rw.gate.Load(); g != 0 {
		t.Errorf("gate is %#x after a call on the restored side, want 0", g)
	}
	swapHooks1577(r.state, r.new, &qB1577{}, true) // and the next Detach works
	if err := r.state.rw.Write(nil, []byte("z")); err != nil || r.newCalls.Load() != 2 {
		t.Errorf("after the second Detach: err=%v new hook %d calls, want 2", err, r.newCalls.Load())
	}
}

// The gate never counts a call that ended: after any mix of calls (the refused
// ones, the ones that return early) it is back to zero, or the swap would wait
// for a count nobody holds.
func TestStreamGateIsBalanced1577(t *testing.T) {
	r := newRig1577(0)
	a := &r.state.rw
	_ = a.WriteHeader(nil, 200, nil)
	_ = a.Write(nil, nil)
	_ = a.Write(nil, []byte("a"))
	_ = a.Flush(nil)
	a.writeErr = refuse1577{}
	_ = a.Write(nil, []byte("b"))
	_ = a.Close(nil)
	_ = a.Close(nil)
	if g := a.gate.Load(); g != 0 {
		t.Fatalf("gate is %#x after the calls, want 0", g)
	}
}

// rollBackRuns1577 is how many roll-backs the test below makes. The numbers in
// this comment were measured when the test also had a Flush arm. On the code
// that reopened the gate with a Store(0), this test failed in every run
// within 20 roll-backs under -race (linux/arm64, 4 CPUs) and within 180 without
// it (darwin/arm64); the review's first reproduction, which started new
// goroutines for every roll-back, needed about 1,100 and 1,700. 25,000 is over
// a hundred times the most this test needed, and the whole test takes about
// 0.3 s under -race.
const rollBackRuns1577 = 25000

// What this guards: a roll-back must not lose or wrap the count of a call that
// arrived during the hold, or the next Detach on the connection hangs.
//
// The roll-back of a Detach that panicked (HoldStream, SwitchStreamHooks back to
// the old hook, ReleaseStream(false), as the engines' OnDetach does) runs over
// and over against StreamWriter calls made flat out. A call that arrives during
// the hold adds 1 to the gate, sees it closing and gives the 1 back: a release
// that stored 0 between the two adds wrapped the word to 0xFFFFFFFF, which reads
// as detached with a count that never drains. The test fails at the first
// roll-back after which the gate reads as detached (it never is, here), if the
// gate is not 0 once the calls stop, and if a Detach after the roll-backs does
// not return within a bounded time (a hang is a failure, not a stuck binary).
// The arm is one goroutine that makes every call in turn (WriteHeader, Write,
// Flush, Close), as the one owner of a StreamWriter does. Flush is not counted:
// TestConcurrentFlushesNeverTouchTheGate1583 runs it from three goroutines.
func TestRollBackKeepsTheCountOfACallThatArrivedDuringTheHold1577(t *testing.T) {
	// The defect this guards shows only while the callers and the roll-back
	// run on different Ps at once: with one P the test passed on the head
	// that had the defect. So the test sets its own processor count (at
	// least 4, whatever -cpu or GOMAXPROCS says) and restores it at the end.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(max(4, runtime.GOMAXPROCS(0))))
	t.Logf("GOMAXPROCS %d, NumCPU %d", runtime.GOMAXPROCS(0), runtime.NumCPU())
	t.Run("one_goroutine_on_every_call", func(t *testing.T) {
		chunk := make([]byte, 64)
		rollBackAgainstCalls1577(t, 1, func(a *h1ResponseAdapter) {
			_ = a.WriteHeader(nil, 200, nil)
			_ = a.Write(nil, chunk)
			_ = a.Flush(nil)
			_ = a.Close(nil)
		})
	})
}

// Flush before Detach takes no count and runs no hook or query, however many
// goroutines call it. Three goroutines Flush flat out while the hold of a Detach
// that is rolled back is taken and released over and over, then while a Detach
// completes. The gate must read exactly the flags the hold set (a count in it
// would be a Flush that entered), the old hook and the old query must never run,
// and a Flush that finds the adapter detached asks the new query.
func TestConcurrentFlushesNeverTouchTheGate1583(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(max(4, runtime.GOMAXPROCS(0))))
	state := NewH1State()
	state.rw.keepAlive = true
	var hookCalls atomic.Int64
	hook := func([]byte) { hookCalls.Add(1) }
	state.rw.write = hook
	oldQ, newQ := &qB1577{}, &qB1577{}
	state.SetWriteErrQuery(oldQ)
	a := &state.rw

	var stop atomic.Bool
	var calls, bad atomic.Int64
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if a.Flush(nil) != nil {
					bad.Add(1)
				}
				calls.Add(1)
				runtime.Gosched()
			}
		}()
	}
	defer func() { stop.Store(true); wg.Wait() }()
	next := func() { // let at least one Flush run before the next step
		for c := calls.Load(); calls.Load() == c; {
			runtime.Gosched()
		}
	}

	for i := range 2000 {
		next()
		state.HoldStream()
		if g := a.gate.Load(); g != gateClosing {
			t.Fatalf("hold %d: the gate reads %#x, want only the closing flag: a Flush counted itself", i, g)
		}
		state.SwitchStreamHooks(hook, oldQ) // the roll-back puts the old hook and query back
		state.ReleaseStream(false)
		if g := a.gate.Load(); g != 0 {
			t.Fatalf("roll-back %d: the gate reads %#x, want 0", i, g)
		}
	}
	next()
	state.SwapStreamHooks(hook, newQ, true) // the Detach completes
	for c := calls.Load(); calls.Load() < c+100; {
		runtime.Gosched()
	}
	stop.Store(true)
	wg.Wait()
	if g := a.gate.Load(); g != gateClosing|gateSwapped {
		t.Errorf("the gate reads %#x after the Detach, want only the closing and swapped flags %#x", g, uint32(gateClosing|gateSwapped))
	}
	if n := oldQ.asked.Load(); n != 0 || hookCalls.Load() != 0 {
		t.Errorf("Flush ran the old query %d time(s) and the hook %d time(s), want none", n, hookCalls.Load())
	}
	if newQ.asked.Load() == 0 {
		t.Error("no Flush asked the new query after the Detach")
	}
	if bad.Load() != 0 {
		t.Errorf("%d Flush(es) returned an error nobody latched", bad.Load())
	}
}

func rollBackAgainstCalls1577(t *testing.T, callers int, call func(a *h1ResponseAdapter)) {
	t.Helper()
	state := NewH1State()
	state.rw.keepAlive = true
	hook := func([]byte) {}
	state.rw.write = hook
	a := &state.rw

	var stop atomic.Bool
	var calls atomic.Int64
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				call(a)
				calls.Add(1)
				// A call never blocks, so without this a caller would keep its
				// processor for a whole time slice whenever the goroutines outnumber
				// the processors (GOMAXPROCS 1, a loaded runner), and each roll-back
				// would wait that long for the next call.
				runtime.Gosched()
			}
		}()
	}
	// Stopped on every way out; waited for only on the way that passes (a caller
	// that waits on a hold that never ends would keep a failing test from ending).
	defer stop.Store(true)

	// The roll-backs run in a goroutine of their own, so that a hold that never
	// ends fails the test here, with the gate it waits on.
	var done atomic.Int64
	bad := make(chan string, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for i := range rollBackRuns1577 {
			state.HoldStream()
			state.SwitchStreamHooks(hook, nil) // the roll-back puts the old hook back
			state.ReleaseStream(false)
			if g := a.gate.Load(); g&gateSwapped != 0 {
				bad <- fmt.Sprintf("roll-back %d: the gate reads as detached (%#x): a count was lost and wrapped", i, g)
				return
			}
			done.Add(1)
			// The next hold begins only once a call has run on the reopened side, so
			// that every roll-back finds the calls going flat out.
			for c := calls.Load(); calls.Load() == c; {
				runtime.Gosched()
			}
		}
	}()
	waitBounded1577(t, finished, &done, "the roll-backs", a)
	select {
	case msg := <-bad:
		t.Fatal(msg)
	default:
	}
	if calls.Load() == 0 {
		t.Fatal("no StreamWriter call ran: the test did not race the roll-backs")
	}
	stop.Store(true)
	wg.Wait()
	if g := a.gate.Load(); g != 0 {
		t.Fatalf("the gate is %#x after %d roll-backs and %d calls, all ended (want 0)", g, rollBackRuns1577, calls.Load())
	}
	// The Detach a handler that recovered the panic may make next must return.
	var one atomic.Int64
	detached := make(chan struct{})
	go func() {
		defer close(detached)
		state.SwapStreamHooks(hook, nil, true)
		one.Add(1)
	}()
	waitBounded1577(t, detached, &one, "the Detach after the roll-backs", a)
	t.Logf("%d roll-backs against %d calls", rollBackRuns1577, calls.Load())
}

// waitBounded1577 waits for done to close, and fails the test if the progress
// counter stays still for 10 s (a hold that waits for a count nobody holds).
func waitBounded1577(t *testing.T, done <-chan struct{}, progress *atomic.Int64, what string, a *h1ResponseAdapter) {
	t.Helper()
	last, since := progress.Load(), time.Now()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			if p := progress.Load(); p != last {
				last, since = p, time.Now()
			} else if time.Since(since) > 10*time.Second {
				t.Fatalf("%s made no progress for 10 s after %d steps: the gate is %#x (a hold waits for a count nobody holds)", what, p, a.gate.Load())
			}
		}
	}
}
