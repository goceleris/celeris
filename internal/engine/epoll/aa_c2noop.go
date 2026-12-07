//go:build linux

package epoll

import "os"

// C2 placement control of the #1578 cost pair (throwaway branch ab/cost-irc2-*, never merged): an unrelated no-op of about the size of #1578's change in the
// server binary (that change shrinks (*Loop).run by 105 bytes). It lives in a new non-test file of this package that sorts before every other file, so every
// function of the package linked after it moves, and it executes nothing: c2NoopUnused is never called (the guard in c2NoopGuard is never true; it is referenced
// from a variable initialiser so the linker keeps it). Production behaviour and every instruction of every other function are unchanged.
var c2NoopPad [64]byte

func c2NoopUnused(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+1)&63])
		s = s*31 + int(c2NoopPad[(i+8)&63])
		s = s*31 + int(c2NoopPad[(i+15)&63])
	}
	return s
}

var c2NoopRun = c2NoopGuard()

func c2NoopGuard() int {
	if len(os.Args) > 1<<30 {
		return c2NoopUnused(len(os.Args))
	}
	return 0
}
