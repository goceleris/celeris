package sse

import "os"

// C2 control arm of the SSEPACE pair (throwaway branch ab/ssepace-c2-*, never merged; SSEPACE re-pin 8 Dec on main 0f0f4ce6): an unrelated no-op of about the size of #1567's growth of this package's text.
// It lives in a new non-test file that sorts before broker.go, so every function linked after it in this package moves, and executes nothing: c2NoopUnused is never
// called (the guard in c2NoopGuard is never true; it is referenced from a variable initialiser so the linker keeps it). Production behaviour and every instruction of every other function are unchanged.
var c2NoopPad [256]byte

func c2NoopUnused(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s = s*31 + int(c2NoopPad[(i+1)&255])
		s = s*31 + int(c2NoopPad[(i+8)&255])
		s = s*31 + int(c2NoopPad[(i+15)&255])
		s = s*31 + int(c2NoopPad[(i+22)&255])
		s = s*31 + int(c2NoopPad[(i+29)&255])
		s = s*31 + int(c2NoopPad[(i+36)&255])
		s = s*31 + int(c2NoopPad[(i+43)&255])
		s = s*31 + int(c2NoopPad[(i+50)&255])
		s = s*31 + int(c2NoopPad[(i+57)&255])
		s = s*31 + int(c2NoopPad[(i+64)&255])
		s = s*31 + int(c2NoopPad[(i+71)&255])
		s = s*31 + int(c2NoopPad[(i+78)&255])
		s = s*31 + int(c2NoopPad[(i+85)&255])
		s = s*31 + int(c2NoopPad[(i+92)&255])
		s = s*31 + int(c2NoopPad[(i+99)&255])
		s = s*31 + int(c2NoopPad[(i+106)&255])
		s = s*31 + int(c2NoopPad[(i+113)&255])
		s = s*31 + int(c2NoopPad[(i+120)&255])
		s = s*31 + int(c2NoopPad[(i+127)&255])
		s = s*31 + int(c2NoopPad[(i+134)&255])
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
