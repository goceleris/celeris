//go:build linux

package epoll

// Placement control for celeris#1573 (never merged): main's code with the one runLoop edit that the
// candidate makes (the re-create call goes through recreateListenSocket), plus padding functions that
// nothing runs. The padding exists only so that every function of the request path starts at the same
// address modulo 64 as in the candidate. It changes no behaviour.

import "golang.org/x/sys/unix"

// ctl2Pad is a package variable that is never negative, so the branch in init that reaches the padding
// functions is never taken, and the linker keeps them.
var ctl2Pad struct{ n int }

var ctl2Sink [64]uint64

func init() {
	if ctl2Pad.n < 0 {
		ctl2Pad01(1)
		ctl2Pad02(1)
		ctl2Pad03(1)
		ctl2Pad04(1)
		ctl2Pad05(1)
		// The candidate calls Gettid in its io_uring code, which brings a 48 byte assembly stub of
		// x/sys/unix into the binary and moves everything laid out after it. This reference brings the
		// same stub in here.
		_ = unix.Gettid()
	}
}
