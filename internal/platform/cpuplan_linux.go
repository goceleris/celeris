//go:build linux

package platform

import (
	"fmt"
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
}

// PlanWorkerCPUs chooses the CPU of each engine loop for a request of
// numWorkers workers. It is one loop per worker asked for, the i-th loop on
// the i-th CPU the process may run on, and it is the same plan on every host:
// a host whose CPUs differ in capacity (arm64 big.LITTLE) gets no different
// treatment from a host whose CPUs are alike, so the default count of loops
// (GOMAXPROCS) puts one pinned loop on every allowed CPU, little ones
// included.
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
func PlanWorkerCPUs(numWorkers int) CPUPlan {
	src := planSource{allowed: schedAllowedCPUs}
	if n := DetectNUMA().NumNodes; n > 1 {
		src.nodeCPUs = readNodeCPUs(n)
	}
	return planWorkerCPUs(numWorkers, src)
}

// planSource is where planWorkerCPUs reads the machine from; the tests point
// it at a fake.
type planSource struct {
	allowed  func() ([]int, error) // the process's allowed CPUs
	nodeCPUs [][]int               // per NUMA node CPU lists; nil for one node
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

	return CPUPlan{
		CPUs:    spread(numWorkers, allowed, src.nodeCPUs),
		Allowed: allowed,
	}
}

// spread picks numWorkers CPUs out of cands, taking the CPUs of the host's
// NUMA nodes in turn (interleaveNodes) and wrapping around the whole order
// only when there are more workers than CPUs, so that no CPU holds a second
// loop while another one holds none. nodes may be nil.
func spread(numWorkers int, cands []int, nodes [][]int) []int {
	cpus := make([]int, numWorkers)
	if len(cands) == 0 {
		for i := range cpus {
			cpus[i] = -1
		}
		return cpus
	}
	order := interleaveNodes(cands, nodes)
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
