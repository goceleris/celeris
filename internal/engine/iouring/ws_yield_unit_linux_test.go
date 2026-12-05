//go:build linux

package iouring

import (
	"testing"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// A worker reads CELERIS_WS_YIELD once, when it is made: off unless it is 1.
func TestNewWorkerReadsWSYieldOnce(t *testing.T) {
	mk := func() *Worker {
		w, err := newWorker(0, -1, &baseTier{}, nil, resource.ResolvedResources{}, resource.Config{},
			nil, nil, nil, nil, nil, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	t.Setenv(engine.WSYieldEnv, "")
	if mk().wsYield {
		t.Fatal("a worker made with CELERIS_WS_YIELD unset must have the yield off")
	}
	t.Setenv(engine.WSYieldEnv, "0")
	if mk().wsYield {
		t.Fatal("a worker made with CELERIS_WS_YIELD=0 must have the yield off")
	}
	t.Setenv(engine.WSYieldEnv, "1")
	w := mk()
	if !w.wsYield {
		t.Fatal("a worker made with CELERIS_WS_YIELD=1 must have the yield on")
	}
	t.Setenv(engine.WSYieldEnv, "0")
	if !w.wsYield {
		t.Fatal("the switch is read when the worker is made, not per call")
	}
}

// With the switch on, a pending delivery yields exactly once and clears the
// flag; with it off the yield never happens, whatever the flag says. (The bare
// worker has no ring: the submit that precedes the yield on a real one is
// skipped, and is exercised by the engine test.)
func TestYieldAfterWSBatch(t *testing.T) {
	before := wsYields.Load()
	on := &Worker{wsYield: true, wsPending: true}
	on.yieldAfterWSBatch()
	if on.wsPending {
		t.Fatal("the yield must clear the flag")
	}
	if got := wsYields.Load() - before; got != 1 {
		t.Fatalf("switch on, one delivered batch: %d yields, want 1", got)
	}

	before = wsYields.Load()
	off := &Worker{wsYield: false, wsPending: true}
	off.yieldAfterWSBatch()
	if off.wsPending {
		t.Fatal("the flag is cleared even with the switch off")
	}
	if got := wsYields.Load() - before; got != 0 {
		t.Fatalf("switch off: %d yields, want 0", got)
	}
}
