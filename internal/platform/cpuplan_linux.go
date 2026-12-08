//go:build linux

package platform

import (
	"cmp"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// CPUPlan is the CPU each engine loop pins its thread to, decided once when
// the engine starts.
type CPUPlan struct {
	// CPUs has one entry per loop the engine starts: the CPU that loop pins
	// itself to. Its length is the number of workers asked for, on every host,
	// whatever the capacity of the CPUs. The planner never leaves an entry at
	// -1 ("run unpinned") unless it has no CPU to draw from; an engine still
	// honours a -1 it is given, and a pin the kernel refuses leaves that one
	// loop unpinned and is logged.
	CPUs []int
	// Allowed is the process's CPU set (sched_getaffinity) the plan was
	// drawn from, ascending.
	Allowed []int
	// Capacity says what the plan learned of the allowed CPUs' capacities
	// (/sys/devices/system/cpu/cpuN/cpu_capacity) when it was asked to place
	// by capacity, and Capacities holds them when they differ: the plan is
	// then fastest first, and the engines weigh new connections by them
	// (internal/capweight). Capacities is nil in every other state.
	Capacity   CapacityState
	Capacities map[int]int
}

// CapacityState is what a plan asked to place by capacity found.
type CapacityState uint8

const (
	// CapacityNotAsked means the plan was not asked (Config.DisableCapacityWeighting,
	// Config.ReusePort, or a planner seam of a test).
	CapacityNotAsked CapacityState = iota
	// CapacityAlike means every allowed CPU has one capacity (or the mask holds
	// one CPU).
	CapacityAlike
	// CapacityAbsent means no allowed CPU exports a capacity (most x86 hosts).
	CapacityAbsent
	// CapacityPartial means some allowed CPUs export one and some do not, or a
	// value does not read as a positive number.
	CapacityPartial
	// CapacityDiffer means every allowed CPU exports one and they are not all
	// equal; Capacities holds them.
	CapacityDiffer
)

// String names the state for the engines' log lines.
func (s CapacityState) String() string {
	switch s {
	case CapacityAlike:
		return "the allowed CPUs have one capacity"
	case CapacityAbsent:
		return "the kernel exports no CPU capacity (cpu_capacity)"
	case CapacityPartial:
		return "some allowed CPUs export no readable cpu_capacity"
	case CapacityDiffer:
		return "the allowed CPUs differ in capacity"
	}
	return "not asked"
}

// PlanWorkerCPUs chooses the CPU of each engine loop for a request of
// numWorkers workers. It is one loop per worker asked for, the i-th loop on
// the i-th CPU of the order below, so the default count of loops (GOMAXPROCS)
// puts one pinned loop on every allowed CPU, little ones included, on every
// host.
//
// The order is the allowed CPUs ascending (the NUMA nodes in turn). With
// byCapacity set, on a host whose allowed CPUs differ in capacity (arm64
// big.LITTLE: every allowed CPU exports /sys/devices/system/cpu/cpuN/cpu_capacity
// and the values are not all equal), it is fastest first instead: capacity
// descending, then that same order. So a count below the allowed CPUs (a
// Workers set lower, or GOMAXPROCS lowered by a CPU quota) leaves the slowest
// CPUs without a loop, and a count above them wraps round-robin in that
// order, the fastest CPUs taking a second loop first. The plan then carries
// the capacities (CPUPlan.Capacities), by which the engines weigh new
// connections. On any other host, and with byCapacity unset, the plan is the
// ascending order and reads nothing more than the mask.
//
// The candidates are the members of the calling thread's allowed CPU set
// (sched_getaffinity(0): the mask of the thread that calls Listen, which is
// the process's mask unless something narrowed that one thread, such as a
// server started from a goroutine locked to a thread the application pinned),
// not the indices 0..NumCPU-1. A process restricted by taskset,
// sched_setaffinity or a cgroup cpuset (a container with a CPU set, a pod with
// the static CPU manager policy) therefore keeps every loop inside the
// restriction: with a mask of 0-5 on a 12-CPU host the plan draws from CPUs
// 0-5 only, and a loop is never pinned to a CPU outside the mask. A request
// for more loops than allowed CPUs fills every allowed CPU once before any
// takes a second loop, then wraps in the same order (a one-CPU mask gets every
// loop on that CPU). On a host with several NUMA nodes the CPUs are taken from
// the nodes the allowed set covers in turn.
//
// If the allowed set cannot be read the plan draws from CPUs 0 to
// runtime.NumCPU()-1.
func PlanWorkerCPUs(numWorkers int, byCapacity bool) CPUPlan {
	src := planSource{allowed: schedAllowedCPUs}
	if n := DetectNUMA().NumNodes; n > 1 {
		src.nodeCPUs = readNodeCPUs(n)
	}
	if byCapacity {
		src.capacity = capacityReader()
	}
	return planWorkerCPUs(numWorkers, src)
}

// planSource is where planWorkerCPUs reads the machine from; the tests point
// it at a fake.
type planSource struct {
	allowed  func() ([]int, error) // the process's allowed CPUs
	nodeCPUs [][]int               // per NUMA node CPU lists; nil for one node
	// capacity reads one CPU's capacity; nil when the plan is not asked to
	// place by capacity.
	capacity func(cpu int) (int, bool)
}

// readCPUCapacity reads /sys/devices/system/cpu/cpuN/cpu_capacity, which
// arm64, arm and riscv kernels export (the scheduler's capacity of the CPU,
// 1024 for the largest). It reports false when the file is absent or does not
// read as a positive number.
func readCPUCapacity(cpu int) (int, bool) {
	b, err := os.ReadFile("/sys/devices/system/cpu/cpu" + strconv.Itoa(cpu) + "/cpu_capacity")
	if err != nil {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return v, err == nil && v > 0
}

// capacitiesOf reads the capacity of every CPU of allowed and says what it
// found; the map is returned only when they differ.
func capacitiesOf(allowed []int, read func(int) (int, bool)) (CapacityState, map[int]int) {
	caps := make(map[int]int, len(allowed))
	for _, c := range allowed {
		if v, ok := read(c); ok {
			caps[c] = v
		}
	}
	switch {
	case len(caps) == 0:
		return CapacityAbsent, nil
	case len(caps) < len(allowed):
		return CapacityPartial, nil
	}
	for _, v := range caps {
		if v != caps[allowed[0]] {
			return CapacityDiffer, caps
		}
	}
	return CapacityAlike, nil
}

// schedAllowedCPUs returns the members of the calling thread's CPU mask, read
// into a buffer as long as the kernel's (getAffinity), so a host with more than
// 1024 possible CPUs is read whole.
func schedAllowedCPUs() ([]int, error) {
	set, err := getAffinity()
	if err != nil {
		return nil, err
	}
	var out []int
	for c := range setBits(set) {
		if set.IsSet(c) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("sched_getaffinity returned an empty set")
	}
	return out, nil
}

func planWorkerCPUs(numWorkers int, src planSource) CPUPlan {
	if numWorkers < 0 {
		numWorkers = 0
	}
	allowed, err := src.allowed()
	if err != nil || len(allowed) == 0 {
		// No mask to draw from: the count Go saw at start.
		n := max(runtime.NumCPU(), 1)
		allowed = make([]int, n)
		for i := range allowed {
			allowed[i] = i
		}
	}
	allowed = slices.Clone(allowed)
	slices.Sort(allowed)
	allowed = slices.Compact(allowed)

	plan := CPUPlan{Allowed: allowed}
	order := interleaveNodes(allowed, src.nodeCPUs)
	if src.capacity != nil {
		plan.Capacity, plan.Capacities = capacitiesOf(allowed, src.capacity)
		if plan.Capacity == CapacityDiffer {
			// Fastest first; a stable sort keeps the order above among the
			// CPUs of one capacity.
			order = slices.Clone(order)
			slices.SortStableFunc(order, func(a, b int) int {
				return cmp.Compare(plan.Capacities[b], plan.Capacities[a])
			})
		}
	}
	plan.CPUs = spread(numWorkers, order)
	return plan
}

// spread picks numWorkers CPUs out of order, wrapping around it only when
// there are more workers than CPUs, so that no CPU holds a second loop while
// another one holds none.
func spread(numWorkers int, order []int) []int {
	cpus := make([]int, numWorkers)
	if len(order) == 0 {
		for i := range cpus {
			cpus[i] = -1
		}
		return cpus
	}
	for i := range cpus {
		cpus[i] = order[i%len(order)]
	}
	return cpus
}

// interleaveNodes returns every member of cands once, ordered round-robin
// across the NUMA nodes the set covers: the first CPU of each node, then the
// second of each, skipping a node that has no CPU left. Only the nodes whose
// CPU list meets cands take part (a cpuset or taskset that covers one node, or
// covers them unevenly, leaves the others out rather than handing their turns
// to CPUs another node already used; celeris#909). Members of cands that no
// node lists come last. With fewer than two nodes in play the order is cands.
func interleaveNodes(cands []int, nodes [][]int) []int {
	if len(nodes) < 2 {
		return cands
	}
	inSet := make(map[int]bool, len(cands))
	for _, c := range cands {
		inSet[c] = true
	}
	var lists [][]int
	seen := make(map[int]bool, len(cands))
	for _, list := range nodes {
		var l []int
		for _, c := range list {
			if inSet[c] && !seen[c] {
				seen[c] = true
				l = append(l, c)
			}
		}
		if len(l) > 0 {
			lists = append(lists, l)
		}
	}
	if len(lists) < 2 {
		return cands
	}
	order := make([]int, 0, len(cands))
	for round := 0; len(order) < len(seen); round++ {
		for _, l := range lists {
			if round < len(l) {
				order = append(order, l[round])
			}
		}
	}
	for _, c := range cands {
		if !seen[c] {
			order = append(order, c)
		}
	}
	return order
}

// FormatCPUs renders a CPU list the way the kernel does ("0-1,6-11").
func FormatCPUs(cpus []int) string {
	s := slices.Clone(cpus)
	slices.Sort(s)
	var b strings.Builder
	for i := 0; i < len(s); {
		j := i
		for j+1 < len(s) && s[j+1] == s[j]+1 {
			j++
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		if j == i {
			b.WriteString(strconv.Itoa(s[i]))
		} else {
			b.WriteString(strconv.Itoa(s[i]) + "-" + strconv.Itoa(s[j]))
		}
		i = j + 1
	}
	return b.String()
}
