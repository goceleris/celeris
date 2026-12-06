package sse

import "os"

// C2 control arm of the cluster bench pairs (throwaway BASELINE branch, never merged): an unrelated no-op that moves the layout of the package's
// code in the test binary and changes no behaviour and no instruction of any benchmarked path. The file name sorts before broker.go, so its symbols are
// linked first; c2NoopUnused is never called (the guard is never true) but is referenced, so the linker keeps it.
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
