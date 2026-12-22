//go:build linux

package adaptive

// lockPad98 is padding: it does nothing and is never called. The oscillation
// lock change grows (*controller).evaluate, and every function linked after
// package adaptive would then start at another address modulo 64, which is how
// the cost gate compares the request path. With this function the text of the
// package grows by a multiple of 64 bytes on linux/arm64 (functions start 16
// bytes apart) and on linux/amd64 (32 bytes apart): evaluate +64 and this
// function 64 bytes on arm64, evaluate +32 and this function 96 bytes on amd64
// (function sizes padded to the start alignment). The body is six stores, sized
// by measurement; if evaluate or this function changes, measure the symbols
// with `go tool nm -n -size` of a built server and size it again.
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
