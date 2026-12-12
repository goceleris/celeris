package static

import (
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// row1BenchPath is a copy of benchPath888 (middleware/static/bench_888_test.go
// at main 948c64d9), under another name so that it compiles next to the
// original where that file exists and where it does not (the v1.5.11 tag).
// The function text is the original's.
func row1BenchPath(b *testing.B, mw celeris.HandlerFunc, path string, hdr ...string) {
	b.Helper()
	noop := func(_ *celeris.Context) error { return nil }
	opts := []celeristest.Option{celeristest.WithHandlers(mw, noop)}
	for i := 0; i+1 < len(hdr); i += 2 {
		opts = append(opts, celeristest.WithHeader(hdr[i], hdr[i+1]))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx, _ := celeristest.NewContext("GET", path, opts...)
		_ = ctx.Next()
		celeristest.ReleaseContext(ctx)
	}
}
