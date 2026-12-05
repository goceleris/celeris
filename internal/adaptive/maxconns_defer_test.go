//go:build linux

package adaptive

import (
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/resource"
)

func mockPairWithLimit(t *testing.T, lim *limit.Limiter) (*Engine, *mockEngine, *mockEngine) {
	t.Helper()
	primary := newMockEngine(engine.Epoll)
	secondary := newMockEngine(engine.IOUring)
	e := newFromEngines(primary, secondary, newSyntheticSampler(), resource.Config{Protocol: engine.HTTP1, ConnLimiter: lim})
	e.ctrl.cooldown = 0
	_ = secondary.PauseAccept()
	secondary.pauseCalls.Store(0)
	return e, primary, secondary
}

// A switch waits while the limit is reached, and goes ahead once a slot is
// free; each deferral is counted and logged once per episode.
func TestSwitchWaitsWhileTheLimitIsReached(t *testing.T) {
	lim := limit.New(2)
	e, _, _ := mockPairWithLimit(t, lim)
	lim.TryAcquire()
	lim.TryAcquire()

	e.ForceSwitch()
	e.ForceSwitch()
	if a := e.ActiveEngine().Type(); a != engine.Epoll {
		t.Fatalf("a switch at the limit went ahead (active %v)", a)
	}
	if n := e.SwitchRejectedCount(); n != 2 {
		t.Fatalf("SwitchRejectedCount = %d after two deferred switches, want 2", n)
	}

	lim.Release() // a slot is free
	e.ForceSwitch()
	if a := e.ActiveEngine().Type(); a != engine.IOUring {
		t.Fatalf("the switch did not go ahead with a free slot (active %v)", a)
	}
}

// Under a user's PauseAccept the listeners are closed and nobody waits in an
// accept queue: the switch is not deferred for the limit.
func TestSwitchNotDeferredUnderAUserPause(t *testing.T) {
	lim := limit.New(1)
	e, _, _ := mockPairWithLimit(t, lim)
	lim.TryAcquire()
	if err := e.PauseAccept(); err != nil {
		t.Fatal(err)
	}
	before := e.SwitchRejectedCount()
	e.ForceSwitch()
	if a := e.ActiveEngine().Type(); a != engine.IOUring {
		t.Fatalf("a switch under a user pause was deferred for the limit (active %v)", a)
	}
	if n := e.SwitchRejectedCount(); n != before {
		t.Fatalf("SwitchRejectedCount moved from %d to %d under a user pause", before, n)
	}
}

// The deferral is for load. A server at the limit whose io_uring is erroring
// falls back to epoll at once (the error-rate safety revert never waits for a
// slot), while a promotion driven by load at the same limit waits.
func TestFaultDrivenFallbackIsNotDeferredAtTheLimit(t *testing.T) {
	now := time.Now()

	// Fault: io_uring active and erroring, the limit reached.
	lim := limit.New(2)
	lim.TryAcquire()
	lim.TryAcquire()
	sampler := newSyntheticSampler()
	e := newFromEngines(newMockEngine(engine.IOUring), newMockEngine(engine.Epoll), sampler,
		resource.Config{Protocol: engine.HTTP1, ConnLimiter: lim})
	e.ctrl.cooldown = 0
	sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 64, ErrorRate: 0.5})
	before := e.SwitchRejectedCount()
	e.evalTick(now)
	if a := e.ActiveEngine().Type(); a != engine.Epoll {
		t.Fatalf("the fallback from an erroring io_uring was held at the limit (active %v)", a)
	}
	if n := e.SwitchRejectedCount(); n != before {
		t.Fatalf("the fault-driven fallback was counted as deferred (%d to %d)", before, n)
	}

	// Load: epoll active under heavy load, the limit reached: the promotion waits.
	lim2 := limit.New(2)
	lim2.TryAcquire()
	lim2.TryAcquire()
	sampler2 := newSyntheticSampler()
	e2 := newFromEngines(newMockEngine(engine.Epoll), newMockEngine(engine.IOUring), sampler2,
		resource.Config{Protocol: engine.HTTP1, ConnLimiter: lim2})
	e2.ctrl.cooldown = 0
	e2.ctrl.connSwitchEnabled = true
	sampler2.Set(engine.Epoll, TelemetrySnapshot{ConnsPerWorker: 4096})
	e2.evalTick(now)
	if a := e2.ActiveEngine().Type(); a != engine.Epoll {
		t.Fatalf("a load-driven promotion went ahead at the limit (active %v)", a)
	}
	if n := e2.SwitchRejectedCount(); n != 1 {
		t.Fatalf("SwitchRejectedCount = %d after a deferred promotion, want 1", n)
	}
	lim2.Release()
	e2.evalTick(now.Add(time.Second))
	if a := e2.ActiveEngine().Type(); a != engine.IOUring {
		t.Fatalf("the promotion did not go ahead once a slot was free (active %v)", a)
	}
}
