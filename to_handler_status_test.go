package celeris_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goceleris/celeris"
)

// TestToHandlerStatusOutsideThreeDigits pins that ToHandler never hands
// net/http a status outside 100 to 999, which it panics on: the client gets a
// 500 with the handler's body, as from the engines.
func TestToHandlerStatusOutsideThreeDigits(t *testing.T) {
	cases := []struct {
		name string
		h    celeris.HandlerFunc
		body string
	}{
		{"string-0", func(c *celeris.Context) error { return c.String(0, "x") }, "x"},
		{"nocontent-0", func(c *celeris.Context) error { return c.NoContent(0) }, ""},
		{"string-1000", func(c *celeris.Context) error { return c.String(1000, "y") }, "y"},
		{"stream-0", func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if sw == nil {
				return c.String(200, "no stream writer")
			}
			if err := sw.WriteHeader(0, nil); err != nil {
				return err
			}
			if _, err := sw.Write([]byte("z")); err != nil {
				return err
			}
			return sw.Close()
		}, "z"},
		{"guarded-0", func(c *celeris.Context) error {
			// A writer taken and not used: the answer goes through the
			// guarded writer.
			if c.StreamWriter() == nil {
				return c.String(200, "no stream writer")
			}
			return celeris.NewHTTPError(0, "g")
		}, "g"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(celeris.ToHandler(tc.h))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			b, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != 500 || string(b) != tc.body {
				t.Errorf("status %d body %q err=%v, want 500 %q", resp.StatusCode, b, err, tc.body)
			}
		})
	}
}
