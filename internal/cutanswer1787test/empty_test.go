package cutanswer1787test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

func setAnswerHeaders(c *celeris.Context) {
	c.SetHeader("x-set", "v")
	c.SetCookie(&celeris.Cookie{Name: "sid", Value: "abc"})
}

// emptyCase is a handler that sends nothing.
type emptyCase struct {
	name string
	// after: the handler also sets x-after once it has detached.
	after bool
	// nativeH1 reports whether epoll, io_uring and adaptive answer this case
	// over HTTP/1.1 at all: a detached request that takes no StreamWriter is
	// taken to answer for itself there.
	nativeH1 bool
	h        celeris.HandlerFunc
}

var emptyCases = []emptyCase{
	{name: "nil", nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		return nil
	}},
	{name: "declared-length", nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		c.SetHeader("content-length", "10")
		return nil
	}},
	{name: "unused-writer", nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		_ = c.StreamWriter()
		return nil
	}},
	{name: "close-before-head", nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		return c.StreamWriter().Close()
	}},
	{name: "detached-done", after: true, nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		done := c.Detach()
		_ = c.StreamWriter()
		c.SetHeader("x-after", "v2")
		done()
		return nil
	}},
	{name: "detached-goroutine-done", after: true, nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		done := c.Detach()
		_ = c.StreamWriter()
		over := make(chan struct{})
		go func() {
			defer close(over)
			c.SetHeader("x-after", "v2")
			done()
		}()
		<-over
		return nil
	}},
	{name: "detached-no-writer", h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		done := c.Detach()
		done()
		return nil
	}},
}

// checkEmpty asserts the empty 200 with the handler's headers, one of each.
func checkEmpty(t *testing.T, a answer, method, length string, after bool) {
	t.Helper()
	if a.err != nil {
		t.Fatalf("not a whole response: %v", a.err)
	}
	h := a.resp.Header
	if a.resp.StatusCode != 200 || a.body != "" {
		t.Errorf("status %d, body %q, want an empty 200", a.resp.StatusCode, a.body)
	}
	if got := h.Values("X-Set"); len(got) != 1 || got[0] != "v" {
		t.Errorf("x-set = %q, want one %q (headers %v)", got, "v", h)
	}
	if got := h.Values("Set-Cookie"); len(got) != 1 || !strings.HasPrefix(got[0], "sid=abc") {
		t.Errorf("set-cookie = %q, want one sid=abc (headers %v)", got, h)
	}
	if after && h.Get("X-After") != "v2" {
		t.Errorf("x-after = %q, want %q (headers %v)", h.Get("X-After"), "v2", h)
	}
	if got := fmt.Sprint(a.resp.ContentLength); got != length {
		t.Errorf("%s: content-length %s, want %s (headers %v)", method, got, length, h)
	}
}

// preCases are pre-middlewares that stop the request and send nothing.
var preCases = []struct {
	name string
	h    celeris.HandlerFunc
}{
	{"pre-abort", func(c *celeris.Context) error {
		setAnswerHeaders(c)
		c.Abort()
		return nil
	}},
	{"pre-abort-unused-writer", func(c *celeris.Context) error {
		setAnswerHeaders(c)
		_ = c.StreamWriter()
		c.Abort()
		return nil
	}},
	{"pre-abort-close-before-head", func(c *celeris.Context) error {
		setAnswerHeaders(c)
		c.Abort()
		return c.StreamWriter().Close()
	}},
}

// stopBefore installs preCases as one pre-middleware: a path that ends in a
// case's name is that case.
func stopBefore(s *celeris.Server) {
	s.Pre(func(c *celeris.Context) error {
		for _, p := range preCases {
			if strings.HasSuffix(c.Path(), "/"+p.name) {
				return p.h(c)
			}
		}
		if strings.HasSuffix(c.Path(), "/pre-answered") {
			c.Abort()
			return c.String(200, "answered")
		}
		return nil
	})
}

// TestEmptyAnswerCarriesHeaders1788: the empty 200 of a handler that sends
// nothing, and of a pre-middleware that stops the request and sends nothing,
// carries the headers and cookies set, on every engine and protocol.
func TestEmptyAnswerCarriesHeaders1788(t *testing.T) {
	for _, cl := range cells(t) {
		t.Run(cl.name, func(t *testing.T) {
			addr := startServer(t, cl, func(add func(string, celeris.HandlerFunc), s *celeris.Server) {
				for _, k := range emptyCases {
					add(k.name, k.h)
				}
				stopBefore(s)
				for _, p := range preCases {
					add(p.name, func(c *celeris.Context) error { return nil })
				}
				add("pre-answered", func(c *celeris.Context) error { return nil })
				add("next", func(c *celeris.Context) error { return c.String(200, "NEXT") })
			})
			for _, proto := range protocols {
				native1 := cl.engine != celeris.Std && proto == "h1"
				for _, mode := range modes {
					for _, k := range emptyCases {
						if native1 && !k.nativeH1 {
							continue
						}
						for _, method := range []string{"GET", "HEAD"} {
							t.Run(proto+"/"+mode+"/"+k.name+"/"+method, func(t *testing.T) {
								length := "0"
								if method == "HEAD" && k.name == "declared-length" {
									length = "10"
								}
								a := fetch(t, proto, method, "http://"+addr+"/"+mode+"/"+k.name)
								checkEmpty(t, a, method, length, k.after)
							})
						}
					}
					for _, p := range preCases {
						for _, method := range []string{"GET", "HEAD"} {
							t.Run(proto+"/"+mode+"/"+p.name+"/"+method, func(t *testing.T) {
								checkEmpty(t, fetch(t, proto, method, "http://"+addr+"/"+mode+"/"+p.name), method, "0", false)
							})
						}
					}
					t.Run(proto+"/"+mode+"/pre-answered/GET", func(t *testing.T) {
						a := fetch(t, proto, "GET", "http://"+addr+"/"+mode+"/pre-answered")
						if a.err != nil || a.resp.StatusCode != 200 || a.body != "answered" {
							t.Errorf("a pre-middleware's own answer: %+v", a)
						}
					})
					if proto == "h1" {
						// One answer each: the response behind it on the
						// connection is the next request's.
						names := []string{"nil", "pre-answered"}
						for _, p := range preCases {
							names = append(names, p.name)
						}
						for _, name := range names {
							t.Run(proto+"/"+mode+"/"+name+"/pipelined", func(t *testing.T) {
								pipelined(t, addr, "/"+mode+"/"+name, "/"+mode+"/next")
							})
						}
					}
				}
			}
		})
	}
}

// pipelined sends first and then next on one connection, and reads two
// responses: the second must be next's own.
func pipelined(t *testing.T, addr, first, next string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\n\r\nGET %s HTTP/1.1\r\nHost: x\r\n\r\n", first, next); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	var bodies [2]string
	for i := range bodies {
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("response %d: %v", i+1, err)
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("response %d: status %d, %v", i+1, resp.StatusCode, err)
		}
		bodies[i] = string(b)
	}
	if bodies[1] != "NEXT" {
		t.Errorf("the second response is not the next request's: bodies %q", bodies)
	}
}

// TestEmptyAnswerDetachedGoroutineStillRunning1788: std and HTTP/2 end a
// detached request at its handler's return, while its goroutine may still hold
// the writer. With nothing sent, the client gets the empty 200 with the
// handler's headers, and a later write of the goroutine is refused. In the racing
// cell the goroutine writes as the handler returns: whichever wins, a head that
// reaches the client is one head, with the handler's headers. On std the request
// may also be lost there, as before this change: a write net/http is inside at
// the handler's return is cut (detachedWriter.markOver). (Native HTTP/1 leaves
// the response to the goroutine, and is not asked.)
func TestEmptyAnswerDetachedGoroutineStillRunning1788(t *testing.T) {
	for _, cl := range cells(t) {
		t.Run(cl.name, func(t *testing.T) {
			release := make(chan struct{})
			late := make(chan error, 8)
			addr := startServer(t, cl, func(add func(string, celeris.HandlerFunc), _ *celeris.Server) {
				add("alive", func(c *celeris.Context) error {
					setAnswerHeaders(c)
					done := c.Detach()
					sw := c.StreamWriter()
					go func() {
						<-release
						_, err := sw.Write([]byte("late"))
						late <- err
						done()
					}()
					return nil
				})
				add("racing", func(c *celeris.Context) error {
					setAnswerHeaders(c)
					done := c.Detach()
					sw := c.StreamWriter()
					go func() {
						defer done()
						if sw.WriteHeader(200, nil) == nil {
							_, _ = sw.Write([]byte("late"))
							_ = sw.Flush()
						}
					}()
					return nil
				})
			})
			for _, proto := range protocols {
				if cl.engine != celeris.Std && proto == "h1" {
					continue
				}
				for _, mode := range modes {
					t.Run(proto+"/"+mode+"/alive", func(t *testing.T) {
						checkEmpty(t, fetch(t, proto, "GET", "http://"+addr+"/"+mode+"/alive"), "GET", "0", false)
						select {
						case release <- struct{}{}:
						case <-time.After(10 * time.Second):
							t.Fatal("the handler's goroutine is not waiting")
						}
						select {
						case err := <-late:
							if err == nil {
								t.Error("a Write after the handler returned was not refused")
							}
						case <-time.After(10 * time.Second):
							t.Fatal("the late Write did not return")
						}
					})
					t.Run(proto+"/"+mode+"/racing", func(t *testing.T) {
						for range 50 {
							a := fetch(t, proto, "GET", "http://"+addr+"/"+mode+"/racing")
							if a.resp == nil && a.err != nil && cl.engine == celeris.Std {
								continue // the cut of a write in progress at the return
							}
							if a.resp == nil || a.resp.StatusCode != 200 {
								t.Fatalf("no 200: %+v", a)
							}
							if got := a.resp.Header.Values("X-Set"); len(got) != 1 {
								t.Fatalf("x-set = %q (headers %v, body %q, err %v)", got, a.resp.Header, a.body, a.err)
							}
							if got := a.resp.Header.Values("Set-Cookie"); len(got) != 1 {
								t.Fatalf("set-cookie = %q (headers %v)", got, a.resp.Header)
							}
						}
					})
				}
			}
		})
	}
}
