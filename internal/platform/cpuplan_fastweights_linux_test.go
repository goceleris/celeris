//go:build linux

package platform

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

// The plan of the loops on a host with little CPUs weighs new connections
// among the loops by the capacity of each loop's CPU, and every plan places
// its loops exactly as origin/main's planner does. These tests hold the
// second half to the golden copy of main's planner (cpuplan_golden_main_
// linux_test.go) and the first half to the capacities of the host the plan
// was measured on.

// planMatchesMain checks one plan against main's: every field main's plan has
// is equal (CPUs, Requested, Allowed, Little, Heterogeneous, Note, RxFree),
// and the two fields this change adds are what wantCapacity says: false for a
// plan that does not weigh (both zero), true for a plan that has little CPUs
// and Workers not set (a state other than not asked).
func planMatchesMain(t *testing.T, what string, numWorkers int, explicit bool, src planSource, wantCapacity bool) CPUPlan {
	t.Helper()
	got := planWorkerCPUs(numWorkers, explicit, src)
	want := goldenMainPlanWorkerCPUs(numWorkers, explicit, src)
	if wantCapacity {
		if got.Capacity == CapacityNotAsked {
			t.Errorf("%s: no capacity state on a plan that weighs: %+v", what, got)
		}
	} else if got.Capacity != CapacityNotAsked || got.Capacities != nil {
		t.Errorf("%s: capacity state %v %v on a plan that does not weigh (main's plan has none)", what, got.Capacity, got.Capacities)
	}
	g := got
	g.Capacity, g.Capacities = CapacityNotAsked, nil
	if !reflect.DeepEqual(g, want) {
		t.Errorf("%s: the plan is not main's\n got  %+v\n want %+v", what, g, want)
	}
	return got
}

// uniformHost is a host with no little CPU, in the shapes the engines meet
// one: the CPUs read alike, the kernel exports no capacity (x86), the
// capacities differ a little (an arm64 server whose firmware reports
// 866 to 1024: no CPU is under half of the largest), and no capacity but the
// CPU parts of /proc/cpuinfo, all the same.
type uniformHost struct {
	name  string
	build func(h *fakeHost, n int)
}

var uniformHosts = []uniformHost{
	{"alike capacities", func(h *fakeHost, n int) {
		for c := range n {
			h.capacity(c, "1024")
		}
	}},
	{"no capacity, no cpuinfo (x86)", func(h *fakeHost, n int) {}},
	{"near-uniform capacities 866-1024", func(h *fakeHost, n int) {
		caps := []string{"1024", "984", "905", "866"}
		for c := range n {
			h.capacity(c, caps[c%len(caps)])
		}
	}},
	{"no capacity, one CPU part", func(h *fakeHost, n int) {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = "0x41:0xd81"
		}
		h.cpuinfo(parts)
	}},
}

// maskShapes are the allowed sets of a process: the whole machine, a taskset
// or a cgroup cpuset (a half, every third CPU, all but CPU 0, one CPU), a mask
// that is unsorted and repeats a CPU, and a mask that cannot be read.
func maskShapes(n int) map[string][]int {
	var third, rest []int
	for c := 0; c < n; c += 3 {
		third = append(third, c)
	}
	for c := 1; c < n; c++ {
		rest = append(rest, c)
	}
	unsorted := slices.Clone(rng(0, n-1))
	slices.Reverse(unsorted)
	unsorted = append(unsorted, 0)
	return map[string][]int{
		"all":            rng(0, n-1),
		"lower half":     rng(0, n/2-1),
		"upper half":     rng(n/2, n-1),
		"every third":    third,
		"all but CPU 0":  rest,
		"one CPU":        {n - 1},
		"unsorted, dups": unsorted,
		"unreadable":     nil,
	}
}

// nodeLayouts are the NUMA node lists a plan is given: one node, two nodes of
// consecutive CPUs, and two nodes of alternating CPUs (the numbering of an SMT
// host whose siblings are the even and the odd CPUs, which is how the node
// lists tell the planner about them: it reads no sibling file).
func nodeLayouts(n int) map[string][][]int {
	var even, odd []int
	for c := range n {
		if c%2 == 0 {
			even = append(even, c)
		} else {
			odd = append(odd, c)
		}
	}
	return map[string][][]int{
		"one node":       nil,
		"two halves":     {rng(0, n/2-1), rng(n/2, n-1)},
		"two alternates": {even, odd},
	}
}

// H1: on a host with no little CPU the plan is main's, for every count,
// whether the count is set or not, every mask and every node layout, on 4 to
// 64 CPUs.
func TestPlanOnHostsWithoutLittleCPUsIsMains(t *testing.T) {
	cases := 0
	for _, n := range []int{4, 8, 16, 32, 64} {
		for _, u := range uniformHosts {
			for maskName, mask := range maskShapes(n) {
				for nodeName, nodes := range nodeLayouts(n) {
					h := newFakeHost(t, mask)
					u.build(h, n)
					h.nodes = nodes
					for _, w := range []int{0, 1, 2, n / 2, n - 1, n, n + 3, 2 * n} {
						for _, explicit := range []bool{false, true} {
							what := fmt.Sprintf("%d CPUs, %s, mask %s, %s, %d workers, explicit %v", n, u.name, maskName, nodeName, w, explicit)
							p := planMatchesMain(t, what, w, explicit, h.src(), false)
							if p.Heterogeneous || len(p.Little) != 0 {
								t.Fatalf("%s: a host with no little CPU planned as heterogeneous: %+v", what, p)
							}
							cases++
						}
					}
				}
			}
		}
	}
	t.Logf("%d plans, each equal to main's", cases)
}

// The plan of a host whose CPUs are alike is also what the rule of the
// engines has always said: the i-th allowed CPU for the i-th worker, wrapping.
// A table of the cases the engines meet, independent of the golden copy.
func TestPlanOnAlikeHostsIsTheMaskInOrder(t *testing.T) {
	for _, n := range []int{4, 8, 16, 32, 64} {
		h := newFakeHost(t, rng(0, n-1))
		for c := range n {
			h.capacity(c, "1024")
		}
		eq(t, fmt.Sprintf("%d CPUs, default count", n), planWorkerCPUs(n, false, h.src()).CPUs, rng(0, n-1))
		eq(t, fmt.Sprintf("%d CPUs, half the count", n), planWorkerCPUs(n/2, false, h.src()).CPUs, rng(0, n/2-1))
		wrapped := append(rng(0, n-1), 0, 1)
		eq(t, fmt.Sprintf("%d CPUs, two more than CPUs", n), planWorkerCPUs(n+2, true, h.src()).CPUs, wrapped)
	}
	h := newFakeHost(t, []int{1, 3, 5, 7})
	for c := range 8 {
		h.capacity(c, "1024")
	}
	eq(t, "restricted mask", planWorkerCPUs(6, false, h.src()).CPUs, []int{1, 3, 5, 7, 1, 3})
}

// msr1Real is msr1's /sys/devices/system/cpu/cpuN/cpu_capacity as the run
// that measured it read it: CPUs 0-1 1024, 10-11 984, 6-7 905, 8-9 866 (the
// A720s) and 2-5 279 (the A520s). It is the map of the #1581 description; the
// run's own SEPPLAN and SUTKNOB lines hold the loop CPUs (0-1,6-11 on main),
// not the capacities.
func msr1Real(t *testing.T, allowed []int) *fakeHost {
	t.Helper()
	h := newFakeHost(t, allowed)
	for c, v := range msr1RealCapacities {
		h.capacity(c, strconv.Itoa(v))
	}
	return h
}

var msr1RealCapacities = map[int]int{
	0: 1024, 1: 1024, 10: 984, 11: 984, 6: 905, 7: 905, 8: 866, 9: 866,
	2: 279, 3: 279, 4: 279, 5: 279,
}

// loopWeights is the weight of each loop of a plan, in loop order, as
// internal/capweight gives it (weightsOf): the capacity of the loop's CPU over
// the loops on that CPU.
func loopWeights(p CPUPlan) []float64 {
	onCPU := map[int]int{}
	for _, c := range p.CPUs {
		onCPU[c]++
	}
	w := make([]float64, len(p.CPUs))
	for i, c := range p.CPUs {
		w[i] = float64(p.Capacities[c]) / float64(onCPU[c])
	}
	return w
}

// The plan of msr1, pinned: eight loops on the CPUs main plans them on
// (0-1 and 6-11, none on the little CPUs 2-5), each weighed by its CPU's
// capacity. This is the plan the SEP1581 run's main arm had (single=8
// loop_cpus=0-1,6-11), with the weights.
func TestPlanMSR1HasMainsLoopsWithWeights(t *testing.T) {
	h := msr1Real(t, rng(0, 11))
	p := planMatchesMain(t, "msr1, 12 workers", 12, false, h.src(), true)
	eq(t, "cpus", p.CPUs, []int{0, 1, 6, 7, 8, 9, 10, 11})
	eq(t, "little", p.Little, []int{2, 3, 4, 5})
	if p.Capacity != CapacityDiffer {
		t.Errorf("capacity state %v, want %v", p.Capacity, CapacityDiffer)
	}
	eq(t, "capacities", p.Capacities, map[int]int{0: 1024, 1: 1024, 6: 905, 7: 905, 8: 866, 9: 866, 10: 984, 11: 984})
	eq(t, "weights, in loop order", loopWeights(p), []float64{1024, 1024, 905, 905, 866, 866, 984, 984})
	if p.Pinned() != 8 || p.Requested != 12 {
		t.Errorf("Pinned() = %d, Requested = %d, want 8 and 12", p.Pinned(), p.Requested)
	}
}

// With Workers set the plan is main's and carries nothing to weigh by: the
// user's count is honoured as it is on main, and the kernel's even spread
// stays. Counts below, at and above the big CPUs.
func TestPlanWithWorkersSetIsMainsAndDoesNotWeigh(t *testing.T) {
	h := msr1Real(t, rng(0, 11))
	for w := 0; w <= 20; w++ {
		planMatchesMain(t, "msr1, explicit "+strconv.Itoa(w), w, true, h.src(), false)
	}
	eq(t, "explicit 9 wraps over the big CPUs", planWorkerCPUs(9, true, h.src()).CPUs, []int{0, 1, 6, 7, 8, 9, 10, 11, 0})
}

// A default count below the big CPUs (GOMAXPROCS lowered by a CPU quota) is
// main's: the first big CPUs in mask order, not the fastest ones. The weights
// follow the CPUs the loops are on.
func TestPlanDefaultCountBelowTheBigCPUsIsMains(t *testing.T) {
	h := msr1Real(t, rng(0, 11))
	for w := 0; w <= 20; w++ {
		planMatchesMain(t, "msr1, default "+strconv.Itoa(w), w, false, h.src(), true)
	}
	p := planWorkerCPUs(4, false, h.src())
	eq(t, "cpus(4): main's CPUs, not the 4 fastest (0, 1, 10, 11)", p.CPUs, []int{0, 1, 6, 7})
	eq(t, "weights(4)", loopWeights(p), []float64{1024, 1024, 905, 905})
	// Two loops on two CPUs of one capacity: nothing to weigh.
	p = planWorkerCPUs(2, false, h.src())
	eq(t, "cpus(2)", p.CPUs, []int{0, 1})
	if p.Capacity != CapacityAlike || p.Capacities != nil {
		t.Errorf("two loops on CPUs of capacity 1024: state %v %v, want %v and none", p.Capacity, p.Capacities, CapacityAlike)
	}
}

// A user's CPU set (taskset, a cgroup cpuset) on a host with little CPUs: main's
// plan inside it, and weights only over the loops it holds.
func TestPlanInsideAUsersCPUSetIsMains(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed []int
		weighs  bool
		cpus    []int
	}{
		{"the big CPUs only", []int{6, 7, 8, 9, 10, 11}, false, []int{6, 7, 8, 9, 10, 11}},
		{"the little CPUs only", []int{2, 3, 4, 5}, false, []int{2, 3, 4, 5}},
		{"one big and the little CPUs", []int{0, 2, 3, 4, 5}, true, []int{0}},
		{"two big CPUs and a little one", []int{1, 5, 8}, true, []int{1, 8}},
		{"unsorted and with a repeat", []int{11, 3, 0, 11, 7}, true, []int{0, 7, 11}},
		{"the whole machine", rng(0, 11), true, []int{0, 1, 6, 7, 8, 9, 10, 11}},
	} {
		h := msr1Real(t, tc.allowed)
		for w := 0; w <= 14; w++ {
			for _, explicit := range []bool{false, true} {
				planMatchesMain(t, fmt.Sprintf("%s, %d workers, explicit %v", tc.name, w, explicit), w, explicit, h.src(), tc.weighs && !explicit)
			}
		}
		if tc.cpus != nil {
			eq(t, tc.name+": the loops of 14 workers", slices.Compact(slices.Sorted(slices.Values(planWorkerCPUs(14, false, h.src()).CPUs))), tc.cpus)
		}
	}
}

// A host whose little CPUs are known by the CPU parts of /proc/cpuinfo only
// (the kernel exports no capacity): main's plan, and no weight, because none
// is known.
func TestPlanLittleByCPUPartHasNoWeights(t *testing.T) {
	h := newFakeHost(t, rng(0, 7))
	parts := make([]string, 8)
	for i := range parts {
		parts[i] = "0x41:0xd81"
		if i < 4 {
			parts[i] = "0x41:0xd80" // Cortex-A520
		}
	}
	h.cpuinfo(parts)
	p := planMatchesMain(t, "A520s and others by part", 8, false, h.src(), true)
	eq(t, "cpus", p.CPUs, []int{4, 5, 6, 7})
	eq(t, "little", p.Little, []int{0, 1, 2, 3})
	if p.Capacity != CapacityAbsent || p.Capacities != nil {
		t.Errorf("state %v %v, want %v and none", p.Capacity, p.Capacities, CapacityAbsent)
	}
}

// A cut plan (io_uring under RLIMIT_MEMLOCK) weighs what it keeps: the cut to
// loops on CPUs of one capacity has nothing to weigh, and a longer cut keeps
// the capacities of its CPUs only.
func TestPlanTruncateKeepsTheWeightsOfWhatItKeeps(t *testing.T) {
	h := msr1Real(t, rng(0, 11))
	p := planWorkerCPUs(12, false, h.src())
	q := p.Truncate(2, "RLIMIT_MEMLOCK")
	eq(t, "cpus", q.CPUs, []int{0, 1})
	if q.Capacity != CapacityAlike || q.Capacities != nil {
		t.Errorf("cut to CPUs 0, 1: state %v %v, want %v and none", q.Capacity, q.Capacities, CapacityAlike)
	}
	q = p.Truncate(4, "RLIMIT_MEMLOCK")
	eq(t, "cpus(4)", q.CPUs, []int{0, 1, 6, 7})
	if q.Capacity != CapacityDiffer {
		t.Errorf("cut to CPUs 0, 1, 6, 7: state %v, want %v", q.Capacity, CapacityDiffer)
	}
	eq(t, "capacities(4)", q.Capacities, map[int]int{0: 1024, 1: 1024, 6: 905, 7: 905})
	// The plan that was cut is unchanged.
	eq(t, "the uncut plan", p.CPUs, []int{0, 1, 6, 7, 8, 9, 10, 11})
	// A plan that does not weigh stays so.
	u := newFakeHost(t, rng(0, 7))
	if q := planWorkerCPUs(8, false, u.src()).Truncate(3, "RLIMIT_MEMLOCK"); q.Capacity != CapacityNotAsked || q.Capacities != nil {
		t.Errorf("a plan without little CPUs, cut: state %v %v", q.Capacity, q.Capacities)
	}
}
