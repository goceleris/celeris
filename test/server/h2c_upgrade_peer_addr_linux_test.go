//go:build linux

package celeris_test

import (
	"strings"
	"testing"

	"github.com/goceleris/celeris"
)

// The request of an RFC 7540 section 3.2 h2c Upgrade is stream 1 of the
// connection it upgrades, and it must see the same peer as the HTTP/1.1
// request that carried it: RemoteAddr and ClientIP are never empty, whatever
// the engine and the route. (The native engines ran the handler of stream 1
// before the peer address was set on the HTTP/2 state, so both were empty.)
func TestH2CUpgradeRequestHasThePeerAddressOnEveryEngine(t *testing.T) {
	configs := []struct {
		name    string
		trusted []string
	}{
		{"no trusted proxies", nil},
		{"trusted peer", []string{"127.0.0.0/8", "::1/128"}},
		{"untrusted peer", []string{"10.0.0.0/8"}},
	}
	for _, e := range engines761 {
		for _, cfg := range configs {
			t.Run(e.name+"/"+cfg.name, func(t *testing.T) {
				addr := startServerConfig421(t, celeris.Config{Engine: e.eng, TrustedProxies: cfg.trusted}, func(s *celeris.Server) {
					s.GET("/who", func(c *celeris.Context) error {
						return c.String(200, "REMOTE<%s> IP<%s>", c.RemoteAddr(), c.ClientIP())
					})
				})
				for _, mode := range []string{"h1", "h2c-upgrade"} {
					out, err := cookieReq889(addr, "/who", "x", mode == "h2c-upgrade")
					if err != nil {
						t.Fatalf("%s: %v", mode, err)
					}
					if mode == "h2c-upgrade" && strings.HasPrefix(out, "HTTP/1.") {
						t.Fatalf("h2c-upgrade: the server answered over HTTP/1.1 (no upgrade): %q", out[:min(len(out), 200)])
					}
					if !strings.Contains(out, "REMOTE<127.0.0.1:") || !strings.Contains(out, "> IP<127.0.0.1>") {
						t.Errorf("%s: the handler answered %q, want a loopback RemoteAddr and ClientIP 127.0.0.1", mode, out[max(0, len(out)-80):])
					}
				}
				status, body := h2Get944(t, addr, "/who", nil, false)
				if status != "200" || !strings.Contains(body, "REMOTE<127.0.0.1:") || !strings.Contains(body, "> IP<127.0.0.1>") {
					t.Errorf("h2: status %q body %q, want 200 with a loopback RemoteAddr and ClientIP 127.0.0.1", status, body)
				}
			})
		}
	}
}
