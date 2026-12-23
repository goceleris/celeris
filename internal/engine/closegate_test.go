package engine

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestCloseGateExtendedLogsOncePerPeriodForTheWholeEngine: the throttle is the
// gate's, shared by every loop of the engine: however many loops extend, and
// however often, one call per period says to log, and every call is counted.
func TestCloseGateExtendedLogsOncePerPeriodForTheWholeEngine(t *testing.T) {
	old := CloseGateLogPeriod
	CloseGateLogPeriod = 100 * time.Millisecond
	t.Cleanup(func() { CloseGateLogPeriod = old })

	var g CloseGate
	var logged, calls atomic.Int64
	run := func(workers, each int) {
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for range each {
					calls.Add(1)
					if g.Extended() {
						logged.Add(1)
					}
				}
			})
		}
		wg.Wait()
	}
	run(16, 200)
	if got := logged.Load(); got != 1 {
		t.Errorf("16 workers x 200 extensions inside one period: %d calls said to log, want 1", got)
	}
	if got := g.Extensions(); got != uint64(calls.Load()) {
		t.Errorf("Extensions = %d, want %d: every extension is counted", got, calls.Load())
	}
	time.Sleep(150 * time.Millisecond)
	run(16, 10)
	if got := logged.Load(); got != 2 {
		t.Errorf("after the period: %d calls in all said to log, want 2 (one per period)", got)
	}
}
