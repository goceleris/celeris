//go:build linux

package platform

import (
	"fmt"
	"runtime"
	"slices"
)

// goldenMainPlanWorkerCPUs is the planner of origin/main fa84ca09
// (internal/platform/cpuplan_linux.go, planWorkerCPUs, lines 211-298), copied
// byte for byte except for its name and this comment. It is the reference the
// plan-equality tests compare the planner with: the plan of a host whose CPUs
// are alike, and the CPUs of every plan, must be what main makes (this change
// only adds the Capacity and Capacities fields, which the golden leaves
// zero).
//
// It calls the in-tree spread, littleCPUs and rxFreeFor, which this change
// does not touch (git diff origin/main -- internal/platform/cpuplan_linux.go
// adds Capacity, Capacities, subMap and the capacity read at the end of the
// heterogeneous branch; nothing else).
func goldenMainPlanWorkerCPUs(numWorkers int, explicit bool, src planSource) CPUPlan {
	if numWorkers < 0 {
		numWorkers = 0
	}
	allowed, err := src.allowed()
	if err != nil || len(allowed) == 0 {
		// No mask to draw from: the count Go saw at start, as before.
		n := max(runtime.NumCPU(), 1)
		allowed = make([]int, n)
		for i := range allowed {
			allowed[i] = i
		}
	}
	allowed = slices.Clone(allowed)
	slices.Sort(allowed)
	allowed = slices.Compact(allowed)

	plan := CPUPlan{Allowed: allowed, Requested: numWorkers}
	little, capNote := littleCPUs(allowed, src)
	if len(little) == 0 {
		// Alike CPUs: one loop per requested worker, whether the count is the
		// default or set by the user. Only the big.LITTLE branch below reads
		// explicit.
		plan.CPUs = spread(numWorkers, allowed, src.nodeCPUs)
		return plan
	}

	big := make([]int, 0, len(allowed)-len(little))
	for _, c := range allowed {
		if !slices.Contains(little, c) {
			big = append(big, c)
		}
	}
	plan.Heterogeneous = true
	plan.Little = little
	// One loop per non-little CPU and no more, unless the user asked for
	// more. A single non-little CPU therefore gives ONE loop by default,
	// below resource.MinWorkers (2, which Validate enforces on a user-set
	// count): deliberate, since a second loop could only share that CPU or run
	// on a little one (celeris#1036). Do not raise it to MinWorkers here.
	//
	// A user-set count above the non-little CPUs is honoured: the extra loops
	// wrap over the same CPUs, still pinned (two loops share a CPU, and a CPU
	// with two loops takes twice the connections of one with one). The big CPUs
	// are spread like any allowed set (NUMA nodes in turn, wrapping only after
	// every CPU holds a loop).
	//
	// The rx-port rule (celeris#1036 item 1) may take CPUs out of the set the
	// loops are drawn from, for the default count only: an explicit
	// Config.Workers is planned as #1049 plans it, and the count is never
	// raised.
	cands := big
	if !explicit && numWorkers > 0 && src.nic != nil && src.addr != "" {
		plan.RxFree = rxFreeFor(numWorkers, src.addr, big, *src.nic)
		if len(plan.RxFree.Freed) > 0 {
			cands = slices.DeleteFunc(slices.Clone(big), func(c int) bool {
				return slices.Contains(plan.RxFree.Freed, c)
			})
		}
	}
	loops := min(numWorkers, len(cands))
	if explicit {
		loops = numWorkers
	}
	plan.CPUs = spread(loops, cands, src.nodeCPUs)
	switch {
	case loops > len(cands):
		plan.Note = fmt.Sprintf("heterogeneous CPU capacities (%s): the little CPUs %s are avoided; "+
			"%d loops (Config.Workers) pinned round-robin over the %d other allowed CPUs %s, "+
			"so some CPUs hold more than one loop, none unpinned",
			capNote, FormatCPUs(little), loops, len(cands), FormatCPUs(cands))
	case loops < numWorkers:
		plan.Note = fmt.Sprintf("heterogeneous CPU capacities (%s): the little CPUs %s are avoided; "+
			"%d loops, one per other allowed CPU %s, none unpinned (not the %d a host of alike CPUs "+
			"would start: the rest would have to run on the little CPUs or float onto them)",
			capNote, FormatCPUs(little), loops, FormatCPUs(cands), numWorkers)
	default:
		// The CPUs the loops use, not the whole set they were drawn from:
		// 5 loops use 5 of 8 non-little CPUs.
		plan.Note = fmt.Sprintf("heterogeneous CPU capacities (%s): the little CPUs %s are avoided; "+
			"%d loops pinned to the CPUs %s of the other allowed CPUs %s, none unpinned",
			capNote, FormatCPUs(little), loops, FormatCPUs(plan.CPUs), FormatCPUs(cands))
	}
	if f := plan.RxFree; len(f.Freed) > 0 {
		plan.Note += "; " + f.Sentence()
	}
	return plan
}
