package celeristest_test

import (
	"slices"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// celeris#1811: the recorder shows what a server sends: one Content-Type, the
// one set with SetHeader, and one Content-Length, that of the body.
func TestRecorderOneContentTypeAndLength1811(t *testing.T) {
	const declared = "application/problem+json"
	declare := func(c *celeris.Context) {
		c.SetHeader("Content-Type", declared)
		c.SetHeader("Content-Length", "100000")
		c.AddHeader("set-cookie", "a=1")
		c.AddHeader("set-cookie", "b=2")
	}
	values := func(rec *celeristest.ResponseRecorder, name string) []string {
		var out []string
		for _, h := range rec.Headers {
			if h[0] == name {
				out = append(out, h[1])
			}
		}
		return out
	}
	for _, tc := range []struct {
		name, method string
		write        func(c *celeris.Context) error
		length       string
	}{
		{"String", "GET", func(c *celeris.Context) error { return c.String(200, "ok") }, "2"},
		{"JSON", "GET", func(c *celeris.Context) error { return c.JSON(200, map[string]string{"a": "b"}) }, "9"},
		{"Blob", "GET", func(c *celeris.Context) error { return c.Blob(200, "text/plain", []byte("ok")) }, "2"},
		{"HEAD with a body", "HEAD", func(c *celeris.Context) error { return c.String(200, "ok") }, "2"},
		{"HEAD with no body", "HEAD", func(c *celeris.Context) error { return c.Blob(200, "text/plain", nil) }, "100000"},
		{"GET with no body", "GET", func(c *celeris.Context) error { return c.Blob(200, "text/plain", nil) }, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := celeristest.NewContext(tc.method, "/x")
			defer celeristest.ReleaseContext(c)
			declare(c)
			if err := tc.write(c); err != nil {
				t.Fatal(err)
			}
			if got := values(rec, "content-type"); !slices.Equal(got, []string{declared}) {
				t.Errorf("content-type %q, want one, %s", got, declared)
			}
			if got := values(rec, "content-length"); !slices.Equal(got, []string{tc.length}) {
				t.Errorf("content-length %q, want one, %s", got, tc.length)
			}
			if got := values(rec, "set-cookie"); !slices.Equal(got, []string{"a=1", "b=2"}) {
				t.Errorf("set-cookie %q, want both", got)
			}
			if got := rec.Header("content-type"); got != declared {
				t.Errorf("Header(content-type) = %q", got)
			}
		})
	}
}
