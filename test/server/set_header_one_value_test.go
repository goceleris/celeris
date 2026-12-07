package celeris_test

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// SetHeader and SetHeaderTrust leave exactly one value for the key on the
// wire: AddHeader twice and then a set sends one line (HTTP/1.1) or one field
// (HTTP/2), not the new value and the old second one. setHeaderRoutes is the
// handler side, checkSetHeaderH1 and checkSetHeaderH2 the client side; the
// std engine runs here on every platform and the native engines in
// set_header_one_value_linux_test.go.

func setHeaderRoutes(s *celeris.Server) {
	s.GET("/set", func(c *celeris.Context) error {
		c.AddHeader("x-a", "1")
		c.AddHeader("x-a", "2")
		c.SetHeader("x-a", "3")
		return c.String(http.StatusOK, "ok")
	})
	s.GET("/trust", func(c *celeris.Context) error {
		c.AddHeader("x-a", "1")
		c.AddHeader("x-a", "2")
		c.SetHeaderTrust("x-a", "3")
		return c.String(http.StatusOK, "ok")
	})
	s.GET("/mixed", func(c *celeris.Context) error {
		c.AddHeader("x-a", "1")
		c.AddHeader("x-b", "b")
		c.AddHeader("x-a", "2")
		c.AddHeader("set-cookie", "s=1")
		c.AddHeader("x-a", "3")
		c.AddHeader("set-cookie", "t=2")
		c.SetHeader("X-A", "9")
		return c.String(http.StatusOK, "ok")
	})
}

// wantSetHeader is each route's header fields as the client reads them, by
// lowercase name.
var wantSetHeader = map[string]map[string][]string{
	"/set":   {"x-a": {"3"}},
	"/trust": {"x-a": {"3"}},
	"/mixed": {"x-a": {"9"}, "x-b": {"b"}, "set-cookie": {"s=1", "t=2"}},
}

// checkSetHeaderH1 asks each route over a raw HTTP/1.1 connection and counts
// the header lines, so a second line is seen however a client library would
// fold it.
func checkSetHeaderH1(t *testing.T, addr string) {
	t.Helper()
	for path, want := range wantSetHeader {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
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
			if strings.Join(got[name], ",") != strings.Join(vals, ",") {
				t.Errorf("%s: %s lines = %q, want %q\nraw response head:\n%s", path, name, got[name], vals, head)
			}
		}
	}
}

// checkSetHeaderH2 is checkSetHeaderH1 over HTTP/2 (prior knowledge).
func checkSetHeaderH2(t *testing.T, addr string) {
	t.Helper()
	cl := &http.Client{Timeout: 10 * time.Second, Transport: &http2.Transport{ //nolint:staticcheck // SA1019: x/net's h2c client.
		AllowHTTP: true, //nolint:staticcheck // SA1019: as above.
		DialTLSContext: func(ctx context.Context, network, a string, _ *tls.Config) (net.Conn, error) { //nolint:staticcheck // SA1019: as above.
			var d net.Dialer
			return d.DialContext(ctx, network, a)
		},
	}}
	defer cl.CloseIdleConnections()
	for path, want := range wantSetHeader {
		resp, err := cl.Get("http://" + addr + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.ProtoMajor != 2 {
			t.Fatalf("%s: answered over HTTP/%d, want HTTP/2", path, resp.ProtoMajor)
		}
		for name, vals := range want {
			if got := resp.Header.Values(name); strings.Join(got, ",") != strings.Join(vals, ",") {
				t.Errorf("%s: %s = %q, want %q", path, name, got, vals)
			}
		}
	}
}

func TestSetHeaderLeavesOneValueOnTheStdEngine(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	s := celeris.New(celeris.Config{Engine: celeris.Std, Addr: addr})
	setHeaderRoutes(s)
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
	t.Run("h1", func(t *testing.T) { checkSetHeaderH1(t, addr) })
	t.Run("h2", func(t *testing.T) { checkSetHeaderH2(t, addr) })
}
