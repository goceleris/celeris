//go:build linux

package adaptive

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// handOverMock is a mockEngine with the two non-blocking pauses of the native
// sub-engines.
type handOverMock struct {
	*mockEngine
	begins, handOvers atomic.Int32
}

func (m *handOverMock) BeginPauseAccept() {
	m.begins.Add(1)
	m.acceptPaused.Store(true)
}

func (m *handOverMock) BeginHandOver() {
	m.handOvers.Add(1)
	m.acceptPaused.Store(true)
}

// TestSwitchLeavesByHandOver1794: the engine a switch leaves is paused as a
// hand-over, so that a listener with nothing to linger for steers new
// connections away before it closes (celeris#1794); while the caller has
// paused accepting nothing takes the port over, and the pause is an ordinary
// one. A PauseAccept never begins a hand-over.
func TestSwitchLeavesByHandOver1794(t *testing.T) {
	newPair := func() (*handOverMock, *handOverMock, *Engine) {
		a := &handOverMock{mockEngine: newMockEngine(engine.Epoll)}
		b := &handOverMock{mockEngine: newMockEngine(engine.IOUring)}
		e := newFromEngines(a, b, newSyntheticSampler(), resource.Config{Protocol: engine.HTTP1})
		e.freezeCooldown = 0
		return a, b, e
	}

	t.Run("switch", func(t *testing.T) {
		a, b, e := newPair()
		e.performSwitch()
		if (*e.active.Load()).Type() != engine.IOUring {
			t.Fatal("premise: the switch did not happen")
		}
		if got := a.handOvers.Load(); got != 1 {
			t.Errorf("the engine the switch left got %d hand-overs, want 1", got)
		}
		if got := a.begins.Load(); got != 0 {
			t.Errorf("the engine the switch left got %d ordinary pauses, want 0", got)
		}
		if b.handOvers.Load() != 0 || b.begins.Load() != 0 {
			t.Errorf("the engine that became active was paused: %d hand-overs, %d pauses", b.handOvers.Load(), b.begins.Load())
		}
	})

	t.Run("switch while paused", func(t *testing.T) {
		a, _, e := newPair()
		if err := e.PauseAccept(); err != nil {
			t.Fatalf("PauseAccept: %v", err)
		}
		before := a.begins.Load()
		e.performSwitch()
		if (*e.active.Load()).Type() != engine.IOUring {
			t.Fatal("premise: the switch did not happen")
		}
		if got := a.handOvers.Load(); got != 0 {
			t.Errorf("a switch under the caller's pause began %d hand-overs, want 0", got)
		}
		if got := a.begins.Load() - before; got != 1 {
			t.Errorf("a switch under the caller's pause began %d ordinary pauses, want 1", got)
		}
	})

	t.Run("PauseAccept", func(t *testing.T) {
		a, b, e := newPair()
		done := make(chan error, 1)
		go func() { done <- e.PauseAccept() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("PauseAccept: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("PauseAccept did not return")
		}
		if a.handOvers.Load() != 0 || b.handOvers.Load() != 0 {
			t.Errorf("PauseAccept began hand-overs: %d and %d", a.handOvers.Load(), b.handOvers.Load())
		}
	})
}
