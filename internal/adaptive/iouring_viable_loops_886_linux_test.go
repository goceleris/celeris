//go:build linux

package adaptive

import (
	"runtime"
	"testing"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// ioUringViable compares the loops the engines start with the RLIMIT_MEMLOCK
// worker ceiling. The engines start one loop per worker on every host (the CPU
// plan has one entry per worker, big.LITTLE hosts included), so the loops they
// start are the resolved worker count: the default GOMAXPROCS, or the
// Config.Workers the user set. Before the default loop plan went back to one
// pinned loop per allowed CPU, a big.LITTLE host started fewer loops than that
// and a ceiling inside the gap kept the engine on io_uring (celeris#886 item
// 30); the gap is gone, so a ceiling below the worker count keeps the engine off
// io_uring on every host.

// withGOMAXPROCS886 sets GOMAXPROCS, the default worker request, for the test.
func withGOMAXPROCS886(t *testing.T, n int) {
	t.Helper()
	prev := runtime.GOMAXPROCS(n)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
}

// TestIOUringViableCountsTheWorkersTheEnginesStart886: 12 workers (msr1's
// GOMAXPROCS) are 12 loops, so a ceiling of 8 to 11 is not enough.
func TestIOUringViableCountsTheWorkersTheEnginesStart886(t *testing.T) {
	withGOMAXPROCS886(t, 12)
	for _, tc := range []struct {
		ceiling int
		want    bool
	}{
		{-1, true}, // no ceiling
		{13, true},
		{12, true}, // exactly funds the 12 loops
		{11, false},
		{9, false},
		{8, false},
		{1, false},
	} {
		withMemlock(t, tc.ceiling)
		if got := ioUringViable(viableProfile(), resource.Config{}); got != tc.want {
			t.Errorf("memlock ceiling %d, 12 workers: ioUringViable = %v, want %v", tc.ceiling, got, tc.want)
		}
	}
}

// TestIOUringViableCountsAUserSetWorkerCount886: a Config.Workers is the loop
// count, wherever the CPUs are alike or not.
func TestIOUringViableCountsAUserSetWorkerCount886(t *testing.T) {
	cfg := resource.Config{Resources: resource.Resources{Workers: 10}}
	withMemlock(t, 10)
	if !ioUringViable(viableProfile(), cfg) {
		t.Error("10 workers, ceiling 10: not viable")
	}
	withMemlock(t, 9)
	if ioUringViable(viableProfile(), cfg) {
		t.Error("10 workers, ceiling 9: viable")
	}
}

// TestChooseStartEngineUsesTheWorkerCount886: the WorkloadHint=HighConcurrency
// start on io_uring needs a ceiling that funds the workers.
func TestChooseStartEngineUsesTheWorkerCount886(t *testing.T) {
	t.Setenv("CELERIS_ADAPTIVE_START", "")
	withGOMAXPROCS886(t, 12)
	cfg := resource.Config{Protocol: engine.HTTP1, Resources: resource.Resources{WorkloadHint: resource.WorkloadHighConcurrency}}
	withMemlock(t, 12)
	if got := chooseStartEngine(viableProfile(), cfg); got != engine.IOUring {
		t.Errorf("chooseStartEngine = %v with a ceiling of 12 for 12 workers, want io_uring", got)
	}
	withMemlock(t, 10)
	if got := chooseStartEngine(viableProfile(), cfg); got != engine.Epoll {
		t.Errorf("chooseStartEngine = %v with a ceiling of 10 for 12 workers, want epoll", got)
	}
}
