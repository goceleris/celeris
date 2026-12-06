package sse

import "os"

// C2 control arm of the cluster bench pairs (throwaway branch, never merged): an unrelated no-op change that
// moves the layout of the package's test binary (text and bss placement) but changes no behaviour and no
// instruction of any benchmarked path. It is a _test.go file, so it is not in the non-test build, and it sorts
// first among the package's files. c2NoopUnused is never called (the guard in init is never true; the linker
// drops an unreferenced function, so the guard keeps it in the binary); c2NoopPad is written once at init and
// read by nothing else.
var c2NoopPad [4096]byte

func c2NoopUnused(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i * 7
		c2NoopPad[i&4095] += byte(s)
	}
	return s
}

func init() {
	c2NoopPad[0] = 1
	if len(os.Args) > 1<<30 {
		_ = c2NoopUnused(len(os.Args))
	}
}
