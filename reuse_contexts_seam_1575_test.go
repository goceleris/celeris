package celeris

import (
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/testhooks"
)

// celeris#1575: in a race or validation build a Context is never reused
// (retireContext). This package's tests run under -race in CI, and many of
// them test the pooled path itself (a Context cached on the connection and
// handed to its next request, the release and the next acquire, the gap after
// the release), so they keep it through the test-only seam. A program outside
// the module cannot reach the seam; celeristest's tests run without it and
// prove the default (kept_context_race_1575_test.go there).
func init() { testhooks.ReuseContexts.Store(true) }

// The seam keeps the production path in every build of this package: two
// requests on one HTTP/1 stream get the same Context, released between them.
func TestTheSuiteKeepsThePooledPath1575(t *testing.T) {
	if !testhooks.ReuseContexts.Load() {
		t.Fatal("the seam is not set in the root package's tests")
	}
	s := stream.NewH1Stream(1)
	s.Method, s.Path = "GET", "/a"
	s.ResponseWriter = &mockResponseWriter{}
	defer s.Release()
	c1 := acquireContext(s)
	releaseContext(c1)
	s.Method, s.Path = "GET", "/b"
	c2 := acquireContext(s)
	defer releaseContext(c2)
	if c1 != c2 {
		t.Fatalf("the second request on the stream got a new Context (keptContextCheck=%v): the seam did not keep the pooled path", keptContextCheck)
	}
	if c2.Path() != "/b" {
		t.Fatalf("Path = %q, want /b", c2.Path())
	}
}
