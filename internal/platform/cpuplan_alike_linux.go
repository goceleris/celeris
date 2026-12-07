//go:build linux

package platform

// PlanWorkerCPUsAllAllowed is the loop plan of a host of alike CPUs, whatever the host is: numWorkers loops, the i-th on the i-th allowed CPU (the NUMA nodes in turn), no CPU left out for being a
// little one and no rx-port rule. It is what v1.5.11 did (one epoll loop per CPU, 12 on 0-11 on msr1) before #1036 and #1049 kept the loops off the little CPUs. ZLOOP12 of the sse-fanout pair
// (a throwaway cost-lane variant, never merged) points the io_uring engine at it (ZLOOP12IO of the io_uring 512-connection stall run); epoll and the adaptive engine keep [PlanWorkerCPUsFor].
func PlanWorkerCPUsAllAllowed(numWorkers int, explicit bool, addr string) CPUPlan {
	src := planSource{
		allowed:  schedAllowedCPUs,
		cpuDir:   "/nonexistent/zloop12", // no capacity files: every read error means "homogeneous"
		cpuinfo:  "/nonexistent/zloop12",
		nodeCPUs: nil,
	}
	if n := DetectNUMA().NumNodes; n > 1 {
		src.nodeCPUs = readNodeCPUs(n)
	}
	return planWorkerCPUs(numWorkers, explicit, src)
}
