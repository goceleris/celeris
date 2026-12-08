//go:build linux

package iouring

import (
	"bytes"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/goceleris/celeris/internal/platform"
)

// RLIMIT_MEMLOCK bounds the request before it is planned: the planner is asked
// for the workers the limit funds, one per worker on the process's allowed
// CPUs, and the cut is logged only when it binds. No ring is built here: the
// planner and the ceiling are stood in.
func TestPlanIsPlannedForTheMemlockCappedCount(t *testing.T) {
	cpus := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	ceiling := func(c int) {
		old := memlockCeiling
		t.Cleanup(func() { memlockCeiling = old })
		memlockCeiling = func() int { return c }
	}
	for _, tc := range []struct {
		name     string
		ceiling  int
		wantN    int
		wantWarn bool
	}{
		{"no ceiling", -1, 12, false},
		{"ceiling above the request: nothing binds", 20, 12, false},
		{"ceiling at the request: nothing binds", 12, 12, false},
		{"ceiling between 8 and 12: it binds", 9, 9, true},
		{"ceiling of 3", 3, 3, true},
		{"one worker funded", 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked int
			old := planWorkerCPUs
			t.Cleanup(func() { planWorkerCPUs = old })
			planWorkerCPUs = func(n int, _ bool) platform.CPUPlan {
				asked = n
				return platform.CPUPlan{CPUs: slices.Clone(cpus[:n]), Allowed: cpus}
			}
			ceiling(tc.ceiling)
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))
			plan := planWithinMemlock(12, false, log)
			if asked != tc.wantN {
				t.Errorf("the planner was asked for %d workers, want %d", asked, tc.wantN)
			}
			if !slices.Equal(plan.CPUs, cpus[:tc.wantN]) {
				t.Errorf("plan CPUs %v, want %v", plan.CPUs, cpus[:tc.wantN])
			}
			warned := strings.Contains(buf.String(), "capped by RLIMIT_MEMLOCK")
			if warned != tc.wantWarn {
				t.Errorf("memlock warning logged = %v, want %v:\n%s", warned, tc.wantWarn, buf.String())
			}
			if tc.wantWarn {
				for _, w := range []string{"requested=12", "capped_to=" + strconv.Itoa(tc.ceiling)} {
					if !strings.Contains(buf.String(), w) {
						t.Errorf("warning lacks %q:\n%s", w, buf.String())
					}
				}
			}
		})
	}
}

// The real planner under a memlock ceiling: the loops are the first CPUs of the
// allowed set, as many as the limit funds, one per worker, on every host.
func TestMemlockCappedPlanIsThePlanForTheCappedCount(t *testing.T) {
	for _, c := range []int{1, 2, 3, 5} {
		old := memlockCeiling
		memlockCeiling = func() int { return c }
		got := planWithinMemlock(8, false, nil)
		memlockCeiling = old
		want := platform.PlanWorkerCPUs(c, false)
		if !slices.Equal(got.CPUs, want.CPUs) {
			t.Errorf("ceiling %d: the plan = %v, the plan for the capped count = %v", c, got.CPUs, want.CPUs)
		}
		if len(got.CPUs) != c {
			t.Errorf("ceiling %d: %d loops planned", c, len(got.CPUs))
		}
	}
}
