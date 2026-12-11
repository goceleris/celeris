//go:build linux

package platform

import "sync/atomic"

// CapacityState is what the plan found out about the capacities of the CPUs
// its loops are pinned to, for the engines' weighting of new connections
// (internal/capweight). The zero value is the state of every plan that does
// not weigh: a host whose CPUs are alike (no CPU under half of the largest
// one's capacity, see littleCapacityPercent), a Config.Workers set by the
// user, and a plan made by a caller that does not read it.
type CapacityState uint8

const (
	// CapacityNotAsked means the plan does not weigh: see [CapacityState].
	CapacityNotAsked CapacityState = iota
	// CapacityAlike means the host has little CPUs, the default loop count
	// was planned, and every loop sits on a CPU of one capacity (a quota of 2
	// loops on two CPUs of capacity 1024): there is nothing to weigh.
	CapacityAlike
	// CapacityAbsent means the host has little CPUs that were told by the CPU
	// part in /proc/cpuinfo, not by a capacity: the kernel exports no
	// cpu_capacity, so no weight is known.
	CapacityAbsent
	// CapacityPartial is part of the state set the weighting reads; this
	// planner never produces it (the little CPUs are known only from a
	// capacity of every allowed CPU or from none).
	CapacityPartial
	// CapacityDiffer means the host has little CPUs, the default loop count
	// was planned, every allowed CPU exports a capacity, and the loops sit on
	// CPUs of different capacities; Capacities holds the capacity of each CPU a
	// loop is pinned to.
	CapacityDiffer
)

// String names the state for the engines' log lines.
func (s CapacityState) String() string {
	switch s {
	case CapacityAlike:
		return "the loops' CPUs have one capacity"
	case CapacityAbsent:
		return "the kernel exports no CPU capacity (cpu_capacity)"
	case CapacityPartial:
		return "some allowed CPUs export no readable cpu_capacity"
	case CapacityDiffer:
		return "the loops' CPUs differ in capacity"
	}
	return "not asked"
}

// loopCapacities says what the capacities of the CPUs that hold the loops of
// a plan are: the state, and the capacity of each such CPU when they differ.
// allowed is the allowed set the little CPUs were taken from; ok false means
// the kernel exports no capacity for it (the plan was classified by the CPU
// parts of /proc/cpuinfo).
func loopCapacities(caps map[int]int, ok bool, loops []int) (CapacityState, map[int]int) {
	if !ok {
		return CapacityAbsent, nil
	}
	used := make(map[int]int, len(loops))
	for _, c := range loops {
		if v, found := caps[c]; found {
			used[c] = v
		}
	}
	return capacityStateOf(used)
}

// capacityStateOf is CapacityDiffer, with the map, when the capacities in used
// are not all equal, and CapacityAlike when they are (or there are none).
func capacityStateOf(used map[int]int) (CapacityState, map[int]int) {
	first, set := 0, false
	for _, v := range used {
		if !set {
			first, set = v, true
			continue
		}
		if v != first {
			return CapacityDiffer, used
		}
	}
	return CapacityAlike, nil
}

// cpuDirOverride is a test's stand-in for /sys/devices/system/cpu
// (SetCPUDirForTest); nil outside the tests.
var cpuDirOverride atomic.Pointer[string]

// cpuSysDir is where PlanWorkerCPUsFor reads cpuN/cpu_capacity from.
func cpuSysDir() string {
	if p := cpuDirOverride.Load(); p != nil {
		return *p
	}
	return "/sys/devices/system/cpu"
}

// SetCPUDirForTest makes PlanWorkerCPUsFor read the CPUs' files from dir (a
// tree of cpuN/cpu_capacity files) instead of /sys/devices/system/cpu, until
// the returned restore runs. For the engines' tests of the capacity weighting:
// the hosts they run on have CPUs alike, or export no capacity.
func SetCPUDirForTest(dir string) (restore func()) {
	old := cpuDirOverride.Swap(&dir)
	return func() { cpuDirOverride.Store(old) }
}
