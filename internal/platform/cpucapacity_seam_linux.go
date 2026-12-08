//go:build linux

package platform

import "sync/atomic"

// capacityOverride is a test's stand-in for readCPUCapacity
// (SetCPUCapacityForTest); nil outside the tests.
var capacityOverride atomic.Pointer[func(cpu int) (int, bool)]

// capacityReader is how PlanWorkerCPUs reads a CPU's capacity.
func capacityReader() func(cpu int) (int, bool) {
	if p := capacityOverride.Load(); p != nil {
		return *p
	}
	return readCPUCapacity
}

// SetCPUCapacityForTest makes PlanWorkerCPUs read each CPU's capacity from f
// until the returned restore runs. For the engines' tests of the capacity
// weighting: the hosts they run on have CPUs alike, or export no capacity.
func SetCPUCapacityForTest(f func(cpu int) (int, bool)) (restore func()) {
	old := capacityOverride.Swap(&f)
	return func() { capacityOverride.Store(old) }
}
