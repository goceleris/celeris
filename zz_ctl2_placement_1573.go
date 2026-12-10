package celeris

// Placement control for celeris#1573 (never merged): padding functions that nothing runs, so that the
// functions of the request path start at the same address modulo 64 as in the candidate. It changes
// no behaviour. The sizes are for linux/arm64.

// ctl2Pad is a package variable that is never negative, so the branch in init that reaches the padding
// functions is never taken, and the linker keeps them.
var ctl2Pad struct{ n int }

var ctl2Sink [64]uint64

// ctl2PadFix is padding, see ctl2Pad.
//
//go:noinline
func ctl2PadFix(v uint64) {
}

func init() {
	if ctl2Pad.n < 0 {
		ctl2Pad01(1)
		ctl2Pad02(1)
		ctl2Pad03(1)
		ctl2Pad04(1)
		ctl2PadFix(1)
		_ = ctl2PadTail(1)
	}
}
