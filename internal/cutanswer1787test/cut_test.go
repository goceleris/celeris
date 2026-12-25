package cutanswer1787test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/goceleris/celeris"
)

var errHandler = errors.New("the handler failed")

// cutCase is a handler that fails after its response began and did not Close.
type cutCase struct {
	name string
	// flushed: what was written is on the wire, so the client has the status
	// and "part" before the end it must not get.
	flushed bool
	h       celeris.HandlerFunc
}

func begin(c *celeris.Context, flush bool) *celeris.StreamWriter {
	sw := c.StreamWriter()
	_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}})
	_, _ = sw.Write([]byte("part"))
	if flush {
		_ = sw.Flush()
	}
	return sw
}

// detached detaches, has a goroutine write the response's beginning and call
// done, and returns once it has.
func detached(c *celeris.Context) {
	done := c.Detach()
	sw := c.StreamWriter()
	over := make(chan struct{})
	go func() {
		defer close(over)
		defer done()
		_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}})
		_, _ = sw.Write([]byte("part"))
		_ = sw.Flush()
	}()
	<-over
}

var cutCases = []cutCase{
	{"error", true, func(c *celeris.Context) error { begin(c, true); return errHandler }},
	{"panic", true, func(c *celeris.Context) error { begin(c, true); panic("the handler panicked") }},
	// The handler did not Flush: what it wrote still reaches the client ahead
	// of the cut, on std as on the native engines.
	{"error-unflushed", true, func(c *celeris.Context) error { begin(c, false); return errHandler }},
	{"error-implicit-head", true, func(c *celeris.Context) error {
		sw := c.StreamWriter()
		_, _ = sw.Write([]byte("part"))
		_ = sw.Flush()
		return errHandler
	}},
	{"error-after-1xx-and-write", true, func(c *celeris.Context) error {
		sw := c.StreamWriter()
		_ = sw.WriteHeader(103, nil)
		_, _ = sw.Write([]byte("part"))
		_ = sw.Flush()
		return errHandler
	}},
	{"detached-error", true, func(c *celeris.Context) error { detached(c); return errHandler }},
	{"detached-panic", true, func(c *celeris.Context) error { detached(c); panic("the handler panicked") }},
}

// TestCutResponseIsNotWhole1787: the client of a handler that failed after its
// response began, and did not Close, gets an error, never a whole response.
// HTTP/1.1 ends without the last chunk, HTTP/2 with a reset.
func TestCutResponseIsNotWhole1787(t *testing.T) {
	for _, cl := range cells(t) {
		t.Run(cl.name, func(t *testing.T) {
			addr := startServer(t, cl, func(add func(string, celeris.HandlerFunc), _ *celeris.Server) {
				for _, k := range cutCases {
					add(k.name, k.h)
				}
			})
			for _, proto := range protocols {
				for _, mode := range modes {
					for _, k := range cutCases {
						// A 1xx and then a Write, with no final WriteHeader, is
						// asked of std's HTTP/1.1 only: net/http sends the 200
						// with the Write there, while the native engines answer
						// such a failed request with a whole 500, before and
						// after this change.
						if k.name == "error-after-1xx-and-write" && (proto == "h2c" || cl.engine != celeris.Std) {
							continue
						}
						t.Run(proto+"/"+mode+"/"+k.name, func(t *testing.T) {
							a := fetch(t, proto, "GET", "http://"+addr+"/"+mode+"/"+k.name)
							if a.err == nil {
								t.Fatalf("a cut response was taken for a whole one: status %d, body %q, content-length %d",
									a.resp.StatusCode, a.body, a.resp.ContentLength)
							}
							if !k.flushed {
								return
							}
							if a.resp == nil {
								t.Fatalf("no head although it was flushed: %v", a.err)
							}
							if a.resp.StatusCode != 200 || a.body != "part" {
								t.Errorf("status %d, body %q before the cut, want 200, %q (err %v)", a.resp.StatusCode, a.body, "part", a.err)
							}
						})
					}
				}
			}
		})
	}
}

// wholeCase is a response that must stay whole, although a handler error follows
// it, or nothing is closed.
type wholeCase struct {
	name   string
	status int
	body   string
	h      celeris.HandlerFunc
}

var wholeCases = []wholeCase{
	{"closed", 200, "part", func(c *celeris.Context) error { return begin(c, true).Close() }},
	{"closed-then-error", 200, "part", func(c *celeris.Context) error { _ = begin(c, true).Close(); return errHandler }},
	{"closed-then-panic", 200, "part", func(c *celeris.Context) error { _ = begin(c, false).Close(); panic("after Close") }},
	{"not-closed-no-error", 200, "part", func(c *celeris.Context) error { begin(c, true); return nil }},
	{"whole-then-error", 200, "part", func(c *celeris.Context) error {
		_ = c.String(200, "part")
		return errHandler
	}},
	{"whole-then-writer-then-error", 200, "part", func(c *celeris.Context) error {
		_ = c.String(200, "part")
		_ = c.StreamWriter()
		return errHandler
	}},
	// A StreamWriter taken after the whole response is born closed: what it is
	// given is discarded, and is not a response under way.
	{"whole-then-writer-write-then-error", 200, "part", func(c *celeris.Context) error {
		_ = c.String(200, "part")
		_, _ = c.StreamWriter().Write([]byte("discarded"))
		return errHandler
	}},
	{"whole-then-writer-write-then-panic", 200, "part", func(c *celeris.Context) error {
		_ = c.String(200, "part")
		_, _ = c.StreamWriter().Write([]byte("discarded"))
		panic("after a whole response")
	}},
	{"close-before-head-then-error", 200, "", func(c *celeris.Context) error {
		_ = c.StreamWriter().Close()
		return errHandler
	}},
	{"unused-writer-then-error", 500, "Internal Server Error", func(c *celeris.Context) error {
		_ = c.StreamWriter()
		return errHandler
	}},
}

// TestWholeResponseStaysWhole1787: the other side of the rule. A response that
// was closed, written whole, or never begun is not cut by what follows it.
func TestWholeResponseStaysWhole1787(t *testing.T) {
	for _, cl := range cells(t) {
		t.Run(cl.name, func(t *testing.T) {
			addr := startServer(t, cl, func(add func(string, celeris.HandlerFunc), _ *celeris.Server) {
				for _, k := range wholeCases {
					add(k.name, k.h)
				}
			})
			for _, proto := range protocols {
				for _, mode := range modes {
					for _, k := range wholeCases {
						t.Run(proto+"/"+mode+"/"+k.name, func(t *testing.T) {
							a := fetch(t, proto, "GET", "http://"+addr+"/"+mode+"/"+k.name)
							if a.err != nil {
								t.Fatalf("not whole: %v (body %q)", a.err, a.body)
							}
							if a.resp.StatusCode != k.status || a.body != k.body {
								t.Errorf("status %d, body %q, want %d, %q", a.resp.StatusCode, a.body, k.status, k.body)
							}
							if a.resp.StatusCode == http.StatusOK && a.resp.Header.Get("Trailer") != "" {
								t.Errorf("unexpected trailer: %v", a.resp.Header)
							}
						})
					}
				}
			}
		})
	}
}
