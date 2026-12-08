package engine

import "os"

// C2 control arm of Job 1's gate (#1581 against its merge base; throwaway branch ab/j1gate-c2-*, never merged): an unrelated no-op in a new
// non-test file that sorts first in this package, so every function linked after it moves, and that executes nothing: j1c2NoopUnused is never
// called (the guard in j1c2NoopGuard is never true; it is referenced from a variable initialiser so the linker keeps it). Production behaviour
// and every instruction of every other function are unchanged. Same shape as the P1617 pair's C2 (internal/engine/iouring/aa_noop.go there).
var j1c2NoopPad [256]byte

//go:noinline
func j1c2NoopUnused(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s = s*31 + int(j1c2NoopPad[(i+1)&255])
		s = s*31 + int(j1c2NoopPad[(i+8)&255])
	}
	return s
}

// j1c2NoopRun is a package-level variable initialiser, not an init function: the package's init functions keep their names in the binary.
var j1c2NoopRun = j1c2NoopGuard()

func j1c2NoopGuard() int {
	if len(os.Args) > 1<<30 {
		return j1c2NoopUnused(len(os.Args))
	}
	return 0
}
