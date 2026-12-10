package celeris

// ctl2PadTail returns a padding closure for the placement control of celeris#1573 (never merged). It is
// never called; init (zz_ctl2_placement_1573.go) keeps it in the binary behind a branch that is never
// taken. The closure lands among the closures of the package files, and this file sorts between
// router_tree.go and server.go, so that it moves the closures of server.go. It changes no behaviour.
//
//go:noinline
func ctl2PadTail(a uint64) func(uint64) {
	return func(v uint64) {
		ctl2Sink[0] += v ^ a ^ 1
		ctl2Sink[1] += v ^ a ^ 38
		ctl2Sink[2] += v ^ a ^ 75
		ctl2Sink[3] += v ^ a ^ 112
		ctl2Sink[9] += a
	}
}
