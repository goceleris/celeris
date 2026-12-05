//go:build linux

package epoll

import (
	"testing"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// A loop reads CELERIS_WS_YIELD once, when it is made: off unless it is 1.
func TestNewLoopReadsWSYieldOnce(t *testing.T) {
	t.Setenv(engine.WSYieldEnv, "")
	if l := newLoop(0, -1, nil, resource.ResolvedResources{}, resource.Config{}, nil, nil, nil, nil, nil, nil, nil, nil, nil); l.wsYield {
		t.Fatal("a loop made with CELERIS_WS_YIELD unset must have the yield off")
	}
	t.Setenv(engine.WSYieldEnv, "0")
	if l := newLoop(0, -1, nil, resource.ResolvedResources{}, resource.Config{}, nil, nil, nil, nil, nil, nil, nil, nil, nil); l.wsYield {
		t.Fatal("a loop made with CELERIS_WS_YIELD=0 must have the yield off")
	}
	t.Setenv(engine.WSYieldEnv, "1")
	l := newLoop(0, -1, nil, resource.ResolvedResources{}, resource.Config{}, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	if !l.wsYield {
		t.Fatal("a loop made with CELERIS_WS_YIELD=1 must have the yield on")
	}
	// Read once: a later change does not reach a loop that exists.
	t.Setenv(engine.WSYieldEnv, "0")
	if !l.wsYield {
		t.Fatal("the switch is read when the loop is made, not per call")
	}
}

// With the switch on, a pending delivery yields exactly once and clears the
// flag; with it off the yield never happens, whatever the flag says.
func TestYieldAfterWSBatch(t *testing.T) {
	before := wsYields.Load()
	on := &Loop{wsYield: true, wsPending: true}
	on.yieldAfterWSBatch()
	if on.wsPending {
		t.Fatal("the yield must clear the flag")
	}
	if got := wsYields.Load() - before; got != 1 {
		t.Fatalf("switch on, one delivered batch: %d yields, want 1", got)
	}

	before = wsYields.Load()
	off := &Loop{wsYield: false, wsPending: true}
	off.yieldAfterWSBatch()
	if off.wsPending {
		t.Fatal("the flag is cleared even with the switch off")
	}
	if got := wsYields.Load() - before; got != 0 {
		t.Fatalf("switch off: %d yields, want 0", got)
	}
}
