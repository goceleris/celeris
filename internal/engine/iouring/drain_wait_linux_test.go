//go:build linux

package iouring

import (
	"context"
	"errors"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/goceleris/celeris/internal/conn"
)

// WaitDrain and Unsent of a detached conn (conn.DrainQuery), asked directly: the
// wake, the ends of a wait, the loop-thread guard, and the cost of a conn that
// never asks.

// drainSink keeps a rig alive past its function.
var drainSink *detachedStreamErr

func drainRig() (*connState, *detachedStreamErr, *sync.Mutex) {
	mu := &sync.Mutex{}
	cs := &connState{detachMu: mu, h1State: conn.NewH1State()}
	return cs, &detachedStreamErr{cs: cs, mu: mu}, mu
}

// setUnsent sets what the conn holds unsent, under its lock.
func setUnsent(cs *connState, mu *sync.Mutex, n int) {
	mu.Lock()
	cs.writeBuf = make([]byte, n)
	cs.sendBuf = nil
	mu.Unlock()
}

// A conn that never asks pays nothing: the query is the allocation Detach
// always made, at its size, Unsent allocates nothing, and the wait state is made
// by the first WaitDrain, once.
func TestDrainCostsNothingUntilAsked(t *testing.T) {
	if got := unsafe.Sizeof(detachedStreamErr{}); got != 16 {
		t.Errorf("detachedStreamErr is %d bytes, want 16: Detach allocates one per conn, and must not allocate more for a drain it may never use", got)
	}
	cs, q, mu := drainRig()
	setUnsent(cs, mu, 1000)
	if n := testing.AllocsPerRun(100, func() { _ = q.Unsent() }); n != 0 {
		t.Errorf("Unsent allocates %v times, want 0", n)
	}
	// The first WaitDrain makes the state (one allocation, with its Cond); later
	// ones, and a wake with no waiter, allocate nothing.
	setUnsent(cs, mu, 0)
	// The first WaitDrain of a conn makes the wait state (one allocation, with its
	// Cond): a fresh conn with and without one, measured as a difference.
	// Both rigs escape to a sink, so that the difference is the wait state and not
	// the stack allocation the compiler could give a rig that nothing keeps.
	withFirst := testing.AllocsPerRun(50, func() {
		_, q, _ := drainRig()
		drainSink = q
		_ = q.WaitDrain(context.Background(), 0)
	})
	without := testing.AllocsPerRun(50, func() {
		_, q, _ := drainRig()
		drainSink = q
	})
	if d := withFirst - without; d != 1 {
		t.Errorf("the first WaitDrain makes %v allocations, want 1 (the wait state)", d)
	}
	if n := testing.AllocsPerRun(100, func() { _ = q.WaitDrain(context.Background(), 0) }); n != 0 {
		t.Errorf("a WaitDrain that finds the conn drained allocates %v times, want 0", n)
	}
	mu.Lock()
	n := testing.AllocsPerRun(100, func() { cs.wakeDrain() })
	mu.Unlock()
	if n != 0 {
		t.Errorf("wakeDrain allocates %v times, want 0", n)
	}
	// A conn that never asked has no state to wake.
	cs2, _, mu2 := drainRig()
	mu2.Lock()
	cs2.wakeDrain()
	mu2.Unlock()
}

// A wait ends when the flush that brings the queue to its mark wakes it, and not
// before.
func TestDrainWakes(t *testing.T) {
	cs, q, mu := drainRig()
	setUnsent(cs, mu, 1000)
	done := make(chan error, 1)
	go func() { done <- q.WaitDrain(context.Background(), 400) }()
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("WaitDrain returned %v with 1000 unsent and a mark of 400", err)
	default:
	}
	setUnsent(cs, mu, 500) // down, not to the mark: a wake must leave it waiting
	mu.Lock()
	cs.wakeDrain()
	mu.Unlock()
	select {
	case err := <-done:
		t.Fatalf("WaitDrain returned %v with 500 unsent and a mark of 400", err)
	case <-time.After(50 * time.Millisecond):
	}
	setUnsent(cs, mu, 400)
	mu.Lock()
	cs.wakeDrain()
	mu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitDrain = %v, want nil at the mark", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitDrain not woken when the queue reached its mark")
	}
	if got := q.Unsent(); got != 400 {
		t.Errorf("Unsent = %d, want 400", got)
	}
}

// The ends: a close, a refusal, ctx, and a ctx done before the call.
func TestDrainEnds(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(cs *connState)
		want error
	}{
		{"close", func(cs *connState) { cs.detachClosed = true }, conn.ErrConnClosed},
		{"async close", func(cs *connState) { cs.asyncClosed.Store(true) }, conn.ErrConnClosed},
		{"refused", func(cs *connState) { cs.writeRefused = true }, conn.ErrWriteRefused},
	} {
		t.Run(c.name, func(t *testing.T) {
			cs, q, mu := drainRig()
			setUnsent(cs, mu, 1000)
			done := make(chan error, 1)
			go func() { done <- q.WaitDrain(context.Background(), 0) }()
			time.Sleep(30 * time.Millisecond)
			mu.Lock()
			c.end(cs)
			cs.wakeDrain()
			mu.Unlock()
			select {
			case err := <-done:
				if !errors.Is(err, c.want) {
					t.Fatalf("WaitDrain = %v, want %v", err, c.want)
				}
				if c.want == conn.ErrConnClosed && !errors.Is(err, net.ErrClosed) {
					t.Fatalf("%v does not wrap net.ErrClosed", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("WaitDrain not ended by the close")
			}
		})
	}
	t.Run("ctx", func(t *testing.T) {
		cs, q, mu := drainRig()
		setUnsent(cs, mu, 1000)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if err := q.WaitDrain(ctx, 0); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitDrain = %v, want DeadlineExceeded", err)
		}
		done, cancel2 := context.WithCancel(context.Background())
		cancel2()
		if err := q.WaitDrain(done, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("WaitDrain with a done ctx = %v, want Canceled", err)
		}
		// Neither end poisons the conn: it still drains.
		setUnsent(cs, mu, 0)
		if err := q.WaitDrain(context.Background(), 0); err != nil {
			t.Fatalf("WaitDrain after a ctx ended = %v, want nil", err)
		}
	})
	t.Run("max below zero is zero", func(t *testing.T) {
		cs, q, mu := drainRig()
		setUnsent(cs, mu, 0)
		if err := q.WaitDrain(context.Background(), -5); err != nil {
			t.Fatalf("WaitDrain(-5) on a drained conn = %v, want nil", err)
		}
		setUnsent(cs, mu, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := q.WaitDrain(ctx, -5); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitDrain(-5) with 1 unsent = %v, want it to wait", err)
		}
	})
}

// On an event loop's thread WaitDrain returns ErrWaitOnLoop at once, queued or
// not; Unsent answers; any other goroutine waits as usual.
func TestDrainOnLoopThread(t *testing.T) {
	cs, q, mu := drainRig()
	setUnsent(cs, mu, 1000)
	type res struct {
		unsent int
		err    error
		took   time.Duration
	}
	onLoop := make(chan res, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer conn.RegisterLoopThread()()
		start := time.Now()
		err := q.WaitDrain(context.Background(), 0)
		onLoop <- res{q.Unsent(), err, time.Since(start)}
	}()
	r := <-onLoop
	if !errors.Is(r.err, conn.ErrWaitOnLoop) || r.took > time.Second {
		t.Fatalf("WaitDrain on a loop thread = %v after %v, want ErrWaitOnLoop at once", r.err, r.took)
	}
	if r.unsent != 1000 {
		t.Fatalf("Unsent on a loop thread = %d, want 1000", r.unsent)
	}
	setUnsent(cs, mu, 0)
	onLoop2 := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer conn.RegisterLoopThread()()
		onLoop2 <- q.WaitDrain(context.Background(), 0) // drained, and still refused
	}()
	if err := <-onLoop2; !errors.Is(err, conn.ErrWaitOnLoop) {
		t.Fatalf("WaitDrain on a loop thread of a drained conn = %v, want ErrWaitOnLoop", err)
	}
	// The same goroutine's thread is no loop once the loop's record is gone.
	if err := q.WaitDrain(context.Background(), 0); err != nil {
		t.Fatalf("WaitDrain off the loop on a drained conn = %v, want nil", err)
	}
}

// Before Detach the query is the conn's own: Unsent is what is staged, WaitDrain
// cannot wait.
func TestDrainBeforeDetach(t *testing.T) {
	cs := &connState{}
	cs.writeBuf = make([]byte, 1234)
	if got := cs.Unsent(); got != 1234 {
		t.Errorf("Unsent before Detach = %d, want 1234", got)
	}
	start := time.Now()
	if err := cs.WaitDrain(context.Background(), 0); !errors.Is(err, conn.ErrWaitBeforeDetach) || time.Since(start) > time.Second {
		t.Errorf("WaitDrain before Detach = %v after %v, want ErrWaitBeforeDetach at once", err, time.Since(start))
	}
}
