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

// emptyCase is a handler that sends nothing, or only interim (1xx) heads.
type emptyCase struct {
	name string
	// after: the handler also sets x-after once it has detached, which no
	// answer carries: a detached request sends the headers set before Detach.
	after bool
	// interim: a 1xx head goes out before the handler returns.
	interim bool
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
	// A HEAD answered by a Close before any head keeps the declared length.
	{name: "close-before-head-declared-length", nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		c.SetHeader("content-length", "10")
		return c.StreamWriter().Close()
	}},
	{name: "detached-close-before-head-declared-length", nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		c.SetHeader("content-length", "10")
		done := c.Detach()
		err := c.StreamWriter().Close()
		done()
		return err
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
	{name: "interim-only", interim: true, nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		return c.StreamWriter().WriteHeader(103, [][2]string{{"link", "</a.css>; rel=preload"}})
	}},
	{name: "detached-interim-only", interim: true, after: true, nativeH1: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		done := c.Detach()
		sw := c.StreamWriter()
		c.SetHeader("x-after", "v2")
		err := sw.WriteHeader(103, nil)
		done()
		return err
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
	if after && h.Get("X-After") != "" {
		t.Errorf("x-after = %q: a header set after Detach went out (headers %v)", h.Get("X-After"), h)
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
	{"pre-abort-interim", func(c *celeris.Context) error {
		setAnswerHeaders(c)
		c.Abort()
		return c.StreamWriter().WriteHeader(103, nil)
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
								if method == "HEAD" && strings.HasSuffix(k.name, "declared-length") {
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
						names := []string{"nil", "pre-answered", "interim-only"}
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
		for err == nil && resp.StatusCode == http.StatusEarlyHints {
			resp, err = http.ReadResponse(br, nil)
		}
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
						// Set as the handler returns: the answer given at the
						// return reads the copy Detach took, so -race has
						// nothing to report and it goes out on no head.
						c.SetHeader("x-late", "1")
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
							if got := a.resp.Header.Get("X-Late"); got != "" {
								t.Fatalf("a header set after Detach went out: x-late = %q", got)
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

// interimFailures are handlers that fail after only a 1xx head: without
// detaching, detached, and after a Close, which answers the request whole. pre:
// run as a pre-middleware.
var interimFailures = []struct {
	name                 string
	pre, detached, whole bool
	h                    celeris.HandlerFunc
}{
	{name: "interim-error", h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		_ = c.StreamWriter().WriteHeader(103, nil)
		return errHandler
	}},
	{name: "interim-panic", h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		_ = c.StreamWriter().WriteHeader(103, nil)
		panic(errHandler)
	}},
	{name: "detached-interim-error", detached: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		done := c.Detach()
		_ = c.StreamWriter().WriteHeader(103, nil)
		done()
		return errHandler
	}},
	{name: "pre-interim-error", pre: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		_ = c.StreamWriter().WriteHeader(103, nil)
		return errHandler
	}},
	{name: "pre-interim-panic", pre: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		_ = c.StreamWriter().WriteHeader(103, nil)
		panic(errHandler)
	}},
	{name: "interim-close-error", whole: true, h: func(c *celeris.Context) error {
		setAnswerHeaders(c)
		sw := c.StreamWriter()
		_ = sw.WriteHeader(103, nil)
		_ = sw.Close()
		return errHandler
	}},
}

// check500 asserts a whole 500 without the failed handler's headers.
func check500(t *testing.T, a answer) {
	t.Helper()
	if a.err != nil || a.resp.StatusCode != 500 || a.body != "Internal Server Error" || a.resp.Header.Get("X-Set") != "" {
		t.Errorf("want a 500, got %+v (body %q)", a.resp, a.body)
		if a.err != nil {
			t.Errorf("err %v", a.err)
		}
	}
}

// check200 asserts a whole 200.
func check200(t *testing.T, a answer) {
	t.Helper()
	if a.err != nil {
		t.Fatalf("not a whole response: %v", a.err)
	}
	if a.resp.StatusCode != 200 || a.body != "" {
		t.Errorf("status %d, body %q, want an empty 200", a.resp.StatusCode, a.body)
	}
}

// TestInterimThenError1788: a handler that fails, with an error or a panic,
// after only a 1xx head is answered 500 on std, through ToHandler and on native
// HTTP/1; native HTTP/2 resets the stream. One that Closed first has answered.
// A detached one gets the empty 200 on std and through ToHandler, and no final
// response on the native engines, over either protocol.
func TestInterimThenError1788(t *testing.T) {
	for _, cl := range cells(t) {
		t.Run(cl.name, func(t *testing.T) {
			addr := startServer(t, cl, func(add func(string, celeris.HandlerFunc), s *celeris.Server) {
				for _, k := range interimFailures {
					if k.pre {
						add(k.name, func(c *celeris.Context) error { return nil })
					} else {
						add(k.name, k.h)
					}
				}
				s.Pre(func(c *celeris.Context) error {
					for _, k := range interimFailures {
						if k.pre && strings.HasSuffix(c.Path(), "/"+k.name) {
							return k.h(c)
						}
					}
					return nil
				})
			})
			for _, proto := range protocols {
				for _, mode := range modes {
					for _, k := range interimFailures {
						t.Run(proto+"/"+mode+"/"+k.name, func(t *testing.T) {
							a := fetch(t, proto, "GET", "http://"+addr+"/"+mode+"/"+k.name)
							switch {
							case k.whole:
								check200(t, a)
							case k.detached && cl.engine == celeris.Std:
								checkEmpty(t, a, "GET", "0", false)
							case cl.engine == celeris.Std || proto == "h1" && !k.detached:
								check500(t, a)
							default:
								if a.err == nil {
									t.Errorf("want no final response, got status %d", a.resp.StatusCode)
								}
							}
						})
					}
				}
			}
		})
	}
	mux := http.NewServeMux()
	for _, k := range interimFailures {
		if !k.pre {
			mux.Handle("/"+k.name, celeris.ToHandler(k.h))
		}
	}
	base := serveToHandler(t, mux)
	for _, proto := range protocols {
		for _, k := range interimFailures {
			if k.pre {
				continue
			}
			t.Run("tohandler/"+proto+"/"+k.name, func(t *testing.T) {
				a := fetch(t, proto, "GET", base+"/"+k.name)
				switch {
				case k.whole:
					check200(t, a)
				case k.detached:
					checkEmpty(t, a, "GET", "0", false)
				default:
					check500(t, a)
				}
			})
		}
	}
}

// TestUnmatchedCloseBeforeHead1788: a NotFound handler and an OPTIONS
// middleware that answer by a Close before any head, as a route does: the
// headers they set, and for a HEAD the declared length, reach the client.
func TestUnmatchedCloseBeforeHead1788(t *testing.T) {
	closeFirst := func(c *celeris.Context) error {
		setAnswerHeaders(c)
		c.SetHeader("content-length", "10")
		return c.StreamWriter().Close()
	}
	for _, cl := range cells(t) {
		t.Run(cl.name, func(t *testing.T) {
			addr := startServer(t, cl, func(add func(string, celeris.HandlerFunc), s *celeris.Server) {
				s.NotFound(closeFirst)
				s.Use(func(c *celeris.Context) error {
					if c.Method() == "OPTIONS" {
						return closeFirst(c)
					}
					return c.Next()
				})
				add("only-get", func(c *celeris.Context) error { return c.String(200, "x") })
			})
			for _, proto := range protocols {
				for _, tc := range []struct{ method, path, length string }{
					{"GET", "/nowhere", "0"},
					{"HEAD", "/nowhere", "10"},
					{"OPTIONS", "/inline/only-get", "0"},
				} {
					t.Run(proto+"/"+tc.method, func(t *testing.T) {
						checkEmpty(t, fetch(t, proto, tc.method, "http://"+addr+tc.path), tc.method, tc.length, false)
					})
				}
			}
		})
	}
}
