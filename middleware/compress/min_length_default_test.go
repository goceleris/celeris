package compress

import (
	"strings"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// encodedWith returns the Content-Encoding of the response mw gives to a gzip
// request for a text/plain body of n bytes (all 'x', which gzip shortens from
// about a hundred bytes up).
func encodedWith(t *testing.T, mw celeris.HandlerFunc, n int) string {
	t.Helper()
	body := []byte(strings.Repeat("x", n))
	ctx, rec := celeristest.NewContextT(t, "GET", "/data",
		celeristest.WithHeader("accept-encoding", "gzip"),
		celeristest.WithHandlers(mw, func(c *celeris.Context) error {
			return c.Blob(200, "text/plain", body)
		}),
	)
	if err := ctx.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	return rec.Header("content-encoding")
}

// A Config that leaves MinLength at 0 keeps the default of 256, whatever
// else it sets. Before, 0 compressed every non-empty body.
func TestMinLengthZeroKeepsDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		mw   celeris.HandlerFunc
	}{
		{"no Config", New()},
		{"empty Config", New(Config{})},
		{"explicit zero", New(Config{MinLength: 0})},
		{"only Encodings", New(Config{Encodings: []string{"gzip"}})},
		{"only a level", New(Config{GzipLevel: LevelFastest})},
		{"only SkipPaths", New(Config{SkipPaths: []string{"/other"}})},
		{"only ExcludedContentTypes", New(Config{ExcludedContentTypes: []string{"image/"}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mw := tc.mw
			if got := encodedWith(t, mw, 255); got != "" {
				t.Errorf("255 bytes: content-encoding %q, want none (under the default 256)", got)
			}
			if got := encodedWith(t, mw, 256); got != "gzip" {
				t.Errorf("256 bytes: content-encoding %q, want gzip (at the default 256)", got)
			}
			if got := encodedWith(t, mw, 100); got != "" {
				t.Errorf("100 bytes: content-encoding %q, want none", got)
			}
		})
	}
}

// MinLength 1 is how to compress every non-empty body.
func TestMinLengthOneCompressesEveryNonEmptyBody(t *testing.T) {
	mw := New(Config{MinLength: 1})
	if got := encodedWith(t, mw, 100); got != "gzip" {
		t.Errorf("100 bytes: content-encoding %q, want gzip", got)
	}
	if got := encodedWith(t, mw, 255); got != "gzip" {
		t.Errorf("255 bytes: content-encoding %q, want gzip", got)
	}

	// An empty body is still sent as it is.
	ctx, rec := celeristest.NewContextT(t, "GET", "/data",
		celeristest.WithHeader("accept-encoding", "gzip"),
		celeristest.WithHandlers(mw, func(c *celeris.Context) error {
			return c.Blob(200, "text/plain", nil)
		}),
	)
	if err := ctx.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if got := rec.Header("content-encoding"); got != "" {
		t.Errorf("empty body: content-encoding %q, want none", got)
	}
}

// A MinLength the Config sets is used as it is, above or below the default.
func TestMinLengthExplicitValueApplies(t *testing.T) {
	if got := encodedWith(t, New(Config{MinLength: 120}), 120); got != "gzip" {
		t.Errorf("MinLength 120, 120 bytes: content-encoding %q, want gzip", got)
	}
	if got := encodedWith(t, New(Config{MinLength: 120}), 119); got != "" {
		t.Errorf("MinLength 120, 119 bytes: content-encoding %q, want none", got)
	}
	if got := encodedWith(t, New(Config{MinLength: 1024}), 1000); got != "" {
		t.Errorf("MinLength 1024, 1000 bytes: content-encoding %q, want none", got)
	}
	if got := encodedWith(t, New(Config{MinLength: 1024}), 1024); got != "gzip" {
		t.Errorf("MinLength 1024, 1024 bytes: content-encoding %q, want gzip", got)
	}
}

func TestApplyDefaultsMinLength(t *testing.T) {
	for _, tc := range []struct {
		in, want int
	}{{0, 256}, {1, 1}, {256, 256}, {5000, 5000}} {
		if got := applyDefaults(Config{MinLength: tc.in}).MinLength; got != tc.want {
			t.Errorf("applyDefaults MinLength %d = %d, want %d", tc.in, got, tc.want)
		}
	}
	// A negative value is not an unset field: validate rejects it.
	defer func() {
		if recover() == nil {
			t.Error("MinLength -1: want a panic")
		}
	}()
	New(Config{MinLength: -1})
}
