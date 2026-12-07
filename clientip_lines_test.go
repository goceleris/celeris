package celeris

import (
	"net"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// A request may carry X-Forwarded-For in several lines, and every engine
// delivers them as separate entries of the stream's header list, in order. A
// trusted proxy that adds its own line leaves the line it received in front
// of its own, so ClientIP reads every line, in order, as one list.

func xffLine(v string) [2]string { return [2]string{"x-forwarded-for", v} }

func mustNets(t *testing.T, cidrs ...string) []*net.IPNet {
	t.Helper()
	var nets []*net.IPNet
	for _, cidr := range cidrs {
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		nets = append(nets, n)
	}
	return nets
}

func TestClientIPSeveralForwardedForLines(t *testing.T) {
	const trusted = "10.0.0.0/8"
	tests := []struct {
		name     string
		remote   string
		headers  [][2]string
		cidrs    []string
		expected string
	}{
		{
			name:     "the proxy's own line is the last one",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("6.6.6.6"), xffLine("1.2.3.4")},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:     "one line of the same two entries behaves as before",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("6.6.6.6, 1.2.3.4")},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:     "the walk crosses from the last line into the one before",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("1.2.3.4"), xffLine("10.0.0.5, 10.0.0.6")},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:     "a chain in each line",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("6.6.6.6, 7.7.7.7"), xffLine("1.2.3.4, 10.0.0.1")},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:     "three lines",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("6.6.6.6"), xffLine("5.5.5.5"), xffLine("1.2.3.4")},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:   "other headers between the lines",
			remote: "10.0.0.2:5000",
			headers: [][2]string{
				xffLine("6.6.6.6"), {"x-other", "y"}, xffLine("1.2.3.4"), {"x-real-ip", "9.9.9.9"},
			},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:     "IPv6 entries in two lines",
			remote:   "[fd00::2]:5000",
			headers:  [][2]string{xffLine("2001:db8::1"), xffLine("2001:db8::2")},
			cidrs:    []string{"fd00::/8"},
			expected: "2001:db8::2",
		},
		{
			name:     "IPv4-mapped peer, two lines",
			remote:   "[::ffff:10.0.0.2]:5000",
			headers:  [][2]string{xffLine("6.6.6.6"), xffLine("1.2.3.4")},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:     "an empty line before the proxy's",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine(""), xffLine("1.2.3.4")},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:     "an empty line after the proxy's",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("1.2.3.4"), xffLine("")},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:     "a line of spaces before the proxy's",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("   "), xffLine("1.2.3.4")},
			cidrs:    []string{trusted},
			expected: "1.2.3.4",
		},
		{
			name:     "one line of spaces is a list with no entry: the peer, not X-Real-Ip",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("   "), {"x-real-ip", "198.51.100.1"}},
			cidrs:    []string{trusted},
			expected: "10.0.0.2",
		},
		{
			name:     "one empty line falls through to X-Real-Ip as before",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine(""), {"x-real-ip", "198.51.100.1"}},
			cidrs:    []string{trusted},
			expected: "198.51.100.1",
		},
		{
			name:     "only empty lines fall through to X-Real-Ip",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine(""), xffLine(""), {"x-real-ip", "198.51.100.1"}},
			cidrs:    []string{trusted},
			expected: "198.51.100.1",
		},
		{
			name:     "a malformed entry in the last line stops the walk",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("6.6.6.6"), xffLine("not-an-ip")},
			cidrs:    []string{trusted},
			expected: "10.0.0.2",
		},
		{
			name:     "every entry of every line is trusted",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("10.0.0.8"), xffLine("10.0.0.9")},
			cidrs:    []string{trusted},
			expected: "10.0.0.2",
		},
		{
			name:     "several lines from an untrusted peer",
			remote:   "198.51.100.7:5000",
			headers:  [][2]string{xffLine("6.6.6.6"), xffLine("1.2.3.4")},
			cidrs:    []string{trusted},
			expected: "198.51.100.7",
		},
		{
			name:     "several lines without trusted proxies",
			remote:   "10.0.0.2:5000",
			headers:  [][2]string{xffLine("6.6.6.6"), xffLine("1.2.3.4")},
			expected: "10.0.0.2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := clientIPContext(t, tt.remote, tt.headers, tt.cidrs...)
			if got := c.ClientIP(); got != tt.expected {
				t.Fatalf("ClientIP() = %q, want %q", got, tt.expected)
			}
		})
	}
}

// TestClientIPForwardedForLinesFromRawHeaders reads the lines the way the
// native HTTP/1 engines hand them over: raw header lines that
// MaterializeHeaders appends to the header list.
func TestClientIPForwardedForLinesFromRawHeaders(t *testing.T) {
	st := stream.NewStream(1)
	st.Method, st.Path, st.Scheme, st.Authority = "GET", "/ip", "http", "x"
	st.LazyRawHeaders = [][2][]byte{
		{[]byte("Host"), []byte("x")},
		{[]byte("X-Forwarded-For"), []byte("6.6.6.6")},
		{[]byte("Cookie"), []byte("a=1")},
		{[]byte("x-forwarded-for"), []byte("1.2.3.4")},
	}
	st.RemoteAddr = "10.0.0.2:5000"
	st.ResponseWriter = &mockResponseWriter{}
	t.Cleanup(st.Release)
	c := acquireContext(st)
	t.Cleanup(func() { releaseContext(c) })
	setTestTrustedNets(c, mustNets(t, "10.0.0.0/8"))
	if got := c.ClientIP(); got != "1.2.3.4" {
		t.Fatalf("ClientIP() = %q, want 1.2.3.4", got)
	}
}

func TestClientIPRealIPMustBeAnAddress(t *testing.T) {
	tests := []struct {
		name     string
		remote   string
		headers  [][2]string
		cidrs    []string
		expected string
	}{
		{"an IPv4 address", "10.0.0.2:5000", [][2]string{{"x-real-ip", "198.51.100.1"}}, []string{"10.0.0.0/8"}, "198.51.100.1"},
		{"an IPv4 address with spaces around it", "10.0.0.2:5000", [][2]string{{"x-real-ip", "  198.51.100.1 "}}, []string{"10.0.0.0/8"}, "198.51.100.1"},
		{"an IPv6 address", "10.0.0.2:5000", [][2]string{{"x-real-ip", "2001:db8::5"}}, []string{"10.0.0.0/8"}, "2001:db8::5"},
		{"text", "10.0.0.2:5000", [][2]string{{"x-real-ip", "not an ip"}}, []string{"10.0.0.0/8"}, "10.0.0.2"},
		{"a host name", "10.0.0.2:5000", [][2]string{{"x-real-ip", "example.com"}}, []string{"10.0.0.0/8"}, "10.0.0.2"},
		{"an address with a port", "10.0.0.2:5000", [][2]string{{"x-real-ip", "198.51.100.1:80"}}, []string{"10.0.0.0/8"}, "10.0.0.2"},
		{"a list of addresses", "10.0.0.2:5000", [][2]string{{"x-real-ip", "198.51.100.1, 198.51.100.2"}}, []string{"10.0.0.0/8"}, "10.0.0.2"},
		{"a value with a line feed", "10.0.0.2:5000", [][2]string{{"x-real-ip", "198.51.100.1\nx: y"}}, []string{"10.0.0.0/8"}, "10.0.0.2"},
		{"an empty value", "10.0.0.2:5000", [][2]string{{"x-real-ip", ""}}, []string{"10.0.0.0/8"}, "10.0.0.2"},
		{"only spaces", "10.0.0.2:5000", [][2]string{{"x-real-ip", "   "}}, []string{"10.0.0.0/8"}, "10.0.0.2"},
		{"text, with a valid X-Forwarded-For", "10.0.0.2:5000", [][2]string{{"x-real-ip", "not an ip"}, xffLine("1.2.3.4")}, []string{"10.0.0.0/8"}, "1.2.3.4"},
		{"text, from an untrusted peer", "198.51.100.7:5000", [][2]string{{"x-real-ip", "not an ip"}}, []string{"10.0.0.0/8"}, "198.51.100.7"},
		{"an address, from an untrusted peer", "198.51.100.7:5000", [][2]string{{"x-real-ip", "198.51.100.1"}}, []string{"10.0.0.0/8"}, "198.51.100.7"},
		{"text, without trusted proxies", "10.0.0.2:5000", [][2]string{{"x-real-ip", "not an ip"}}, nil, "10.0.0.2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := clientIPContext(t, tt.remote, tt.headers, tt.cidrs...)
			if got := c.ClientIP(); got != tt.expected {
				t.Fatalf("ClientIP() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestJoinHeaderLines(t *testing.T) {
	h := func(kv ...string) [][2]string {
		var out [][2]string
		for i := 0; i < len(kv); i += 2 {
			out = append(out, [2]string{kv[i], kv[i+1]})
		}
		return out
	}
	tests := []struct {
		name string
		list [][2]string
		want string
	}{
		{"none", h("a", "1"), ""},
		{"one", h("a", "1", "x", "p"), "p"},
		{"two", h("x", "p", "a", "1", "x", "q"), "p,q"},
		{"three", h("x", "p", "x", "q", "x", "r"), "p,q,r"},
		{"empty lines are left out", h("x", "", "x", "p", "x", "", "x", "q"), "p,q"},
		{"only empty lines", h("x", "", "x", ""), ""},
		{"the value is not trimmed", h("x", " p ", "x", "q "), " p ,q "},
	}
	for _, tt := range tests {
		if got := joinHeaderLines(tt.list, "x"); got != tt.want {
			t.Errorf("%s: joinHeaderLines = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestClientIPForwardedForAllocs pins that a request with one X-Forwarded-For
// line allocates nothing for the join, and that the join is the only
// allocation of one with several.
func TestClientIPForwardedForAllocs(t *testing.T) {
	one := clientIPContext(t, "10.0.0.2:5000", [][2]string{xffLine("1.2.3.4")}, "10.0.0.0/8")
	if n := testing.AllocsPerRun(100, func() { _ = one.joinedHeader("x-forwarded-for") }); n != 0 {
		t.Errorf("one line: %v allocs per call, want 0", n)
	}
	two := clientIPContext(t, "10.0.0.2:5000", [][2]string{xffLine("6.6.6.6"), xffLine("1.2.3.4")}, "10.0.0.0/8")
	if n := testing.AllocsPerRun(100, func() { _ = two.joinedHeader("x-forwarded-for") }); n > 1 {
		t.Errorf("two lines: %v allocs per call, want at most 1", n)
	}
}

// An HTTP/2 request's trailers are appended to the stream's header list, after
// the request's own fields. A trailer is not a line of the request's header:
// the address a trusted proxy wrote in the header block stands.
func TestClientIPForwardedForTrailerIsNotALine(t *testing.T) {
	st := stream.NewStream(1)
	st.Headers = append(st.Headers,
		[2]string{":method", "GET"}, [2]string{":path", "/ip"},
		xffLine("1.2.3.4"))
	st.RemoteAddr = "10.0.0.2:5000"
	st.ResponseWriter = &mockResponseWriter{}
	t.Cleanup(st.Release)
	st.MarkTrailers()
	st.AddHeadersBatch([][2]string{xffLine("6.6.6.6"), {"x-real-ip", "9.9.9.9"}})
	c := acquireContext(st)
	t.Cleanup(func() { releaseContext(c) })
	setTestTrustedNets(c, mustNets(t, "10.0.0.0/8"))
	if got := c.ClientIP(); got != "1.2.3.4" {
		t.Fatalf("ClientIP() = %q, want 1.2.3.4", got)
	}
	if got := c.joinedHeader("x-forwarded-for"); got != "1.2.3.4" {
		t.Fatalf("joinedHeader = %q, want 1.2.3.4", got)
	}
}
