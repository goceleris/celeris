package celeristest_test

import (
	"slices"
	"testing"

	"github.com/goceleris/celeris/celeristest"
)

// The recorder snapshots the headers as the response writer received them, so
// a test sees what a client would: SetHeader and SetHeaderTrust after two
// AddHeader calls of the same key leave one value, not the new one and the old
// second one.
func TestRecorderSetHeaderLeavesOneValue(t *testing.T) {
	for _, name := range []string{"SetHeader", "SetHeaderTrust"} {
		t.Run(name, func(t *testing.T) {
			ctx, rec := celeristest.NewContextT(t, "GET", "/")
			ctx.AddHeader("x-a", "1")
			ctx.AddHeader("x-b", "b")
			ctx.AddHeader("x-a", "2")
			if name == "SetHeader" {
				ctx.SetHeader("x-a", "3")
			} else {
				ctx.SetHeaderTrust("x-a", "3")
			}
			if err := ctx.NoContent(204); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, h := range rec.Headers {
				if h[0] == "x-a" {
					got = append(got, h[1])
				}
			}
			if !slices.Equal(got, []string{"3"}) {
				t.Fatalf("x-a values = %q, want [3]; headers %v", got, rec.Headers)
			}
			if rec.Header("x-b") != "b" {
				t.Fatalf("x-b = %q, want b", rec.Header("x-b"))
			}
		})
	}
}
