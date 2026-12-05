package celeris

import "os"

// C2 control arm of the cost lane (throwaway branch ab/cost-c2-*, never merged): an unrelated no-op of about the size of the router PRs' growth in the server binary.
// It lives in a new non-test file of the root package that sorts before router.go, so every function linked after it moves, and executes nothing: c2NoopUnused is never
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
		s = s*31 + int(c2NoopPad[(i+141)&255])
		s = s*31 + int(c2NoopPad[(i+148)&255])
		s = s*31 + int(c2NoopPad[(i+155)&255])
		s = s*31 + int(c2NoopPad[(i+162)&255])
		s = s*31 + int(c2NoopPad[(i+169)&255])
		s = s*31 + int(c2NoopPad[(i+176)&255])
		s = s*31 + int(c2NoopPad[(i+183)&255])
		s = s*31 + int(c2NoopPad[(i+190)&255])
		s = s*31 + int(c2NoopPad[(i+197)&255])
		s = s*31 + int(c2NoopPad[(i+204)&255])
		s = s*31 + int(c2NoopPad[(i+211)&255])
		s = s*31 + int(c2NoopPad[(i+218)&255])
		s = s*31 + int(c2NoopPad[(i+225)&255])
		s = s*31 + int(c2NoopPad[(i+232)&255])
		s = s*31 + int(c2NoopPad[(i+239)&255])
		s = s*31 + int(c2NoopPad[(i+246)&255])
		s = s*31 + int(c2NoopPad[(i+253)&255])
		s = s*31 + int(c2NoopPad[(i+260)&255])
		s = s*31 + int(c2NoopPad[(i+267)&255])
		s = s*31 + int(c2NoopPad[(i+274)&255])
		s = s*31 + int(c2NoopPad[(i+281)&255])
		s = s*31 + int(c2NoopPad[(i+288)&255])
		s = s*31 + int(c2NoopPad[(i+295)&255])
		s = s*31 + int(c2NoopPad[(i+302)&255])
		s = s*31 + int(c2NoopPad[(i+309)&255])
		s = s*31 + int(c2NoopPad[(i+316)&255])
		s = s*31 + int(c2NoopPad[(i+323)&255])
		s = s*31 + int(c2NoopPad[(i+330)&255])
		s = s*31 + int(c2NoopPad[(i+337)&255])
		s = s*31 + int(c2NoopPad[(i+344)&255])
		s = s*31 + int(c2NoopPad[(i+351)&255])
		s = s*31 + int(c2NoopPad[(i+358)&255])
		s = s*31 + int(c2NoopPad[(i+365)&255])
		s = s*31 + int(c2NoopPad[(i+372)&255])
		s = s*31 + int(c2NoopPad[(i+379)&255])
		s = s*31 + int(c2NoopPad[(i+386)&255])
		s = s*31 + int(c2NoopPad[(i+393)&255])
		s = s*31 + int(c2NoopPad[(i+400)&255])
		s = s*31 + int(c2NoopPad[(i+407)&255])
	}
	return s
}

// c2NoopRun is a package-level variable initialiser, not an init function: the package's init.N functions keep their names (and their numbers) in the binary.
var c2NoopRun = c2NoopGuard()

func c2NoopGuard() int {
	if len(os.Args) > 1<<30 {
		return c2NoopUnused(len(os.Args))
	}
	return 0
}
