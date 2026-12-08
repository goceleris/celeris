//go:build linux

package iouring

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/platform"
	"github.com/goceleris/celeris/internal/platform/pintest"
)

// The plan is the worker count: the engine starts len(plan.CPUs) workers, pinned
// to the plan's CPUs, whatever number it asked for. The planner makes one entry
// per worker on every host (it holds no loop back for a little CPU), so a plan
// with fewer entries is stood in for here to show the engine follows the plan
// and not the request.
//
// RLIMIT_MEMLOCK bounds the request before it is planned (planWithinMemlock): on
// a runner whose limit funds one worker the planner is asked for one, and the
// stub's plan then cannot be shorter than the request.
//
// Two requests: a user-set count (Config.Workers) and the default.
func TestLoopCountIsThePlanLength1036(t *testing.T) {
	if !pintest.InOwnProcess(t) {
		pintest.RunInOwnProcess(t, 2*time.Minute)
		return
	}
	cpus, err := pintest.AllowedCPUs()
	if err != nil || len(cpus) < 1 {
		t.Fatalf("premise: the process has no allowed CPU: %v (%v)", cpus, err)
	}
	base, _ := pintest.StartupMask()
	for _, tc := range []struct {
		name    string
		workers int // Resources.Workers; 0 = the default
		planLen int
	}{
		{"user-set 6, plan holds 3", 6, 3},
		{"default, plan holds 2", 0, 2},
	} {
		func() {
			old := planWorkerCPUs
			defer func() { planWorkerCPUs = old }()
			var gotN int
			var stub []int
			planWorkerCPUs = func(n int, _ bool) platform.CPUPlan {
				gotN = n
				stub = make([]int, max(min(tc.planLen, n-1), 1))
				for i := range stub {
					stub[i] = cpus[i%len(cpus)]
				}
				return platform.CPUPlan{CPUs: append([]int(nil), stub...), Allowed: cpus}
			}
			var log lockedBuf
			eng, stop := start909(t, tc.workers, &log)
			defer stop()
			// What the engine must run: the plan, which was asked for the
			// request held to what memlock funds.
			planLen := len(stub)
			want := stub
			wantAsked := tc.workers
			if wantAsked == 0 {
				wantAsked = max(runtime.GOMAXPROCS(0), 2)
			}
			if m := MaxWorkersForMemlock(); m > 0 {
				wantAsked = min(wantAsked, m)
			}
			if gotN != wantAsked {
				t.Errorf("%s: the planner was asked for %d workers, want the request held to memlock, %d",
					tc.name, gotN, wantAsked)
			}
			if got := len(eng.workers); got != planLen {
				t.Errorf("%s: %d loops started, the plan holds %d", tc.name, got, planLen)
			}
			if got := eng.NumWorkers(); got != planLen {
				t.Errorf("%s: NumWorkers() = %d, want %d", tc.name, got, planLen)
			}
			if got := eng.Metrics().Workers; got != planLen {
				t.Errorf("%s: Metrics().Workers = %d, want %d", tc.name, got, planLen)
			}
			for i, c := range want {
				if got := eng.workers[i].CPUID(); got != c {
					t.Errorf("%s: loop %d: CPUID() = %d, want %d", tc.name, i, got, c)
				}
			}
			listening := listeningLine1036(t, &log)
			if !strings.Contains(listening, fmt.Sprintf(" workers=%d", planLen)) {
				t.Errorf("%s: the listening line does not say workers=%d:\n%s", tc.name, planLen, log.String())
			}
			running, err := pintest.Census()
			if err != nil {
				t.Fatal(err)
			}
			single := 0
			for _, th := range pintest.Off(running, base) {
				if th.Single() {
					single++
				}
			}
			if single != planLen {
				t.Errorf("%s: %d thread(s) pinned to one CPU, want %d (one per loop): %v",
					tc.name, single, planLen, pintest.Off(running, base))
			}
		}()
	}
}

// listeningLine1036 returns the engine's "engine listening" line, waiting up to
// 10 s for it. Listen publishes the address (what start909 waits for) and logs
// that line after it, so a caller that read the log the moment Addr() turned
// non-nil could see a log without the line (celeris#1036: a CI run on a loaded
// runner did). The line is whole once it is there: one Write per record.
func listeningLine1036(t *testing.T, log *lockedBuf) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		for _, ln := range strings.Split(log.String(), "\n") {
			if strings.Contains(ln, "engine listening") {
				return ln
			}
		}
		if time.Now().After(deadline) {
			t.Errorf("no \"engine listening\" line within 10 s of the address being published:\n%s", log.String())
			return ""
		}
	}
}
