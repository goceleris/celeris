package celeris_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// What an adapted net/http handler's Content-Length and Content-Type put on
// the wire, read from the raw HTTP/1.1 response and from an h2c client: one
// Content-Length (the length of the body the engine sends, not the handler's
// figure) and one Content-Type, on every engine. adaptWireRoutes is the server
// side; the std engine runs here on every platform and the native engines in
// adapt_wire_linux_test.go.

func adaptWireRoutes(s *celeris.Server) {
	s.Use(func(c *celeris.Context) error {
		if strings.HasPrefix(c.Path(), "/mw") {
			c.AddHeader("content-type", "text/html")
		}
		return c.Next()
	})
	a := func(p string, f http.HandlerFunc) { s.GET(p, celeris.AdaptFunc(f)) }
	typed := func(w http.ResponseWriter, cl string) {
		w.Header().Set("Content-Type", "text/plain")
		if cl != "" {
			w.Header().Set("Content-Length", cl)
		}
	}
	a("/cl-fewer", func(w http.ResponseWriter, _ *http.Request) { typed(w, "100"); _, _ = w.Write([]byte("ok")) })
	a("/cl-more", func(w http.ResponseWriter, _ *http.Request) { typed(w, "1"); _, _ = w.Write([]byte("hello")) })
	a("/cl-eq", func(w http.ResponseWriter, _ *http.Request) { typed(w, "5"); _, _ = w.Write([]byte("hello")) })
	a("/cl-notype", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "5")
		_, _ = w.Write([]byte("hello"))
	})
	a("/s204", func(w http.ResponseWriter, _ *http.Request) { typed(w, "5"); w.WriteHeader(http.StatusNoContent) })
	a("/s204b", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	a("/s304", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "5")
		w.Header().Set("Etag", `"x"`)
		w.WriteHeader(http.StatusNotModified)
	})
	a("/stream", func(w http.ResponseWriter, _ *http.Request) {
		typed(w, "")
		for range 3 {
			_, _ = w.Write([]byte("chunk"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	})
	a("/get", func(w http.ResponseWriter, _ *http.Request) { typed(w, ""); _, _ = w.Write([]byte("hello")) })
	a("/mw-both", func(w http.ResponseWriter, _ *http.Request) { typed(w, ""); _, _ = w.Write([]byte("ok")) })
	a("/mw-only", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<b>x</b>")) })
	a("/mw-only-empty", func(w http.ResponseWriter, _ *http.Request) {})
	a("/mw-204", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// http.ServeContent answers HEAD with the size and no body, and a Range
	// request with a 206 and its own Content-Range.
	content := content100
	a("/sc", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f.txt", time.Time{}, bytes.NewReader([]byte(content)))
	})
	a("/early", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "7")
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write([]byte("seven!!"))
	})
	a("/empty200", func(_ http.ResponseWriter, _ *http.Request) {})
	a("/empty404", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	// A handler that declares a length and then answers a status that carries
	// none: GET and HEAD send no length.
	for _, code := range []int{http.StatusNoContent, http.StatusNotModified} {
		a("/h"+strconv.Itoa(code), func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(code)
		})
	}
	a("/te", func(w http.ResponseWriter, _ *http.Request) {
		typed(w, "")
		w.Header().Set("Transfer-Encoding", "chunked")
		_, _ = w.Write([]byte("hello"))
	})
	a("/mw-204-typed", func(w http.ResponseWriter, _ *http.Request) { typed(w, ""); w.WriteHeader(http.StatusNoContent) })
}

type wireCase struct {
	method, path string
	reqHdr       map[string]string
	status       int
	hdr          map[string][]string // lowercase name -> lines; nil means none
	body         string
}

const content100 = "0123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789"

// wireCases: an empty answer says "content-length: 0" on every engine, over
// HTTP/1.1 and HTTP/2 (the std engine would frame it as chunked without it).
var wireCases = []wireCase{
	{method: "GET", path: "/cl-fewer", status: 200, hdr: map[string][]string{"content-length": {"2"}, "content-type": {"text/plain"}}, body: "ok"},
	{method: "GET", path: "/cl-more", status: 200, hdr: map[string][]string{"content-length": {"5"}, "content-type": {"text/plain"}}, body: "hello"},
	{method: "GET", path: "/cl-eq", status: 200, hdr: map[string][]string{"content-length": {"5"}, "content-type": {"text/plain"}}, body: "hello"},
	{method: "GET", path: "/cl-notype", status: 200, hdr: map[string][]string{"content-length": {"5"}, "content-type": {"text/plain; charset=utf-8"}}, body: "hello"},
	{method: "GET", path: "/s204", status: 204, hdr: map[string][]string{"content-length": nil, "content-type": {"text/plain"}}, body: ""},
	{method: "GET", path: "/s204b", status: 204, hdr: map[string][]string{"content-length": nil, "content-type": nil}, body: ""},
	{method: "GET", path: "/s304", status: 304, hdr: map[string][]string{"content-length": nil, "etag": {`"x"`}}, body: ""},
	{method: "GET", path: "/stream", status: 200, hdr: map[string][]string{"content-length": {"15"}, "transfer-encoding": nil, "content-type": {"text/plain"}}, body: "chunkchunkchunk"},
	{method: "HEAD", path: "/get", status: 200, hdr: map[string][]string{"content-length": {"5"}, "content-type": {"text/plain"}}, body: ""},
	{method: "HEAD", path: "/cl-fewer", status: 200, hdr: map[string][]string{"content-length": {"2"}, "content-type": {"text/plain"}}, body: ""},
	{method: "HEAD", path: "/cl-more", status: 200, hdr: map[string][]string{"content-length": {"5"}, "content-type": {"text/plain"}}, body: ""},
	{method: "GET", path: "/mw-both", status: 200, hdr: map[string][]string{"content-length": {"2"}, "content-type": {"text/plain"}}, body: "ok"},
	{method: "GET", path: "/mw-only", status: 200, hdr: map[string][]string{"content-length": {"8"}, "content-type": {"text/html"}}, body: "<b>x</b>"},
	{method: "GET", path: "/mw-only-empty", status: 200, hdr: map[string][]string{"content-type": {"text/html"}, "content-length": {"0"}, "transfer-encoding": nil}},
	{method: "GET", path: "/mw-204", status: 204, hdr: map[string][]string{"content-length": nil, "content-type": {"text/html"}}, body: ""},
	{method: "GET", path: "/mw-204-typed", status: 204, hdr: map[string][]string{"content-length": nil, "content-type": {"text/plain"}}, body: ""},
	// http.ServeContent and a handler that returns early on HEAD: the size GET
	// would send, no body; and the same through GET.
	{method: "HEAD", path: "/sc", status: 200, hdr: map[string][]string{"content-length": {"100"}, "content-type": {"text/plain; charset=utf-8"}}},
	{method: "HEAD", path: "/sc", reqHdr: map[string]string{"Range": "bytes=10-19"}, status: 206, hdr: map[string][]string{"content-length": {"10"}, "content-range": {"bytes 10-19/100"}}},
	{method: "GET", path: "/sc", status: 200, hdr: map[string][]string{"content-length": {"100"}}, body: content100},
	{method: "GET", path: "/sc", reqHdr: map[string]string{"Range": "bytes=10-19"}, status: 206, hdr: map[string][]string{"content-length": {"10"}, "content-range": {"bytes 10-19/100"}}, body: "0123456789"},
	{method: "HEAD", path: "/early", status: 200, hdr: map[string][]string{"content-length": {"7"}, "content-type": {"text/plain"}}},
	{method: "GET", path: "/early", status: 200, hdr: map[string][]string{"content-length": {"7"}}, body: "seven!!"},
	// An empty answer says content-length: 0 over HTTP/1.1 and HTTP/2 (the std
	// engine would frame it as chunked otherwise); a handler's Transfer-Encoding
	// is not copied.
	{method: "GET", path: "/empty200", status: 200, hdr: map[string][]string{"content-type": nil, "content-length": {"0"}, "transfer-encoding": nil}},
	{method: "GET", path: "/empty404", status: 404, hdr: map[string][]string{"content-type": nil, "content-length": {"0"}, "transfer-encoding": nil}},
	// A declared length is ignored on 204 and 304, for GET and for HEAD (205 and
	// 101 are covered by the unit test: the engines frame an empty 205 themselves).
	{method: "GET", path: "/h204", status: 204, hdr: map[string][]string{"content-length": nil}},
	{method: "HEAD", path: "/h204", status: 204, hdr: map[string][]string{"content-length": nil}},
	{method: "GET", path: "/h304", status: 304, hdr: map[string][]string{"content-length": nil}},
	{method: "HEAD", path: "/h304", status: 304, hdr: map[string][]string{"content-length": nil}},
	{method: "GET", path: "/te", status: 200, hdr: map[string][]string{"content-length": {"5"}, "transfer-encoding": nil}, body: "hello"},
}

func (w wireCase) name() string {
	if r := w.reqHdr["Range"]; r != "" {
		return w.method + " " + w.path + " " + r
	}
	return w.method + " " + w.path
}

func checkAdaptWireH1(t *testing.T, addr string) {
	t.Helper()
	for _, w := range wireCases {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		extra := ""
		for k, v := range w.reqHdr {
			extra += k + ": " + v + "\r\n"
		}
		_, _ = io.WriteString(conn, w.method+" "+w.path+" HTTP/1.1\r\nHost: x\r\n"+extra+"Connection: close\r\n\r\n")
		raw, _ := io.ReadAll(conn)
		_ = conn.Close()
		head, body, _ := strings.Cut(string(raw), "\r\n\r\n")
		lines := strings.Split(head, "\r\n")
		if !strings.Contains(lines[0], " "+http.StatusText(w.status)) {
			t.Errorf("%s: status line %q, want %d", w.name(), lines[0], w.status)
		}
		got := map[string][]string{}
		for _, l := range lines[1:] {
			name, val, _ := strings.Cut(l, ":")
			name = strings.ToLower(name)
			got[name] = append(got[name], strings.TrimSpace(val))
		}
		for name, want := range w.hdr {
			if !slices.Equal(got[name], want) {
				t.Errorf("%s: %s lines = %q, want %q\nraw head:\n%s", w.name(), name, got[name], want, head)
			}
		}
		if w.method != "HEAD" && body != w.body {
			t.Errorf("%s: body %q, want %q", w.name(), body, w.body)
		}
		checkAdaptWireKeepAlive(t, addr, w)
	}
}

// checkAdaptWireKeepAlive sends the case's request on a keep-alive connection
// followed by GET /ping on the same one, and reads both answers with
// net/http's client parser: a body or length that does not match its framing
// would show as a parse error or as a garbled second answer (the other checks
// close the connection after the answer, which hides that).
func checkAdaptWireKeepAlive(t *testing.T, addr string, w wireCase) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	extra := ""
	for k, v := range w.reqHdr {
		extra += k + ": " + v + "\r\n"
	}
	_, _ = io.WriteString(conn, w.method+" "+w.path+" HTTP/1.1\r\nHost: x\r\n"+extra+"\r\n"+
		"GET /ping HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	br := bufio.NewReader(conn)
	req, _ := http.NewRequest(w.method, "http://x"+w.path, nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Errorf("%s: keep-alive: first answer: %v", w.name(), err)
		return
	}
	first, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != w.status || (w.method != "HEAD" && string(first) != w.body) {
		t.Errorf("%s: keep-alive: first answer %d %q, want %d %q", w.name(), resp.StatusCode, first, w.status, w.body)
	}
	ping, _ := http.NewRequest(http.MethodGet, "http://x/ping", nil)
	resp, err = http.ReadResponse(br, ping)
	if err != nil {
		t.Errorf("%s: keep-alive: the next answer on the connection: %v", w.name(), err)
		return
	}
	second, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(second) != "ok" {
		t.Errorf("%s: keep-alive: next answer %d %q, want 200 \"ok\"", w.name(), resp.StatusCode, second)
	}
}

func checkAdaptWireH2(t *testing.T, addr string) {
	t.Helper()
	cl := &http.Client{Timeout: 10 * time.Second, Transport: &http2.Transport{ //nolint:staticcheck // SA1019: x/net's h2c client.
		AllowHTTP: true, //nolint:staticcheck // SA1019: as above.
		DialTLSContext: func(ctx context.Context, network, a string, _ *tls.Config) (net.Conn, error) { //nolint:staticcheck // SA1019: as above.
			var d net.Dialer
			return d.DialContext(ctx, network, a)
		},
	}}
	defer cl.CloseIdleConnections()
	for _, w := range wireCases {
		req, err := http.NewRequest(w.method, "http://"+addr+w.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range w.reqHdr {
			req.Header.Set(k, v)
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", w.name(), err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.ProtoMajor != 2 || resp.StatusCode != w.status {
			t.Errorf("%s: HTTP/%d status %d, want HTTP/2 %d", w.name(), resp.ProtoMajor, resp.StatusCode, w.status)
		}
		for name, want := range w.hdr {
			if got := resp.Header.Values(name); !slices.Equal(got, want) {
				t.Errorf("%s: %s = %q, want %q", w.name(), name, got, want)
			}
		}
		if string(body) != w.body {
			t.Errorf("%s: body %q, want %q", w.name(), body, w.body)
		}
	}
}

func TestAdaptContentLengthAndTypeOnTheStdEngine(t *testing.T) {
	addr := startAdaptStd(t, adaptWireRoutes)
	t.Run("h1", func(t *testing.T) { checkAdaptWireH1(t, addr) })
	t.Run("h2", func(t *testing.T) { checkAdaptWireH2(t, addr) })
}
