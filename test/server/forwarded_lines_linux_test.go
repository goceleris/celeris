//go:build linux

package celeris_test

import (
	"bytes"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/proxy"
)

// A request that carries X-Forwarded-For in several lines reaches the handler
// with one entry per line, in order, on every engine and protocol (only Cookie
// is joined before the handler runs). With trusted proxies, ClientIP and the
// proxy middleware read every line as one list, so the address a trusted proxy
// adds in its own line is the one they walk to, not the first line's.
//
// ClientIP is never empty: whatever the row, it is the peer address at the
// least, on every engine and every path.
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
						// linesReq889 returns the body of stream 1 after an upgrade and
						// the whole HTTP/1.1 answer when the server did not upgrade.
						if mode == "h2c-upgrade" && strings.HasPrefix(out, "HTTP/1.") {
							t.Fatalf("h2c-upgrade: the server answered over HTTP/1.1 (no upgrade): %q", out[:min(len(out), 200)])
						}
						if !strings.Contains(out, want) {
							t.Errorf("%s: the handler answered %q, want it to contain %q", mode, out[:min(len(out), 300)], want)
						}
						if strings.Contains(out, "IP<>") {
							t.Errorf("%s: ClientIP is empty in %q: it is the peer address at the least", mode, out[:min(len(out), 300)])
						}
					}
					status, body := h2Get944(t, addr, path, tc.fields, false)
					if status != "200" || body != want {
						t.Errorf("h2: status %q body %q, want 200 %q", status, body, want)
					}
					if strings.Contains(body, "IP<>") {
						t.Errorf("h2: ClientIP is empty in %q: it is the peer address at the least", body)
					}
				})
			}
		}
	}
}

// h2GetTrailers sends one GET on a fresh h2c connection (prior knowledge) whose
// header block carries fields and whose trailer block, sent after the headers
// without END_STREAM, carries trailers, and returns the response's status and
// body.
func h2GetTrailers(t *testing.T, addr, path string, fields, trailers [][2]string) (status, body string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
		t.Fatal(err)
	}
	fr := http2.NewFramer(conn, conn)
	if err := fr.WriteSettings(); err != nil {
		t.Fatal(err)
	}
	encode := func(fs [][2]string) []byte {
		var hb bytes.Buffer
		enc := hpack.NewEncoder(&hb)
		for _, f := range fs {
			if err := enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}); err != nil {
				t.Fatal(err)
			}
		}
		return hb.Bytes()
	}
	head := append([][2]string{{":method", "POST"}, {":scheme", "http"}, {":authority", addr}, {":path", path}}, fields...)
	if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: encode(head), EndHeaders: true}); err != nil {
		t.Fatal(err)
	}
	if err := fr.WriteData(1, false, []byte("body")); err != nil {
		t.Fatal(err)
	}
	if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: encode(trailers), EndStream: true, EndHeaders: true}); err != nil {
		t.Fatal(err)
	}
	return readH2Response944(t, fr)
}

// An HTTP/2 client's request trailers are appended to the header list the
// handler reads on the native engines (the std engine keeps them apart). A
// trailer is not a line of the request's header: with a trusted peer, the
// address the proxy wrote in the header block stands.
func TestForwardedForTrailerIsNotALineOnEveryEngine(t *testing.T) {
	loopback := []string{"127.0.0.0/8", "::1/128"}
	probe := func(c *celeris.Context) error { return c.String(200, "IP<%s>", c.ClientIP()) }
	for _, e := range engines761 {
		for _, path := range []string{"/ip", "/proxy"} {
			t.Run(e.name+path, func(t *testing.T) {
				addr := startServerConfig421(t, celeris.Config{Engine: e.eng, TrustedProxies: loopback}, func(s *celeris.Server) {
					s.POST("/ip", probe)
					s.POST("/proxy", proxy.New(proxy.Config{TrustedProxies: loopback}), probe)
				})
				status, body := h2GetTrailers(t, addr, path,
					[][2]string{{"x-forwarded-for", "1.2.3.4"}, {"te", "trailers"}},
					[][2]string{{"x-forwarded-for", "6.6.6.6"}})
				if status != "200" || body != "IP<1.2.3.4>" {
					t.Errorf("status %q body %q, want 200 \"IP<1.2.3.4>\"", status, body)
				}
			})
		}
	}
}
