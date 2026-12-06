package celeris_test

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"slices"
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
	a("/mw-204-typed", func(w http.ResponseWriter, _ *http.Request) { typed(w, ""); w.WriteHeader(http.StatusNoContent) })
}

type wireCase struct {
	method, path string
	status       int
	hdr          map[string][]string // lowercase name -> lines; nil means none
	body         string
}

// The Content-Length lines are checked only where an engine always sends the
// same ones: the std engine answers an empty 200 with a chunked body, the
// native engines with "content-length: 0".
var wireCases = []wireCase{
	{"GET", "/cl-fewer", 200, map[string][]string{"content-length": {"2"}, "content-type": {"text/plain"}}, "ok"},
	{"GET", "/cl-more", 200, map[string][]string{"content-length": {"5"}, "content-type": {"text/plain"}}, "hello"},
	{"GET", "/cl-eq", 200, map[string][]string{"content-length": {"5"}, "content-type": {"text/plain"}}, "hello"},
	{"GET", "/cl-notype", 200, map[string][]string{"content-length": {"5"}, "content-type": {"text/plain; charset=utf-8"}}, "hello"},
	{"GET", "/s204", 204, map[string][]string{"content-length": nil, "content-type": {"text/plain"}}, ""},
	{"GET", "/s204b", 204, map[string][]string{"content-length": nil, "content-type": nil}, ""},
	{"GET", "/s304", 304, map[string][]string{"content-length": nil, "etag": {`"x"`}}, ""},
	{"GET", "/stream", 200, map[string][]string{"content-length": {"15"}, "transfer-encoding": nil, "content-type": {"text/plain"}}, "chunkchunkchunk"},
	{"HEAD", "/get", 200, map[string][]string{"content-length": {"5"}, "content-type": {"text/plain"}}, ""},
	{"HEAD", "/cl-fewer", 200, map[string][]string{"content-length": {"2"}, "content-type": {"text/plain"}}, ""},
	{"HEAD", "/cl-more", 200, map[string][]string{"content-length": {"5"}, "content-type": {"text/plain"}}, ""},
	{"GET", "/mw-both", 200, map[string][]string{"content-length": {"2"}, "content-type": {"text/plain"}}, "ok"},
	{"GET", "/mw-only", 200, map[string][]string{"content-length": {"8"}, "content-type": {"text/html"}}, "<b>x</b>"},
	{"GET", "/mw-only-empty", 200, map[string][]string{"content-type": {"text/html"}}, ""},
	{"GET", "/mw-204", 204, map[string][]string{"content-length": nil, "content-type": {"text/html"}}, ""},
	{"GET", "/mw-204-typed", 204, map[string][]string{"content-length": nil, "content-type": {"text/plain"}}, ""},
}

func (w wireCase) name() string { return w.method + " " + w.path }

func checkAdaptWireH1(t *testing.T, addr string) {
	t.Helper()
	for _, w := range wireCases {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(conn, w.method+" "+w.path+" HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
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
		// The std engine frames an empty 200 as a chunked body, so its raw
		// bytes are not the body there; the h2 check reads the body.
		if w.method != "HEAD" && w.path != "/mw-only-empty" && body != w.body {
			t.Errorf("%s: body %q, want %q", w.name(), body, w.body)
		}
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
