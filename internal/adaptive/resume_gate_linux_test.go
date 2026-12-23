//go:build linux

package adaptive

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/epoll"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// Item 98, the close gate at the switch: the engine a switch pauses keeps its
// listeners open past its linger while the engine the switch made active is
// meant to accept and has no listener; a user's PauseAccept never holds them.
// The epoll package tests the gate itself with two real engines; these tests
// are about the adaptive engine's wiring of it.

// lackingEngine is a real epoll engine whose LacksListener a test overrides.
type lackingEngine struct {
	*epoll.Engine
	lacks atomic.Bool
	calls atomic.Int32
}

func (l *lackingEngine) LacksListener() bool {
	l.calls.Add(1)
	return l.lacks.Load()
}

// TestCloseGate_SwitchHoldsTheOutgoingListenersWhileTheIncomingLacksOne: a
// forced switch whose incoming engine says it has no listener leaves the old
// engine's listeners open (the port keeps both engines' listeners and answers),
// counts the extension, leaves the new engine the active one (nothing is
// reverted), and closes the old listeners once the incoming engine stops
// lacking one.
func TestCloseGate_SwitchHoldsTheOutgoingListenersWhileTheIncomingLacksOne(t *testing.T) {
	p := newEpollPair(t, respHandler{})
	le := &lackingEngine{Engine: p.standby}
	le.lacks.Store(true)
	p.e.secondary, p.e.ctrl.secondary = le, le
	ka := dialKeepAlive(t, p.addr)

	p.e.ForceSwitch()
	if got := p.e.ActiveEngine(); got != engine.Engine(le) {
		t.Fatal("the switch did not complete")
	}
	time.Sleep(700 * time.Millisecond) // well past an immediate close, and past two rechecks
	if n := listenerCount(t, p.addr); n != 2*p.listeners {
		t.Errorf("listeners on the port = %d, want %d: both engines', the outgoing one held open", n, 2*p.listeners)
	}
	if got := p.primary.ListenerCount(); got != p.listeners {
		t.Errorf("outgoing ListenerCount = %d, want %d", got, p.listeners)
	}
	if p.primary.CloseGateExtensions() == 0 || le.calls.Load() == 0 {
		t.Errorf("extensions %d, gate calls %d: the gate was not asked", p.primary.CloseGateExtensions(), le.calls.Load())
	}
	accepting(t, p.addr, "while the outgoing listeners are held")
	if err := ka.do(); err != nil {
		t.Errorf("the open connection was not served: %v", err)
	}
	if got := p.e.ActiveEngine(); got != engine.Engine(le) {
		t.Error("the held listeners reverted the active engine")
	}

	le.lacks.Store(false)
	settledListeners(t, p.addr, p.listeners, "after the incoming engine stopped lacking a listener")
	accepting(t, p.addr, "after the outgoing listeners closed")
	if got := p.primary.ListenerCount(); got != 0 {
		t.Errorf("outgoing ListenerCount = %d after the gate opened, want 0", got)
	}
}

// newLingerPair98 is newEpollPair with TCP_DEFER_ACCEPT on, so that a pause
// lingers (deferlinger.Linger) before it closes.
func newLingerPair98(t *testing.T, h stream.Handler) *epollPair {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	cfg := resource.Config{
		Addr:      addr,
		Protocol:  engine.HTTP1,
		Resources: resource.Resources{Workers: 2},
		ReusePort: true,
	}.WithDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	start := func() *epoll.Engine {
		eng, err := epoll.New(cfg, h)
		if err != nil {
			cancel()
			t.Fatalf("epoll.New: %v", err)
		}
		wg.Go(func() { _ = eng.Listen(ctx) })
		for dl := time.Now().Add(10 * time.Second); eng.Addr() == nil; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(dl) {
				cancel()
				t.Fatal("epoll engine did not bind")
			}
		}
		return eng
	}
	p := &epollPair{addr: addr}
	p.primary, p.standby = start(), start()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	if err := p.standby.PauseAccept(); err != nil {
		t.Fatalf("standby PauseAccept: %v", err)
	}
	p.e = newFromEngines(p.primary, p.standby, newSyntheticSampler(), cfg)
	p.e.ctrl.cooldown = 0
	p.listeners = listenerCount(t, addr)
	if p.listeners == 0 {
		t.Fatal("no listeners on the port")
	}
	return p
}

// TestCloseGate_UserPauseDoesNotHoldTheOutgoingListeners: a user's PauseAccept
// on the adaptive engine pauses both sub-engines. Right after a switch, while
// the old engine still lingers and the new one has just been paused (so it has
// no listener), the old engine must close at the end of its linger as it always
// did, not hold its listeners open for an engine that is not meant to accept.
func TestCloseGate_UserPauseDoesNotHoldTheOutgoingListeners(t *testing.T) {
	old := deferlinger.SetLinger(600 * time.Millisecond)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
	p := newLingerPair98(t, respHandler{})
	p.e.ForceSwitch()
	p.activeIs(t, p.standby, "after the switch")
	time.Sleep(100 * time.Millisecond) // inside the old engine's linger
	// The user's pause finds a zero linger: the new engine closes its listeners
	// at once and has none while the old engine still lingers, which is the
	// moment a gate without the "not paused" condition would hold the old
	// engine's listeners open.
	deferlinger.SetLinger(0)
	if err := p.e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	for dl := time.Now().Add(4 * time.Second); time.Now().Before(dl) && listenerCount(t, p.addr) != 0; time.Sleep(25 * time.Millisecond) {
	}
	if n := listenerCount(t, p.addr); n != 0 {
		t.Fatalf("%d listeners on the port after the user's pause and the linger: the outgoing engine held them open", n)
	}
	if got := p.primary.CloseGateExtensions(); got != 0 {
		t.Errorf("the outgoing engine counted %d extensions under a user pause, want 0", got)
	}
	notAccepting(t, p.addr, "after the user's pause")
	if err := p.e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	accepting(t, p.addr, "after the user's resume")
}
