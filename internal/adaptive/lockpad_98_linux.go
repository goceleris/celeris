//go:build linux

package adaptive

// lockPad98 is never called. It keeps the code after it at the addresses the
// v1.6.0 cost runs measured.
//
// Its body is six stores, sized by measurement: when (*controller).evaluate or
// this function changes, measure the symbols with `go tool nm -n -size` of a
// built server and size it again.
//
//go:noinline
func lockPad98() {
	lockPad98Sink[0] = 2
	lockPad98Sink[1] = 3
	lockPad98Sink[2] = 4
	lockPad98Sink[3] = 5
	lockPad98Sink[4] = 6
	lockPad98Sink[5] = 7
}

var lockPad98Sink [6]uint64

// lockPad98Keep is read by evaluate's lock-expiry branch, which never takes the
// call: it only makes lockPad98 reachable, so that the linker keeps it.
var lockPad98Keep = lockPad98
