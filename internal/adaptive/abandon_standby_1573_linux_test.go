//go:build linux

package adaptive

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// bindingSub1573 is a standby that has not bound yet: Addr is nil until bind
// is called (as a real sub-engine's is until its Listen has published it), and
// it counts the Abandon calls it receives.
type bindingSub1573 struct {
	*mockEngine
	bound     atomic.Bool
	abandoned atomic.Int32
}

func (s *bindingSub1573) Addr() net.Addr {
	if !s.bound.Load() {
		return nil
	}
	return s.mockEngine.Addr()
}

func (s *bindingSub1573) Abandon() { s.abandoned.Add(1) }

// activeSub1573 is the active sub-engine, counting its Abandon calls.
type activeSub1573 struct {
	*mockEngine
	abandoned atomic.Int32
}

func (s *activeSub1573) Abandon() { s.abandoned.Add(1) }

// TestAbandonReachesAStandbyThatIsStillBinding1573 forces the window of the
// reader's finding 3: a switch holds e.mu in its bind wait, the standby's Listen
// is running but the standby is in no slot (the switch publishes it only after
// it has bound), and the shutdown's deadline passes: Abandon runs. It must
// abandon that standby too, or its listeners serve after Start returned. It must
// also keep the switch from going on to publish a standby that was abandoned
// while it bound, and from building another one afterwards.
func TestAbandonReachesAStandbyThatIsStillBinding1573(t *testing.T) {
	active := &activeSub1573{mockEngine: newMockEngine(engine.Epoll)}
	lazy := &bindingSub1573{mockEngine: newMockEngine(engine.IOUring)}
	builds := new(atomic.Int32)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	e := &Engine{
		primary:   active,
		cfg:       resource.Config{Protocol: engine.HTTP1},
		logger:    testLogger(),
		startType: engine.Epoll,
	}
	e.buildStandby = func() (engine.Engine, error) {
		builds.Add(1)
		return lazy, nil
	}
	e.ctrl = newController(e.primary, e.secondary, newSyntheticSampler(), e.logger)
	e.ctrl.state.activeIsPrimary = true
	e.ctrl.cooldown = 0
	var ap engine.Engine = active
	e.active.Store(&ap)
	var wg sync.WaitGroup
	wg.Add(1)
	t.Cleanup(func() { wg.Done() })
	e.listenCtx = ctx
	e.listenWG = &wg
	e.listenCancel = cancel
	done := make(chan struct{})
	close(done)
	e.listenDone = done

	switched := make(chan struct{})
	go func() {
		defer close(switched)
		e.ForceSwitch()
	}()
	select {
	case <-lazy.listenStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("not exercised: the standby's Listen never started")
	}

	// The switch is in its bind wait: the standby is in no slot.
	e.slotsMu.Lock()
	inSlot := e.secondary != nil
	e.slotsMu.Unlock()
	if inSlot {
		t.Fatal("not exercised: the standby was published before it bound")
	}

	e.Abandon()
	if n := lazy.abandoned.Load(); n == 0 {
		t.Errorf("a standby that was still binding when Abandon ran was not abandoned: its listeners would serve after Start returned")
	}
	if n := active.abandoned.Load(); n == 0 {
		t.Errorf("the active sub-engine was not abandoned")
	}

	// The standby binds now; the switch must not publish it.
	lazy.bound.Store(true)
	select {
	case <-switched:
	case <-time.After(10 * time.Second):
		t.Fatal("the switch did not end after the standby bound")
	}
	e.slotsMu.Lock()
	published := e.secondary != nil
	e.slotsMu.Unlock()
	if published {
		t.Errorf("a standby abandoned while it bound was published to a slot")
	}

	// And nothing is built after the abandon.
	before := builds.Load()
	e.ForceSwitch()
	if got := builds.Load(); got != before {
		t.Errorf("a switch after Abandon built a standby (%d builds before, %d after)", before, got)
	}
}
