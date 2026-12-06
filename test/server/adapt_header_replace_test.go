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
	"github.com/goceleris/celeris/middleware/cors"
)

// A header an adapted net/http handler sets replaces the one a celeris
// middleware set earlier, on the wire: the CORS middleware sets
// Access-Control-Allow-Origin and the handler sets it again, and the response
// carries one line (a browser refuses a response with two). Set-Cookie, Vary
// and the like are appended. adaptHdrRoutes is the server side, checkAdaptHdrH1
// and checkAdaptHdrH2 the client side; the std engine runs here on every
// platform and the native engines in adapt_header_replace_linux_test.go.

const adaptHdrOrigin = "https://a.example"

func adaptHdrRoutes(s *celeris.Server) {
	s.Use(cors.New(cors.Config{AllowOrigins: []string{adaptHdrOrigin}}))
	s.Use(func(c *celeris.Context) error {
		c.AddHeader("set-cookie", "sid=1; Path=/")
		c.AddHeader("x-mw", "m")
		return c.Next()
	})
	s.GET("/cors", celeris.AdaptFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://b.example")
		w.Header().Set("X-Mw", "h")
		_, _ = w.Write([]byte("ok"))
	}))
	s.GET("/cookie", celeris.Adapt(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "pref", Value: "dark", Path: "/"})
	})))
	s.GET("/vary", celeris.AdaptFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		w.Header().Add("Vary", "Accept-Language")
	}))
	s.GET("/empty", celeris.AdaptFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	s.GET("/none", celeris.AdaptFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
}

// wantAdaptHdr is each route's header lines, by lowercase name, in wire order.
var wantAdaptHdr = map[string]map[string][]string{
	"/cors": {
		"access-control-allow-origin": {"https://b.example"},
		"x-mw":                        {"h"},
		"set-cookie":                  {"sid=1; Path=/"},
		"vary":                        {"Origin"},
	},
	"/cookie": {
		"access-control-allow-origin": {adaptHdrOrigin},
		"set-cookie":                  {"sid=1; Path=/", "pref=dark; Path=/"},
		"x-mw":                        {"m"},
	},
	"/vary": {
		"vary":                        {"Origin", "Accept-Encoding", "Accept-Language"},
		"access-control-allow-origin": {adaptHdrOrigin},
	},
	"/none": {
		"access-control-allow-origin": {adaptHdrOrigin},
		"set-cookie":                  {"sid=1; Path=/"},
		"x-mw":                        {"m"},
		"vary":                        {"Origin"},
		"content-type":                {"text/plain; charset=utf-8"},
		"content-length":              {"2"},
	},
	// No body and no Content-Type: no Content-Type line, not an empty one.
	"/empty": {
		"access-control-allow-origin": {adaptHdrOrigin},
		"content-type":                nil,
	},
}

// checkAdaptHdrH1 asks each route over a raw HTTP/1.1 connection and counts
// the header lines, so a second line is seen however a client library would
// fold it.
func checkAdaptHdrH1(t *testing.T, addr string) {
	t.Helper()
	for path, want := range wantAdaptHdr {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\nOrigin: "+adaptHdrOrigin+"\r\nConnection: close\r\n\r\n")
		raw, _ := io.ReadAll(conn)
		_ = conn.Close()
		head, _, _ := strings.Cut(string(raw), "\r\n\r\n")
		got := map[string][]string{}
		for _, line := range strings.Split(head, "\r\n")[1:] {
			name, val, ok := strings.Cut(line, ":")
			if !ok {
				t.Errorf("%s: header line without a colon: %q", path, line)
				continue
			}
			name = strings.ToLower(name)
			got[name] = append(got[name], strings.TrimSpace(val))
		}
		for name, vals := range want {
			if !slices.Equal(got[name], vals) {
				t.Errorf("%s: %s lines = %q, want %q\nraw response head:\n%s", path, name, got[name], vals, head)
			}
		}
	}
}

// checkAdaptHdrH2 is checkAdaptHdrH1 over HTTP/2 (prior knowledge).
func checkAdaptHdrH2(t *testing.T, addr string) {
	t.Helper()
	cl := &http.Client{Timeout: 10 * time.Second, Transport: &http2.Transport{ //nolint:staticcheck // SA1019: x/net's h2c client.
		AllowHTTP: true, //nolint:staticcheck // SA1019: as above.
		DialTLSContext: func(ctx context.Context, network, a string, _ *tls.Config) (net.Conn, error) { //nolint:staticcheck // SA1019: as above.
			var d net.Dialer
			return d.DialContext(ctx, network, a)
		},
	}}
	defer cl.CloseIdleConnections()
	for path, want := range wantAdaptHdr {
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", adaptHdrOrigin)
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.ProtoMajor != 2 {
			t.Fatalf("%s: answered over HTTP/%d, want HTTP/2", path, resp.ProtoMajor)
		}
		for name, vals := range want {
			if got := resp.Header.Values(name); !slices.Equal(got, vals) {
				t.Errorf("%s: %s = %q, want %q", path, name, got, vals)
			}
		}
	}
}

// startAdaptStd starts a std-engine server with the routes setup adds and
// returns its address; the server is shut down with the test.
func startAdaptStd(t *testing.T, setup func(*celeris.Server)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	s := celeris.New(celeris.Config{Engine: celeris.Std, Addr: addr})
	setup(s)
	s.GET("/ping", func(c *celeris.Context) error { return c.String(http.StatusOK, "ok") })
	done := make(chan error, 1)
	go func() { done <- s.StartWithListener(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Errorf("Start did not return within 15s of Shutdown")
		}
	})
	for deadline := time.Now().Add(10 * time.Second); ; {
		resp, err := http.Get("http://" + addr + "/ping")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Start returned before the server was ready: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("server not ready: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return addr
}

func TestAdaptHeaderReplacesOnTheStdEngine(t *testing.T) {
	addr := startAdaptStd(t, adaptHdrRoutes)
	t.Run("h1", func(t *testing.T) { checkAdaptHdrH1(t, addr) })
	t.Run("h2", func(t *testing.T) { checkAdaptHdrH2(t, addr) })
}
