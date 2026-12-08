//go:build linux

package iouring

import "os"

// C2 control arm of the P1617 pair (throwaway branch ab/p1617-c2-*, never merged): an unrelated no-op of about the size of #1617's growth of this package's text.
// It lives in a new non-test file that sorts before worker.go, so every function linked after it in this package moves, and executes nothing: c2NoopUnused is never
// called (the guard in c2NoopGuard is never true; it is referenced from a variable initialiser so the linker keeps it). Production behaviour and every instruction of every other function are unchanged.
var c2NoopPad [256]byte

//go:noinline
func c2NoopUnused(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+1)&255])
		s = s*31 + int(c2NoopPad[(i+8)&255])
	}
	return s
}

// c2NoopRun is a package-level variable initialiser, not an init function: the package's init functions keep their names in the binary.
var c2NoopRun = c2NoopGuard()

func c2NoopGuard() int {
	if len(os.Args) > 1<<30 {
		return c2NoopUnused(len(os.Args))
	}
	return 0
}
