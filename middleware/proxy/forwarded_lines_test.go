package proxy

import (
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// A request may carry X-Forwarded-For in several lines (a proxy that adds its
// own line leaves the one it received in front of it). The middleware reads
// every line, in order, as one list and walks it right to left, and takes
// X-Real-Ip only when it is an address.

func TestSeveralForwardedForLines(t *testing.T) {
	line := func(v string) celeristest.Option { return celeristest.WithHeader("X-Forwarded-For", v) }
	tests := []struct {
		name   string
		cfg    Config
		remote string
		opts   []celeristest.Option
		want   string // ClientIP after the middleware
	}{
		{
			name:   "the proxy's own line is the last one",
			cfg:    Config{TrustedProxies: []string{"10.0.0.0/8"}},
			remote: "10.0.0.1:1234",
			opts:   []celeristest.Option{line("6.6.6.6"), line("1.2.3.4")},
			want:   "1.2.3.4",
		},
		{
			name:   "one line of the same two entries behaves as before",
			cfg:    Config{TrustedProxies: []string{"10.0.0.0/8"}},
			remote: "10.0.0.1:1234",
			opts:   []celeristest.Option{line("6.6.6.6, 1.2.3.4")},
			want:   "1.2.3.4",
		},
		{
			name:   "the walk crosses from the last line into the one before",
			cfg:    Config{TrustedProxies: []string{"10.0.0.0/8"}},
			remote: "10.0.0.1:1234",
			opts:   []celeristest.Option{line("1.2.3.4"), line("10.0.0.5, 10.0.0.6")},
			want:   "1.2.3.4",
		},
		{
			name:   "a chain in each line",
			cfg:    Config{TrustedProxies: []string{"10.0.0.0/8"}},
			remote: "10.0.0.1:1234",
			opts:   []celeristest.Option{line("6.6.6.6, 7.7.7.7"), line("1.2.3.4, 10.0.0.1")},
			want:   "1.2.3.4",
		},
		{
			name:   "IPv6 entries in two lines",
			cfg:    Config{TrustedProxies: []string{"fd00::/8"}},
			remote: "[fd00::2]:1234",
			opts:   []celeristest.Option{line("2001:db8::1"), line("2001:db8::2")},
			want:   "2001:db8::2",
		},
		{
			name:   "an empty line before the proxy's",
			cfg:    Config{TrustedProxies: []string{"10.0.0.0/8"}},
			remote: "10.0.0.1:1234",
			opts:   []celeristest.Option{line(""), line("1.2.3.4")},
			want:   "1.2.3.4",
		},
		{
			name:   "an empty line after the proxy's",
			cfg:    Config{TrustedProxies: []string{"10.0.0.0/8"}},
			remote: "10.0.0.1:1234",
			opts:   []celeristest.Option{line("1.2.3.4"), line("")},
			want:   "1.2.3.4",
		},
		{
			name:   "a line of spaces before the proxy's",
			cfg:    Config{TrustedProxies: []string{"10.0.0.0/8"}},
			remote: "10.0.0.1:1234",
			opts:   []celeristest.Option{line("   "), line("1.2.3.4")},
			want:   "1.2.3.4",
		},
		{
			name:   "a malformed entry in the last line stops the walk: the peer stays",
			cfg:    Config{TrustedProxies: []string{"10.0.0.0/8"}},
			remote: "10.0.0.1:1234",
			opts:   []celeristest.Option{line("6.6.6.6"), line("not-an-ip")},
			want:   "10.0.0.1",
		},
		{
			name:   "several lines from an untrusted peer",
			cfg:    Config{TrustedProxies: []string{"10.0.0.0/8"}},
			remote: "203.0.113.1:1234",
			opts:   []celeristest.Option{line("6.6.6.6"), line("1.2.3.4")},
			want:   "203.0.113.1",
		},
		{
			name:   "several lines with no trusted proxies",
			cfg:    Config{},
			remote: "10.0.0.1:1234",
			opts:   []celeristest.Option{line("6.6.6.6"), line("1.2.3.4")},
			want:   "10.0.0.1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := append([]celeristest.Option{celeristest.WithRemoteAddr(tt.remote)}, tt.opts...)
			ctx, _ := celeristest.NewContextT(t, "GET", "/", opts...)
			if err := New(tt.cfg)(ctx); err != nil {
				t.Fatal(err)
			}
			if got := ctx.ClientIP(); got != tt.want {
				t.Fatalf("ClientIP() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestForwardedForLinesThroughAChain runs the middleware in front of a handler
// on one request that carries two lines.
func TestForwardedForLinesThroughAChain(t *testing.T) {
	var seen string
	handler := func(c *celeris.Context) error {
		seen = c.ClientIP()
		return nil
	}
	ctx, _ := celeristest.NewContextT(t, "GET", "/",
		celeristest.WithRemoteAddr("10.0.0.1:1234"),
		celeristest.WithHeader("X-Forwarded-For", "6.6.6.6"),
		celeristest.WithHeader("X-Forwarded-For", "1.2.3.4"),
		celeristest.WithHandlers(New(Config{TrustedProxies: []string{"10.0.0.0/8"}}), handler),
	)
	if err := ctx.Next(); err != nil {
		t.Fatal(err)
	}
	if seen != "1.2.3.4" {
		t.Fatalf("the handler saw %q, want 1.2.3.4", seen)
	}
}

func TestRealIPMustBeAnAddress(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{"an address", "198.51.100.1", "198.51.100.1"},
		{"an address with spaces around it", "  198.51.100.1 ", "198.51.100.1"},
		{"an IPv6 address", "2001:db8::5", "2001:db8::5"},
		{"text", "not an ip", "10.0.0.1"},
		{"an address with a port", "198.51.100.1:80", "10.0.0.1"},
		{"a list of addresses", "198.51.100.1, 198.51.100.2", "10.0.0.1"},
		{"an empty value", "", "10.0.0.1"},
		{"only spaces", "   ", "10.0.0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Two ways to the same answer. The middleware alone, with the
			// native ClientIP not allowed to read the header itself
			// (no TrustedProxies of its own), and the middleware in front
			// of a Context that also has trusted proxies, where a value
			// the middleware rejected must not come back through ClientIP.
			ctx, _ := celeristest.NewContextT(t, "GET", "/",
				celeristest.WithRemoteAddr("10.0.0.1:1234"),
				celeristest.WithHeader("X-Real-Ip", tt.value),
			)
			if err := New(Config{TrustedProxies: []string{"10.0.0.0/8"}})(ctx); err != nil {
				t.Fatal(err)
			}
			if got := ctx.ClientIP(); got != tt.want {
				t.Fatalf("middleware alone: ClientIP() = %q, want %q", got, tt.want)
			}

			ctx, _ = celeristest.NewContextT(t, "GET", "/",
				celeristest.WithRemoteAddr("10.0.0.1:1234"),
				celeristest.WithHeader("X-Real-Ip", tt.value),
				celeristest.WithTrustedProxies("10.0.0.0/8"),
			)
			if err := New(Config{TrustedProxies: []string{"10.0.0.0/8"}})(ctx); err != nil {
				t.Fatal(err)
			}
			if got := ctx.ClientIP(); got != tt.want {
				t.Fatalf("with trusted proxies on the Context: ClientIP() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRealIPFromAnUntrustedPeerIsIgnored(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/",
		celeristest.WithRemoteAddr("203.0.113.1:1234"),
		celeristest.WithHeader("X-Real-Ip", "198.51.100.1"),
		celeristest.WithTrustedProxies("10.0.0.0/8"),
	)
	if err := New(Config{TrustedProxies: []string{"10.0.0.0/8"}})(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ctx.ClientIP(); got != "203.0.113.1" {
		t.Fatalf("ClientIP() = %q, want the peer 203.0.113.1", got)
	}
}

// A header listed in TrustedHeaders other than the two with a walk of their
// own is a single value, used only when it is an address.
func TestOtherTrustedHeaderMustBeAnAddress(t *testing.T) {
	for _, tt := range []struct{ name, value, want string }{
		{"an address", "198.51.100.1", "198.51.100.1"},
		{"text", "not an ip", "10.0.0.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := celeristest.NewContextT(t, "GET", "/",
				celeristest.WithRemoteAddr("10.0.0.1:1234"),
				celeristest.WithHeader("CF-Connecting-IP", tt.value),
				celeristest.WithTrustedProxies("10.0.0.0/8"),
			)
			cfg := Config{TrustedProxies: []string{"10.0.0.0/8"}, TrustedHeaders: []string{"cf-connecting-ip"}}
			if err := New(cfg)(ctx); err != nil {
				t.Fatal(err)
			}
			if got := ctx.ClientIP(); got != tt.want {
				t.Fatalf("ClientIP() = %q, want %q", got, tt.want)
			}
		})
	}
}
