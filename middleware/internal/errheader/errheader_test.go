package errheader_test

import (
	"slices"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/middleware/internal/errheader"
)

// celeris#1811: Drop removes the two fields where an answer can follow, and
// touches nothing where none can: a detached Context's headers belong to its
// goroutine.
func TestDrop(t *testing.T) {
	set := [][2]string{{"content-type", "text/csv"}, {"x-keep", "1"}, {"content-length", "9"}}
	for _, tc := range []struct {
		name string
		then func(c *celeris.Context)
		want [][2]string
	}{
		{"unanswered", func(*celeris.Context) {}, [][2]string{{"x-keep", "1"}}},
		{"buffered", func(c *celeris.Context) { c.BufferResponse() }, [][2]string{{"x-keep", "1"}}},
		{"detached", func(c *celeris.Context) { c.Detach()() }, set},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := celeristest.NewContext("GET", "/")
			defer celeristest.ReleaseContext(c)
			for _, h := range set {
				c.SetHeader(h[0], h[1])
			}
			tc.then(c)
			errheader.Drop(c)
			if got := c.ResponseHeaders(); !slices.Equal(got, tc.want) {
				t.Errorf("headers %q, want %q", got, tc.want)
			}
		})
	}
}
