package implicithead1770test

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// celeris#1770: a detached response sends the response headers that were set
// before Detach, from a copy taken there. A header the handler or a middleware
// sets on the Context later, on a new name or over a name already set, does not
// reach it. Run with -race: before the copy, the stream's goroutine read the
// live headers while the handler's goroutine could still write them.

// client1770 is a client of its own connection, over HTTP/1.1 or h2c.
func client1770(proto string) (*http.Client, func()) {
	var rt http.RoundTripper
	var closeIdle func()
	if proto == "h2" {
		tr := &http2.Transport{AllowHTTP: true, DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}}
		rt, closeIdle = tr, tr.CloseIdleConnections
	} else {
		tr := &http.Transport{DisableKeepAlives: true}
		rt, closeIdle = tr, tr.CloseIdleConnections
	}
	return &http.Client{Transport: rt, Timeout: 5 * time.Second}, closeIdle
}

// getCopy1770 sends GET over HTTP/1.1 or h2c and returns the response header.
func getCopy1770(t *testing.T, proto, url string) http.Header {
	t.Helper()
	client, closeIdle := client1770(proto)
	defer closeIdle()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s over %s: %v", url, proto, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("body of %s over %s: %v", url, proto, err)
	}
	return resp.Header
}

// copyHandler1770 sets x-set, detaches, sets x-set again and x-late on the
// handler's goroutine, and then writes the head in the way the kind names from a
// goroutine it waits for (so that the cells run on std and HTTP/2 too).
func copyHandler1770(c *celeris.Context) error {
	kind := c.Param("kind")
	c.SetHeader("x-set", "before")
	done := c.Detach()
	c.SetHeader("x-set", "after")
	c.SetHeader("x-late", "1")
	sw := c.StreamWriter()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer done()
		switch kind {
		case "writeheader":
			_ = sw.WriteHeader(200, nil)
			_, _ = sw.Write([]byte("hello"))
			_ = sw.Close()
		case "implicit":
			_, _ = sw.Write([]byte("hello"))
			_ = sw.Close()
		case "flush":
			_ = sw.Flush()
			_ = sw.Close()
		case "close-first":
			_ = sw.Close()
		case "done-first":
		}
	}()
	<-finished
	return nil
}

// liveHandler1770 writes the head before Detach: it sends the live headers, the
// one set after the writer was taken included.
func liveHandler1770(c *celeris.Context) error {
	sw := c.StreamWriter()
	c.SetHeader("x-set", "before")
	if err := sw.WriteHeader(200, nil); err != nil {
		return err
	}
	done := c.Detach()
	defer done()
	_, err := sw.Write([]byte("hello"))
	if err != nil {
		return err
	}
	return sw.Close()
}

func TestDetachedHeadSendsHeadersSetBeforeDetach1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				s.GET("/copy/:kind", copyHandler1770).Async()
				s.GET("/live", liveHandler1770).Async()
			})
			for _, proto := range []string{"h1", "h2"} {
				for _, kind := range []string{"writeheader", "implicit", "flush", "close-first", "done-first"} {
					t.Run(proto+"/"+kind, func(t *testing.T) {
						h := getCopy1770(t, proto, "http://"+srv.addr+"/copy/"+kind)
						got := h.Get("x-set")
						// A writer that sent nothing before its Close or done is
						// answered at the handler's return by net/http and the
						// HTTP/2 processor, with none of the Context's headers;
						// native HTTP/1 answers with those set before Detach.
						if (kind == "close-first" || kind == "done-first") && (proto == "h2" || !srv.native()) {
							if got != "" {
								t.Errorf("x-set = %q, want none", got)
							}
						} else if got != "before" {
							t.Errorf("x-set = %q, want %q: %v", got, "before", h)
						}
						if v := h.Get("x-late"); v != "" {
							t.Errorf("x-late = %q, set after Detach, is on the wire", v)
						}
					})
				}
				t.Run(proto+"/before-detach", func(t *testing.T) {
					h := getCopy1770(t, proto, "http://"+srv.addr+"/live")
					if got := h.Get("x-set"); got != "before" {
						t.Errorf("x-set = %q, want %q: %v", got, "before", h)
					}
				})
			}
		})
	}
}

// TestMiddlewareHeaderAfterNext1770: a middleware sets headers after Next while
// a detached stream writes its head late, on the goroutine that ran the chain
// (an inline route: the engine's loop) and on a dispatch goroutine. Native
// HTTP/1 only: the other writers refuse a write after the handler's return.
func TestMiddlewareHeaderAfterNext1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		if cell.engine == celeris.Std {
			continue
		}
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				s.Use(func(c *celeris.Context) error {
					c.SetHeader("x-set", "before")
					err := c.Next()
					c.SetHeader("x-late", "1")
					c.SetHeader("x-set", "after")
					return err
				})
				h := func(c *celeris.Context) error {
					done := c.Detach()
					sw := c.StreamWriter()
					go func() {
						defer done()
						// Late, with nothing that orders this goroutine after the
						// middleware's writes, which -race would then not see.
						time.Sleep(100 * time.Millisecond)
						_ = sw.WriteHeader(200, nil)
						_, _ = sw.Write([]byte("hello"))
						_ = sw.Close()
					}()
					return nil
				}
				s.GET("/inline", h)
				s.GET("/pool", h).Async()
			})
			for _, path := range []string{"/inline", "/pool"} {
				t.Run(path[1:], func(t *testing.T) {
					h := getCopy1770(t, "h1", "http://"+srv.addr+path)
					if got := h.Get("x-set"); got != "before" {
						t.Errorf("x-set = %q, want %q: %v", got, "before", h)
					}
					if v := h.Get("x-late"); v != "" {
						t.Errorf("x-late = %q, set after Next, is on the wire", v)
					}
				})
			}
		})
	}
}

// TestDeferredCloseAfterDone1770 is meant for -race: `defer sw.Close(); defer
// done()` on a goroutine that outlives the handler, so that the Close runs
// beside the completion done starts. The response is ended once.
func TestDeferredCloseAfterDone1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		if cell.engine == celeris.Std {
			continue
		}
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				s.GET("/d", func(c *celeris.Context) error {
					done := c.Detach()
					sw := c.StreamWriter()
					go func() {
						defer func() { _ = sw.Close() }()
						defer done()
						_, _ = sw.Write([]byte("hello"))
					}()
					return nil
				}).Async()
			})
			for i := range 40 {
				c := dialH1(t, srv.addr)
				c.send("/d")
				r := c.readResponse(false)
				if r.err != nil || string(r.body) != "hello" {
					t.Fatalf("request %d: body %q, %v", i, r.body, r.err)
				}
				// Nothing follows the response: the server leaves the
				// connection open (celeris#1768), so the read times out.
				_ = c.conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
				if b, err := c.br.ReadByte(); err == nil {
					rest, _ := c.br.Peek(c.br.Buffered())
					t.Fatalf("request %d: bytes follow the response: %q%q", i, b, rest)
				}
				_ = c.conn.Close()
			}
		})
	}
}
