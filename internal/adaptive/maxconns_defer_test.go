//go:build linux

package adaptive

import (
	"testing"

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
