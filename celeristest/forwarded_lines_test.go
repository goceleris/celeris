package celeristest_test

import (
	"testing"

	"github.com/goceleris/celeris/celeristest"
)

// Several WithHeader calls with one name are several lines of the request, as
// the engines hand them to a handler: separate entries, in order (only Cookie
// is joined). ClientIP reads every X-Forwarded-For line.
func TestSeveralForwardedForLines(t *testing.T) {
	ctx, _ := celeristest.NewContext("GET", "/",
		celeristest.WithRemoteAddr("10.0.0.2:5000"),
		celeristest.WithTrustedProxies("10.0.0.0/8"),
		celeristest.WithHeader("X-Forwarded-For", "6.6.6.6"),
		celeristest.WithHeader("X-Forwarded-For", "1.2.3.4"),
	)
	defer celeristest.ReleaseContext(ctx)
	var lines []string
	for _, h := range ctx.RequestHeaders() {
		if h[0] == "x-forwarded-for" {
			lines = append(lines, h[1])
		}
	}
	if len(lines) != 2 || lines[0] != "6.6.6.6" || lines[1] != "1.2.3.4" {
		t.Fatalf("x-forwarded-for entries = %q, want [6.6.6.6 1.2.3.4]", lines)
	}
	if got := ctx.ClientIP(); got != "1.2.3.4" {
		t.Errorf("ClientIP() = %q, want 1.2.3.4", got)
	}
}

func TestForwardedForLinesNeedATrustedPeer(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts []celeristest.Option
	}{
		{"untrusted peer", []celeristest.Option{
			celeristest.WithRemoteAddr("198.51.100.7:5000"),
			celeristest.WithTrustedProxies("10.0.0.0/8"),
		}},
		{"no trusted proxies", []celeristest.Option{
			celeristest.WithRemoteAddr("198.51.100.7:5000"),
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := append(tt.opts,
				celeristest.WithHeader("X-Forwarded-For", "6.6.6.6"),
				celeristest.WithHeader("X-Forwarded-For", "1.2.3.4"))
			ctx, _ := celeristest.NewContext("GET", "/", opts...)
			defer celeristest.ReleaseContext(ctx)
			if got := ctx.ClientIP(); got != "198.51.100.7" {
				t.Errorf("ClientIP() = %q, want the peer 198.51.100.7", got)
			}
		})
	}
}

func TestRealIPMustBeAnAddress(t *testing.T) {
	for _, tt := range []struct{ name, value, want string }{
		{"an address", "198.51.100.1", "198.51.100.1"},
		{"text", "not an ip", "10.0.0.2"},
		{"only spaces", "   ", "10.0.0.2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := celeristest.NewContext("GET", "/",
				celeristest.WithRemoteAddr("10.0.0.2:5000"),
				celeristest.WithTrustedProxies("10.0.0.0/8"),
				celeristest.WithHeader("X-Real-Ip", tt.value),
			)
			defer celeristest.ReleaseContext(ctx)
			if got := ctx.ClientIP(); got != tt.want {
				t.Errorf("ClientIP() = %q, want %q", got, tt.want)
			}
		})
	}
}
