package conn

import (
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// BenchmarkH1StreamDetach1577 is the per-call cost of the H1 response adapter's
// streaming calls over a write hook that appends to a buffer, as the engines'
// hooks do, on the two sides of Detach: "pre" is the adapter as the engine
// builds it (a StreamWriter that has not been detached: the side the stream
// gate counts), "post" the adapter after UpdateWriteFn (what an SSE event on a
// detached connection passes). The buffer is reset every 256 calls, outside the
// arms' difference. It uses names both a tree with the stream gate and one
// without it have, so the same file runs on main and on the branch for the A/B.
func BenchmarkH1StreamDetach1577(b *testing.B) {
	for _, side := range []string{"pre", "post"} {
		for _, arm := range []string{"write64", "write1k", "flush"} {
			b.Run(side+"/"+arm, func(b *testing.B) {
				var buf []byte
				hook := func(p []byte) { buf = append(buf, p...) }
				state := NewH1State()
				state.rw.write = hook
				state.rw.keepAlive = true
				if side == "post" {
					state.UpdateWriteFn(hook) // what OnDetach does
				}
				// The engines' callers reach the adapter through the interface, but
				// here the compiler devirtualizes the call (the value does not
				// escape), and on a tree without the stream gate it also inlines
				// Flush into this loop. So a Flush row against such a tree compares
				// an inlined body with a call, not the gate's cost alone.
				var a stream.Streamer = &state.rw
				var s *stream.Stream
				chunk := make([]byte, 1024)
				if arm == "write64" {
					chunk = chunk[:64]
				}
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					if i&255 == 0 {
						buf = buf[:0]
					}
					i++
					if arm == "flush" {
						_ = a.Flush(s)
					} else {
						_ = a.Write(s, chunk)
					}
				}
			})
		}
	}
}
