//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/adapters"
)

// celeris#1545: Adapt, AdaptFunc and adapters.WrapMiddleware built the
// *http.Request of a net/http handler without RemoteAddr, on every engine and
// protocol. The handler must see the connection's peer address, host and port,
// exactly: the client's own local address.
//
// The peer is what net/http reports. It is not the client Config.TrustedProxies
// resolves: the "trusted" arms send an X-Forwarded-For from a trusted peer, so
// ClientIP is another address, and RemoteAddr must still be the peer.
//
// (The request of an h2c Upgrade is not covered here: it needs the engines'
// h2c-upgrade peer address fix, celeris#1543.)

const wantBridged1545 = "REMOTE<%s> URI<%s> PROTO<%s> HOST<%s> BODY<%s> CL<%d>"

// bridgedHandler1545 answers with what a net/http handler reads off its request.
func bridgedHandler1545(w http.ResponseWriter, r *http.Request) {
	body := ""
	if r.Body == nil {
		body = "nil-body"
	} else {
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		body = string(b)
	}
	_, _ = fmt.Fprintf(w, wantBridged1545, r.RemoteAddr, r.URL.RequestURI(), r.Proto, r.Host, body, r.ContentLength)
}

// h1Req1545 sends one HTTP/1.1 request (Connection: close) and returns the
// client's own local address and the response body.
func h1Req1545(addr, method, target, body, xff string) (local, out string, err error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	local = conn.LocalAddr().String()
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s %s HTTP/1.1\r\nHost: h.example\r\nConnection: close\r\n", method, target)
	if xff != "" {
		fmt.Fprintf(&sb, "X-Forwarded-For: %s\r\n", xff)
	}
	if body != "" {
		fmt.Fprintf(&sb, "Content-Length: %d\r\n", len(body))
	}
	sb.WriteString("\r\n" + body)
	if _, err = conn.Write([]byte(sb.String())); err != nil {
		return local, "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return local, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode != 200 {
		err = fmt.Errorf("status %d: %q", resp.StatusCode, b)
	}
	return local, string(b), err
}

// h2cReq1545 sends one HTTP/2 request with prior knowledge on stream 1 and
// returns the client's own local address and the response body.
func h2cReq1545(addr, method, target, body, xff string) (local, out string, err error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	local = conn.LocalAddr().String()
	if _, err = conn.Write([]byte(http2.ClientPreface)); err != nil {
		return local, "", err
	}
	fr := http2.NewFramer(conn, conn)
	if err = fr.WriteSettings(); err != nil {
		return local, "", err
	}
	var hb bytes.Buffer
	enc := hpack.NewEncoder(&hb)
	fields := [][2]string{{":method", method}, {":scheme", "http"}, {":authority", "h.example"}, {":path", target}}
	if xff != "" {
		fields = append(fields, [2]string{"x-forwarded-for", xff})
	}
	for _, f := range fields {
		if err = enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}); err != nil {
			return local, "", err
		}
	}
	err = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndHeaders: true, EndStream: body == ""})
	if err == nil && body != "" {
		err = fr.WriteData(1, true, []byte(body))
	}
	if err != nil {
		return local, "", err
	}
	var buf bytes.Buffer
	status := ""
	dec := hpack.NewDecoder(4096, func(f hpack.HeaderField) {
		if f.Name == ":status" {
			status = f.Value
		}
	})
	for {
		f, e := fr.ReadFrame()
		if e != nil {
			return local, buf.String(), fmt.Errorf("reading the response: %w (status %q, body %q)", e, status, buf.String())
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = fr.WriteSettingsAck()
			}
		case *http2.HeadersFrame:
			if f.StreamID == 1 {
				_, _ = dec.Write(f.HeaderBlockFragment())
				if f.StreamEnded() {
					return local, buf.String(), statusErr1545(status, buf.String())
				}
			}
		case *http2.DataFrame:
			if f.StreamID == 1 {
				buf.Write(f.Data())
				if f.StreamEnded() {
					return local, buf.String(), statusErr1545(status, buf.String())
				}
			}
		case *http2.RSTStreamFrame:
			return local, buf.String(), fmt.Errorf("stream 1 reset: %v", f.ErrCode)
		case *http2.GoAwayFrame:
			return local, buf.String(), fmt.Errorf("GOAWAY: %v %q", f.ErrCode, f.DebugData())
		}
	}
}

func statusErr1545(status, body string) error {
	if status != "200" {
		return fmt.Errorf("status %q: %q", status, body)
	}
	return nil
}

func TestAdaptSeesThePeerAddressOnEveryEngine1545(t *testing.T) {
	// An io_uring arm that cannot run is a failure under
	// CELERIS_REQUIRE_IOURING_WORKERS=1 and a skip otherwise.
	ringUsable := func(t *testing.T) bool {
		ok, p := keptProbeIOUring(t)
		if !ok && os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
			t.Fatalf("io_uring tier=%s kernel=%s, and CELERIS_REQUIRE_IOURING_WORKERS=1 forbids skipping the io_uring arms", p.IOUringTier, p.KernelVersion)
		}
		return ok
	}
	type route struct {
		path    string
		handler celeris.HandlerFunc
	}
	routes := []route{
		{"/adapt", celeris.Adapt(http.HandlerFunc(bridgedHandler1545))},
		{"/adaptfunc", celeris.AdaptFunc(bridgedHandler1545)},
		{"/wrap", adapters.WrapMiddleware(func(http.Handler) http.Handler { return http.HandlerFunc(bridgedHandler1545) })},
	}
	protos := []struct {
		name  string
		proto string
		do    func(addr, method, target, body, xff string) (string, string, error)
	}{
		{"h1", "HTTP/1.1", h1Req1545},
		{"h2c", "HTTP/2.0", h2cReq1545},
	}

	for _, e := range engines761 {
		for _, async := range []bool{false, true} {
			for _, trusted := range []bool{false, true} {
				name := fmt.Sprintf("%s/async=%v/trusted=%v", e.name, async, trusted)
				t.Run(name, func(t *testing.T) {
					if (e.eng == celeris.IOUring || e.eng == celeris.Adaptive) && !ringUsable(t) {
						t.Skip("io_uring is not usable on this host")
					}
					cfg := celeris.Config{Engine: e.eng, AsyncHandlers: async}
					xff, wantClient := "", "127.0.0.1"
					if trusted {
						cfg.TrustedProxies = []string{"127.0.0.0/8"}
						xff, wantClient = "203.0.113.9", "203.0.113.9"
					}
					s, addr := startPickedPing1104(t, cfg, func(s *celeris.Server) {
						ping1104(s)
						s.GET("/who", func(c *celeris.Context) error {
							return c.String(200, "REMOTE<%s> IP<%s>", c.RemoteAddr(), c.ClientIP())
						})
						for _, r := range routes {
							s.GET(r.path, r.handler)
							s.POST(r.path, r.handler)
						}
					})
					if info := s.EngineInfo(); info == nil || info.Type != e.eng {
						t.Fatalf("the server runs engine %v, want %v", info, e.eng)
					}
					for _, p := range protos {
						// The peer on its own, and the client the config resolves.
						local, out, err := p.do(addr, "GET", "/who", "", xff)
						if err != nil {
							t.Fatalf("%s /who: %v", p.name, err)
						}
						if want := fmt.Sprintf("REMOTE<%s> IP<%s>", local, wantClient); out != want {
							t.Fatalf("%s /who: got %q, want %q (the arm must resolve ClientIP to %s)", p.name, out, want, wantClient)
						}
						for _, r := range routes {
							for _, req := range []struct{ method, body string }{{"GET", ""}, {"POST", "hello"}} {
								local, out, err := p.do(addr, req.method, r.path+"?x=1", req.body, xff)
								if err != nil {
									t.Errorf("%s %s %s: %v", p.name, req.method, r.path, err)
									continue
								}
								want := fmt.Sprintf(wantBridged1545, local, r.path+"?x=1", p.proto, "h.example", req.body, len(req.body))
								if out != want {
									t.Errorf("%s %s %s: the net/http handler saw\n got  %q\n want %q", p.name, req.method, r.path, out, want)
								}
							}
						}
					}
				})
			}
		}
	}
}
