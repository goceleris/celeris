package sse

// layoutControlGate is never set, so layoutControlPad never runs. The function
// is still linked, because init refers to it, and it sits ahead of every other
// function of the package in the link. It exists for one purpose: a
// placement-control arm of a benchmark pair, which moves the addresses of the
// package's code without changing a single instruction of it.
var layoutControlGate uint64

//go:noinline
func layoutControlPad(x uint64) uint64 {
	return x*6364136223846793005 + 1442695040888963407
}

func init() {
	if layoutControlGate != 0 {
		layoutControlGate = layoutControlPad(layoutControlGate)
	}
}
