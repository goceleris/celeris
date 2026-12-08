//go:build linux

package platform

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeHost is a machine for the planner: the CPUs the process may run on
// (its mask) and, optionally, the CPU lists of its NUMA nodes.
type fakeHost struct {
	t       *testing.T
	allowed []int
	nodes   [][]int
	// caps, when set, is the capacity each CPU exports (a CPU missing from
	// it exports none), and the plan is asked to place by capacity.
	caps map[int]int
}

func newFakeHost(t *testing.T, allowed []int) *fakeHost {
	t.Helper()
	return &fakeHost{t: t, allowed: allowed}
}

func (h *fakeHost) src() planSource {
	src := planSource{
		allowed:  func() ([]int, error) { return h.allowed, nil },
		nodeCPUs: h.nodes,
	}
	if h.caps != nil {
		src.capacity = func(cpu int) (int, bool) {
			v, ok := h.caps[cpu]
			return v, ok && v > 0
		}
	}
	return src
}

func rng(lo, hi int) []int {
	var out []int
	for c := lo; c <= hi; c++ {
		out = append(out, c)
	}
	return out
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

// msr1 is the arm64 big.LITTLE host the loop plan was decided on: 12 CPUs,
// 0-1 and 6-11 Cortex-A720s, 2-5 Cortex-A520s (celeris#1036 kept loops off
// those four; v1.6.0 puts one pinned loop on every allowed CPU again, as
// v1.5.11 did). A plan not asked to place by capacity reads none, so these
// tests name only the mask; TestPlanByCapacity* give it msr1's capacities.
const msr1CPUs = 12

// The decision: on the 12-CPU big.LITTLE host with the whole mask the default
// plan (12 workers, GOMAXPROCS) is 12 loops, one on each of the CPUs 0-11, the
// little ones 2-5 included, every one pinned.
func TestPlanMSR1LikeOneLoopPerCPU(t *testing.T) {
	h := newFakeHost(t, rng(0, msr1CPUs-1))
	p := planWorkerCPUs(12, h.src())
	eq(t, "cpus(12)", p.CPUs, rng(0, 11))
	eq(t, "allowed", p.Allowed, rng(0, 11))
	for i, c := range p.CPUs {
		if c < 0 {
			t.Errorf("loop %d is unpinned (%d)", i, c)
		}
	}
	// Fewer workers than CPUs: the first CPUs in order, one loop each.
	eq(t, "cpus(4)", planWorkerCPUs(4, h.src()).CPUs, []int{0, 1, 2, 3})
	eq(t, "cpus(8)", planWorkerCPUs(8, h.src()).CPUs, rng(0, 7))
	eq(t, "cpus(0)", planWorkerCPUs(0, h.src()).CPUs, []int{})
	// More workers than CPUs (a user-set Config.Workers): every CPU holds a
	// loop before any holds a second, then the order repeats.
	eq(t, "cpus(13)", planWorkerCPUs(13, h.src()).CPUs, append(rng(0, 11), 0))
	eq(t, "cpus(16)", planWorkerCPUs(16, h.src()).CPUs, append(rng(0, 11), rng(0, 3)...))
	// The plan has one entry per worker asked for, whatever the count.
	for n := 0; n <= 30; n++ {
		if got := len(planWorkerCPUs(n, h.src()).CPUs); got != n {
			t.Errorf("%d workers: %d loops planned", n, got)
		}
	}
}

// A mask smaller than the machine (a container with a CPU set, taskset, a
// cgroup cpuset): the plan is over the allowed CPUs only. The same 12-CPU
// machine with the mask 0-5 gets 6 loops on those six CPUs, and no loop is
// planned on a CPU outside the mask (celeris#909 keeps that; v1.5.11 did not).
func TestPlanMaskSmallerThanTheMachine(t *testing.T) {
	h := newFakeHost(t, rng(0, 5))
	p := planWorkerCPUs(6, h.src()) // GOMAXPROCS is 6 under that mask
	eq(t, "cpus(6)", p.CPUs, rng(0, 5))
	eq(t, "allowed", p.Allowed, rng(0, 5))
	// A mask that holds only the CPUs of one kind of a big.LITTLE machine, and
	// one that mixes them, are the same to the planner: the mask is the set.
	for name, mask := range map[string][]int{
		"little only 2-5":          rng(2, 5),
		"big only 0-1,6-11":        append(rng(0, 1), rng(6, 11)...),
		"mixed 0-1,4-5,7":          {0, 1, 4, 5, 7},
		"high half 6-11":           rng(6, 11),
		"not contiguous, unsorted": {9, 3, 0, 11, 5},
	} {
		h := newFakeHost(t, mask)
		want := slices.Clone(mask)
		slices.Sort(want)
		eq(t, name+": one loop per allowed CPU", planWorkerCPUs(len(mask), h.src()).CPUs, want)
		for _, workers := range []int{1, len(mask), len(mask) + 1, 2*len(mask) + 3} {
			for i, c := range planWorkerCPUs(workers, h.src()).CPUs {
				if !slices.Contains(mask, c) {
					t.Errorf("%s: %d workers: loop %d planned on CPU %d, outside the mask %v", name, workers, i, c, mask)
				}
			}
		}
	}
}

// A mask that is a single CPU: every loop the plan holds is on that CPU.
func TestPlanSingleCPUMaskOnABigLittleMachine(t *testing.T) {
	for _, cpu := range []int{0, 3, 7, 11} {
		h := newFakeHost(t, []int{cpu})
		eq(t, "1 worker", planWorkerCPUs(1, h.src()).CPUs, []int{cpu})
		// Config.Workers has a minimum of 2: two loops share the one CPU.
		eq(t, "2 workers", planWorkerCPUs(2, h.src()).CPUs, []int{cpu, cpu})
		eq(t, "5 workers", planWorkerCPUs(5, h.src()).CPUs, []int{cpu, cpu, cpu, cpu, cpu})
	}
}

// An explicit Config.Workers larger than the mask: the plan fills each allowed
// CPU once before it repeats one (so the loops per CPU differ by at most one),
// and never leaves the mask.
func TestPlanWorkersLargerThanTheMask(t *testing.T) {
	h := newFakeHost(t, rng(0, 5))
	eq(t, "7 workers", planWorkerCPUs(7, h.src()).CPUs, []int{0, 1, 2, 3, 4, 5, 0})
	eq(t, "12 workers", planWorkerCPUs(12, h.src()).CPUs, append(rng(0, 5), rng(0, 5)...))
	eq(t, "13 workers", planWorkerCPUs(13, h.src()).CPUs, append(append(rng(0, 5), rng(0, 5)...), 0))
	h = newFakeHost(t, []int{4, 9})
	eq(t, "5 workers on {4,9}", planWorkerCPUs(5, h.src()).CPUs, []int{4, 9, 4, 9, 4})
	// The first n entries of a plan are the plan for n workers.
	for n := 0; n <= 20; n++ {
		full := planWorkerCPUs(20, newFakeHost(t, rng(0, 5)).src()).CPUs
		eq(t, "prefix", planWorkerCPUs(n, newFakeHost(t, rng(0, 5)).src()).CPUs, full[:n])
	}
}

// A host with two NUMA nodes (here a 12-CPU host of 0-5 and 6-11): the loops
// take the nodes in turn, every CPU holds a loop before any holds a second.
func TestPlanTwoNodeMachine(t *testing.T) {
	h := newFakeHost(t, rng(0, 11))
	h.nodes = [][]int{rng(0, 5), rng(6, 11)}
	eq(t, "12 loops", planWorkerCPUs(12, h.src()).CPUs, []int{0, 6, 1, 7, 2, 8, 3, 9, 4, 10, 5, 11})
	eq(t, "5 loops", planWorkerCPUs(5, h.src()).CPUs, []int{0, 6, 1, 7, 2})
	eq(t, "14 loops", planWorkerCPUs(14, h.src()).CPUs, []int{0, 6, 1, 7, 2, 8, 3, 9, 4, 10, 5, 11, 0, 6})
	// The mask 0-5 covers one node: the plan is the plain order of the mask.
	h = newFakeHost(t, rng(0, 5))
	h.nodes = [][]int{rng(0, 5), rng(6, 11)}
	eq(t, "mask on one node", planWorkerCPUs(6, h.src()).CPUs, rng(0, 5))
	// The mask 0-2,9-11 covers both: 3 from each node, in turn.
	h = newFakeHost(t, append(rng(0, 2), rng(9, 11)...))
	h.nodes = [][]int{rng(0, 5), rng(6, 11)}
	eq(t, "mask on both nodes", planWorkerCPUs(6, h.src()).CPUs, []int{0, 9, 1, 10, 2, 11})
}

func TestPlanTasksetOnAHomogeneousHost(t *testing.T) {
	h := newFakeHost(t, rng(4, 7)) // taskset -c 4-7 on an 8-CPU x86 host
	eq(t, "cpus(4)", planWorkerCPUs(4, h.src()).CPUs, []int{4, 5, 6, 7})
	eq(t, "cpus(6)", planWorkerCPUs(6, h.src()).CPUs, []int{4, 5, 6, 7, 4, 5})
	h = newFakeHost(t, []int{1, 2, 3})
	eq(t, "cpus(3)", planWorkerCPUs(3, h.src()).CPUs, []int{1, 2, 3})
}

func TestPlanX86LikeHomogeneousIsTheOldRule(t *testing.T) {
	h := newFakeHost(t, rng(0, 7))
	eq(t, "cpus", planWorkerCPUs(10, h.src()).CPUs, []int{0, 1, 2, 3, 4, 5, 6, 7, 0, 1})
}

func TestPlanSingleCPU(t *testing.T) {
	h := newFakeHost(t, []int{5})
	eq(t, "one worker", planWorkerCPUs(1, h.src()).CPUs, []int{5})
	eq(t, "three workers", planWorkerCPUs(3, h.src()).CPUs, []int{5, 5, 5})
}

// A default count (Workers not set) on a host of alike CPUs is one loop per
// CPU: no loops are held back (the reserve of #1301 is removed).
func TestPlanDefaultIsOneLoopPerCPU(t *testing.T) {
	for _, n := range []int{1, 2, 3, 4, 8, 16, 32} {
		h := newFakeHost(t, rng(0, n-1))
		eq(t, strconv.Itoa(n)+" CPUs", planWorkerCPUs(n, h.src()).CPUs, rng(0, n-1))
	}
}

func TestPlanAllowedErrorFallsBackToTheCPUCount(t *testing.T) {
	h := newFakeHost(t, nil)
	src := h.src()
	src.allowed = func() ([]int, error) { return nil, errors.New("boom") }
	p := planWorkerCPUs(3, src)
	if len(p.CPUs) != 3 || p.CPUs[0] != 0 {
		t.Errorf("fallback plan: %+v", p)
	}
}

func TestPlanNUMAIntersectsTheMask(t *testing.T) {
	// Two nodes, 0-3 and 4-7. The mask 2-3,4-6 keeps two CPUs of node 0 and
	// three of node 1. Workers alternate between the nodes, each taking its
	// next allowed CPU, and the node that runs out is skipped: every allowed
	// CPU gets a loop before one gets a second, and none leaves the mask.
	h := newFakeHost(t, []int{2, 3, 4, 5, 6})
	h.nodes = [][]int{rng(0, 3), rng(4, 7)}
	eq(t, "interleave", planWorkerCPUs(5, h.src()).CPUs, []int{2, 4, 3, 5, 6})
	eq(t, "wrap", planWorkerCPUs(7, h.src()).CPUs, []int{2, 4, 3, 5, 6, 2, 4})
	// A node the mask excludes entirely contributes nothing: its turns do not
	// fall back to CPUs the other node already used.
	h = newFakeHost(t, []int{4, 5, 6, 7})
	h.nodes = [][]int{rng(0, 3), rng(4, 7)}
	eq(t, "one node of two", planWorkerCPUs(4, h.src()).CPUs, []int{4, 5, 6, 7})
	// No node list intersects the mask (stale sysfs): plain round-robin on the set.
	h = newFakeHost(t, []int{8, 9})
	h.nodes = [][]int{rng(0, 3), rng(4, 7)}
	eq(t, "no intersection", planWorkerCPUs(3, h.src()).CPUs, []int{8, 9, 8})
	// A member no node lists (stale sysfs) comes after the nodes' CPUs.
	h = newFakeHost(t, []int{2, 3, 9})
	h.nodes = [][]int{rng(0, 3), rng(4, 7)}
	eq(t, "unlisted member", planWorkerCPUs(4, h.src()).CPUs, []int{2, 3, 9, 2})
}

// celeris#909 (review of #973): a cpuset or taskset that covers one NUMA node,
// or covers the nodes unevenly, must give every allowed CPU a loop before any
// CPU gets a second, whatever the number of loops. The first version of the
// interleave alternated over every node, and the turns of a node the mask left
// short or empty went to CPUs the other node had already used.
func TestPlanNUMARestrictedShapesBalanceTheLoops(t *testing.T) {
	cases := []struct {
		name    string
		allowed []int
		nodes   [][]int
	}{
		{"one socket of two, 4 CPUs", rng(4, 7), [][]int{rng(0, 3), rng(4, 7)}},
		{"one socket of two, 32 CPUs", rng(32, 63), [][]int{rng(0, 31), rng(32, 63)}},
		{"the other socket", rng(0, 31), [][]int{rng(0, 31), rng(32, 63)}},
		{"uneven cover 2+3", []int{2, 3, 4, 5, 6}, [][]int{rng(0, 3), rng(4, 7)}},
		{"kubernetes-like 2-7,8-9", append(rng(2, 7), 8, 9), [][]int{rng(0, 7), rng(8, 15)}},
		{"three nodes, one empty", append(rng(0, 1), rng(8, 11)...), [][]int{rng(0, 3), rng(4, 7), rng(8, 11)}},
		{"unrestricted, nodes of 2 and 14", rng(0, 15), [][]int{rng(0, 1), rng(2, 15)}},
		{"unrestricted, an empty node", rng(0, 15), [][]int{rng(0, 15), nil}},
		{"unrestricted, equal nodes", rng(0, 7), [][]int{rng(0, 3), rng(4, 7)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t, tc.allowed)
			h.nodes = tc.nodes
			for workers := 0; workers <= 2*len(tc.allowed)+3; workers++ {
				plan := planWorkerCPUs(workers, h.src()).CPUs
				count := map[int]int{}
				for _, c := range plan {
					count[c]++
				}
				lo, hi := workers, 0 // loops per allowed CPU
				for _, c := range tc.allowed {
					lo, hi = min(lo, count[c]), max(hi, count[c])
					delete(count, c)
				}
				if len(count) > 0 {
					t.Fatalf("%d workers: plan %v leaves the mask %s", workers, plan, FormatCPUs(tc.allowed))
				}
				if hi-lo > 1 { // the first worker count that fails is enough
					t.Fatalf("%d workers on %d allowed CPUs: plan %v puts %d loops on one CPU and %d on another",
						workers, len(tc.allowed), plan, hi, lo)
				}
			}
		})
	}
}

func TestFormatCPUs(t *testing.T) {
	eq(t, "ranges", FormatCPUs([]int{11, 0, 1, 6, 7, 8, 9, 10}), "0-1,6-11")
	eq(t, "single", FormatCPUs([]int{3}), "3")
	eq(t, "empty", FormatCPUs(nil), "")
}

func TestPinToCPURefusesANegativeCPU(t *testing.T) {
	// Not locked, nothing pinned: the call must fail before it touches the mask.
	if err := PinToCPU(-1); !errors.Is(err, unix.EINVAL) {
		t.Errorf("PinToCPU(-1) = %v, want EINVAL", err)
	}
}

// The real host, in whatever container the test runs: the plan stays inside
// the thread's allowed set.
func TestPlanWorkerCPUsOnTheRealHost(t *testing.T) {
	allowed, err := schedAllowedCPUs()
	if err != nil {
		t.Fatalf("sched_getaffinity: %v", err)
	}
	p := PlanWorkerCPUs(len(allowed)+3, false)
	if len(p.CPUs) != len(allowed)+3 {
		t.Fatalf("plan has %d entries", len(p.CPUs))
	}
	eq(t, "allowed", p.Allowed, allowed)
	for i, c := range p.CPUs {
		if c < 0 {
			continue
		}
		found := false
		for _, a := range allowed {
			found = found || a == c
		}
		if !found {
			t.Errorf("worker %d planned on CPU %d, outside the allowed set %v", i, c, allowed)
		}
	}
	t.Logf("real host: allowed %s, plan %v", FormatCPUs(allowed), p.CPUs)
}

// oldDistributeWorkers is DistributeWorkers as it was before celeris#909, kept
// here as the oracle for "a homogeneous host that restricts nothing gets
// today's plan".
func oldDistributeWorkers(numWorkers, numCPU int, nodeCPUs [][]int) []int {
	numaNodes := len(nodeCPUs)
	if numCPU <= 0 {
		numCPU = 1
	}
	cpus := make([]int, numWorkers)
	if numaNodes <= 1 || nodeCPUs == nil {
		for i := range numWorkers {
			cpus[i] = i % numCPU
		}
		return cpus
	}
	nodeIdx := make([]int, numaNodes)
	for i := range numWorkers {
		node := i % numaNodes
		list := nodeCPUs[node]
		if len(list) == 0 {
			cpus[i] = i % numCPU
			continue
		}
		cpus[i] = list[nodeIdx[node]%len(list)]
		nodeIdx[node]++
	}
	return cpus
}

// Nodes of equal size. A node list that is short, or empty, got the old plan's
// imbalance (the short node's CPUs reused while the long node's went unused):
// that is a deliberate change, covered by
// TestPlanNUMARestrictedShapesBalanceTheLoops.
func TestPlanUnrestrictedHomogeneousEqualsTheOldPlan(t *testing.T) {
	topologies := map[string][][]int{
		"one node":               nil,
		"two nodes, blocks":      {rng(0, 7), rng(8, 15)},
		"two nodes, interleaved": {{0, 2, 4, 6, 8, 10, 12, 14}, {1, 3, 5, 7, 9, 11, 13, 15}},
		"four nodes":             {rng(0, 3), rng(4, 7), rng(8, 11), rng(12, 15)},
	}
	for name, nodes := range topologies {
		for _, ncpu := range []int{1, 2, 4, 8, 12, 16} {
			for _, workers := range []int{0, 1, 3, 4, 8, 16, 20, 33} {
				h := newFakeHost(t, rng(0, ncpu-1))
				if nodes != nil {
					// The node lists describe the 16-CPU machine; the mask is the
					// first ncpu of it, so only the 16-CPU case is "unrestricted".
					if ncpu != 16 {
						continue
					}
					h.nodes = nodes
				}
				want := oldDistributeWorkers(workers, ncpu, nodes)
				got := planWorkerCPUs(workers, h.src()).CPUs
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s, %d CPUs, %d workers: got %v, old plan %v", name, ncpu, workers, got, want)
				}
			}
		}
	}
}

// A CPU quota without a cpuset (docker --cpus N, a cgroup cpu.max): the mask is
// the whole machine and Go sets GOMAXPROCS from the quota (rounded up, at least
// 2), so the default asks for GOMAXPROCS workers and they take the first CPUs
// of the mask, one each. Measured in docker on 8 CPUs: --cpus 2 and --cpus 1
// both give GOMAXPROCS 2 and 2 loops on epoll, io_uring and adaptive, the same
// on v1.5.11, on main before this plan and here (8 loops with
// GODEBUG=containermaxprocs=0).
func TestPlanCPUQuotaWithTheWholeMask(t *testing.T) {
	h := newFakeHost(t, rng(0, msr1CPUs-1))
	eq(t, "quota of 2 CPUs", planWorkerCPUs(2, h.src()).CPUs, []int{0, 1})
	eq(t, "quota of 6 CPUs", planWorkerCPUs(6, h.src()).CPUs, rng(0, 5))
}

// msr1Caps are msr1's CPU capacities as its kernel exports them: 0-1 1024,
// 10-11 984, 6-7 905, 8-9 866, the little 2-5 279.
func msr1Caps() map[int]int {
	return map[int]int{0: 1024, 1: 1024, 2: 279, 3: 279, 4: 279, 5: 279, 6: 905, 7: 905, 8: 866, 9: 866, 10: 984, 11: 984}
}

// On a host whose CPUs differ in capacity a plan asked to place by capacity is
// fastest first (capacity descending, then the mask order): the default count puts
// a loop on every CPU, a lower count (a Workers set lower, a CPU quota) leaves
// the slowest CPUs without one, and a higher count wraps round-robin in that
// order, the fastest CPUs taking a second loop first. The plan carries the
// capacities.
func TestPlanByCapacityFastestFirst(t *testing.T) {
	h := newFakeHost(t, rng(0, msr1CPUs-1))
	h.caps = msr1Caps()
	order := []int{0, 1, 10, 11, 6, 7, 8, 9, 2, 3, 4, 5}
	p := planWorkerCPUs(12, h.src())
	eq(t, "12 workers", p.CPUs, order)
	if p.Capacity != CapacityDiffer || !reflect.DeepEqual(p.Capacities, msr1Caps()) {
		t.Errorf("capacity state %v, capacities %v: want differ and msr1's", p.Capacity, p.Capacities)
	}
	eq(t, "8 workers: the little CPUs get none", planWorkerCPUs(8, h.src()).CPUs, order[:8])
	eq(t, "a quota of 4 CPUs: the 4 fastest", planWorkerCPUs(4, h.src()).CPUs, []int{0, 1, 10, 11})
	eq(t, "13 workers", planWorkerCPUs(13, h.src()).CPUs, append(slices.Clone(order), 0))
	eq(t, "16 workers", planWorkerCPUs(16, h.src()).CPUs, append(slices.Clone(order), 0, 1, 10, 11))
	eq(t, "24 workers", planWorkerCPUs(24, h.src()).CPUs, append(slices.Clone(order), order...))
}

// The mask still bounds the plan: the capacities order the allowed CPUs only.
func TestPlanByCapacityInsideTheMask(t *testing.T) {
	h := newFakeHost(t, []int{2, 3, 6, 7})
	h.caps = msr1Caps()
	eq(t, "mask 2,3,6,7", planWorkerCPUs(4, h.src()).CPUs, []int{6, 7, 2, 3})
	eq(t, "mask 2,3,6,7, 2 workers", planWorkerCPUs(2, h.src()).CPUs, []int{6, 7})
	h = newFakeHost(t, []int{2, 3, 4, 5})
	h.caps = msr1Caps()
	p := planWorkerCPUs(4, h.src())
	eq(t, "the little CPUs alone", p.CPUs, []int{2, 3, 4, 5})
	if p.Capacity != CapacityAlike || p.Capacities != nil {
		t.Errorf("a mask of alike CPUs: state %v, capacities %v, want alike and nil", p.Capacity, p.Capacities)
	}
}

// Every other host, and a plan not asked, is the ascending order, and the plan
// says why it carries no capacities.
func TestPlanByCapacityOnlyWhereTheyDiffer(t *testing.T) {
	asc := rng(0, msr1CPUs-1)
	cases := []struct {
		name string
		caps map[int]int
		want CapacityState
	}{
		{"not asked", nil, CapacityNotAsked},
		{"alike", map[int]int{0: 1024, 1: 1024, 2: 1024, 3: 1024, 4: 1024, 5: 1024, 6: 1024, 7: 1024, 8: 1024, 9: 1024, 10: 1024, 11: 1024}, CapacityAlike},
		{"absent", map[int]int{}, CapacityAbsent},
		{"partial", map[int]int{0: 1024, 1: 1024, 2: 279}, CapacityPartial},
		{"a value that does not read", func() map[int]int { m := msr1Caps(); m[4] = 0; return m }(), CapacityPartial},
	}
	for _, c := range cases {
		h := newFakeHost(t, asc)
		h.caps = c.caps
		for _, n := range []int{4, 12, 13} {
			p := planWorkerCPUs(n, h.src())
			want := make([]int, n)
			for i := range want {
				want[i] = asc[i%len(asc)]
			}
			eq(t, c.name+": "+strconv.Itoa(n)+" workers", p.CPUs, want)
			if p.Capacity != c.want || p.Capacities != nil {
				t.Errorf("%s: state %v, capacities %v, want %v and nil", c.name, p.Capacity, p.Capacities, c.want)
			}
		}
	}
}

// On a host with several NUMA nodes whose CPUs differ, the capacities order
// first and the nodes in turn within one capacity.
func TestPlanByCapacityWithNUMANodes(t *testing.T) {
	h := newFakeHost(t, rng(0, 7))
	h.nodes = [][]int{rng(0, 3), rng(4, 7)}
	h.caps = map[int]int{0: 279, 1: 279, 2: 1024, 3: 1024, 4: 279, 5: 279, 6: 1024, 7: 1024}
	eq(t, "two nodes", planWorkerCPUs(8, h.src()).CPUs, []int{2, 6, 3, 7, 0, 4, 1, 5})
}
