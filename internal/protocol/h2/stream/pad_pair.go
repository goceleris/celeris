package stream

// padPair is a placement control for a benchmark pair (never for merge): a dead
// function that moves every symbol linked after it, so that a difference that
// comes from code placement alone shows without any change of behaviour.
var padPairGuard int

//go:noinline
func padPair(a, b int) int {
	for i := 0; i < 3; i++ {
		a += b*i ^ a>>1
		b = a<<2 + b - i
		a ^= b >> 3
		b += a * 7
		a -= b & 0xff
	}
	return a ^ b
}

func init() {
	if padPairGuard == 1 {
		_ = padPair(1, 2)
	}
}
