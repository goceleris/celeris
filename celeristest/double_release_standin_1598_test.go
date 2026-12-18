package celeristest

import (
	"fmt"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#1598: a released Context points at the shared read-only stand-in
// stream. A second ReleaseContext of one test Context (NewContextT's cleanup
// plus an explicit release, the celeris#512 shape) must neither reset the
// stand-in nor put it into the stream pool, where NewStream would hand it out
// as a live stream: a live request on it would read as released, and every
// released Context would read that request's headers and body.
func TestDoubleReleaseLeavesTheStandInAlone1598(t *testing.T) {
	before := fmt.Sprintf("%+v", stream.Released())
	ctx, _ := NewContext("GET", "/x")
	if err := ctx.String(200, "ok"); err != nil {
		t.Fatal(err)
	}
	ReleaseContext(ctx)
	ReleaseContext(ctx) // the second release
	if after := fmt.Sprintf("%+v", stream.Released()); after != before {
		t.Fatalf("the second ReleaseContext changed the stand-in stream:\nbefore %s\nafter  %s", before, after)
	}
	for i := range 64 {
		if s := stream.NewStream(uint32(i + 1)); s == stream.Released() {
			t.Fatalf("stream.NewStream handed out the stand-in on draw %d", i)
		}
	}
	// The same through NewContextT: its cleanup is the second release.
	t.Run("NewContextT", func(t *testing.T) {
		ctx, _ := NewContextT(t, "GET", "/y")
		_ = ctx.String(200, "ok")
		ReleaseContext(ctx)
	})
	if after := fmt.Sprintf("%+v", stream.Released()); after != before {
		t.Fatalf("NewContextT's cleanup release changed the stand-in stream:\nbefore %s\nafter  %s", before, after)
	}
}
