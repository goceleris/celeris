//go:build linux

package celeris_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/proxy"
)

// A request that carries X-Forwarded-For in several lines reaches the handler
// with one entry per line, in order, on every engine and protocol (only Cookie
// is joined before the handler runs). With trusted proxies, ClientIP and the
// proxy middleware read every line as one list, so the address a trusted proxy
// adds in its own line is the one they walk to, not the first line's.
//
// The peer is 127.0.0.1. Plain HTTP/1.1, the RFC 7540 §3.2 h2c Upgrade request
// (replayed as HTTP/2 stream 1 from its HTTP/1 lines) and HTTP/2 with prior
// knowledge are each sent with the lines as separate fields.

// forwardedProbe answers with the address ClientIP returns and how many
// X-Forwarded-For entries the handler's header list holds.
func forwardedProbe(c *celeris.Context) error {
	n := 0
	for _, h := range c.RequestHeaders() {
		if h[0] == "x-forwarded-for" {
			n++
		}
	}
	return c.String(200, "IP<%s> LINES<%d>", c.ClientIP(), n)
}

func TestForwardedForLinesOnEveryEngine(t *testing.T) {
	type tcase struct {
		name    string
		fields  [][2]string // the request's header fields, each its own line
		trusted []string    // Config.TrustedProxies
		want    string
		lines   int // X-Forwarded-For entries the handler's list holds
	}
	xff := func(v string) [2]string { return [2]string{"x-forwarded-for", v} }
	loopback := []string{"127.0.0.0/8", "::1/128"}
	cases := []tcase{
		{"two lines, trusted peer", [][2]string{xff("6.6.6.6"), xff("1.2.3.4")}, loopback, "1.2.3.4", 2},
		{"one line of two entries, trusted peer", [][2]string{xff("6.6.6.6, 1.2.3.4")}, loopback, "1.2.3.4", 1},
		{"a chain in each of two lines", [][2]string{xff("6.6.6.6, 7.7.7.7"), xff("1.2.3.4, 127.0.0.1")}, loopback, "1.2.3.4", 2},
		{"three lines", [][2]string{xff("6.6.6.6"), xff("5.5.5.5"), xff("1.2.3.4")}, loopback, "1.2.3.4", 3},
		{"IPv6 entries in two lines", [][2]string{xff("2001:db8::1"), xff("2001:db8::2")}, loopback, "2001:db8::2", 2},
		{"an empty line before the proxy's", [][2]string{xff(""), xff("1.2.3.4")}, loopback, "1.2.3.4", 2},
		{"two lines, untrusted peer", [][2]string{xff("6.6.6.6"), xff("1.2.3.4")}, []string{"10.0.0.0/8"}, "127.0.0.1", 2},
		{"two lines, no trusted proxies", [][2]string{xff("6.6.6.6"), xff("1.2.3.4")}, nil, "127.0.0.1", 2},
		{"an address in X-Real-Ip", [][2]string{{"x-real-ip", "198.51.100.1"}}, loopback, "198.51.100.1", 0},
		{"text in X-Real-Ip", [][2]string{{"x-real-ip", "not an ip"}}, loopback, "127.0.0.1", 0},
		{"an address in X-Real-Ip, untrusted peer", [][2]string{{"x-real-ip", "198.51.100.1"}}, []string{"10.0.0.0/8"}, "127.0.0.1", 0},
	}
	for _, e := range engines761 {
		for _, tc := range cases {
			for _, path := range []string{"/ip", "/proxy"} {
				if path == "/proxy" && tc.trusted == nil {
					continue // the middleware without trusted proxies is a no-op, tested elsewhere
				}
				t.Run(e.name+"/"+tc.name+path, func(t *testing.T) {
					addr := startServerConfig421(t, celeris.Config{Engine: e.eng, TrustedProxies: tc.trusted}, func(s *celeris.Server) {
						s.GET("/ip", forwardedProbe)
						if tc.trusted != nil {
							s.GET("/proxy", proxy.New(proxy.Config{TrustedProxies: tc.trusted}), forwardedProbe)
						}
					})
					want := fmt.Sprintf("IP<%s> LINES<%d>", tc.want, tc.lines)
					lines := make([]string, len(tc.fields))
					for i, f := range tc.fields {
						lines[i] = f[0] + ": " + f[1]
					}
					for _, mode := range []string{"h1", "h2c-upgrade"} {
						out, err := linesReq889(addr, path, lines, mode == "h2c-upgrade")
						if err != nil {
							t.Fatalf("%s: %v", mode, err)
						}
						if !strings.Contains(out, want) {
							t.Errorf("%s: the handler answered %q, want it to contain %q", mode, out[:min(len(out), 300)], want)
						}
					}
					status, body := h2Get944(t, addr, path, tc.fields, false)
					if status != "200" || body != want {
						t.Errorf("h2: status %q body %q, want 200 %q", status, body, want)
					}
				})
			}
		}
	}
}
