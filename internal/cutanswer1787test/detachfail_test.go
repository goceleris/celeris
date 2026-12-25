package cutanswer1787test

// A detached request whose handler returned an error or panicked, and which has
// sent no final response when its response ends, is answered as the same failure
// without Detach is.

import (
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/recovery"
)

// failWith fails the request: an error, or a panic.
func failWith(kind string) error {
	switch kind {
	case "err":
		return errors.New("boom")
	case "http503":
		return celeris.NewHTTPError(503, "down")
	case "http404":
		return celeris.NewHTTPError(404, "gone")
	default:
		panic("kaboom")
	}
}

var failStatus = map[string]int{"err": 500, "http503": 503, "http404": 404, "panic": 500, "panic+recovery": 500}

var failBody = map[string]string{
	"err": "Internal Server Error", "http503": "down", "http404": "gone",
	"panic": "Internal Server Error", "panic+recovery": "Internal Server Error",
}

var failKinds = []string{"err", "http503", "http404", "panic", "panic+recovery"}

// detachShapes are the orders of done and the handler's return, with and
// without a StreamWriter that nothing is sent through.
var detachShapes = []string{"deferred", "later", "inline-done", "writer-deferred", "writer-later", "writer-inline-done"}

// failDetached sets the answer's headers, detaches in the given shape, sets a
// header that no answer may carry, and fails.
func failDetached(kind, shape string) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		setAnswerHeaders(c)
		done := c.Detach()
		c.SetHeader("x-after", "v2")
		switch shape {
		case "writer-deferred", "writer-later", "writer-inline-done":
			_ = c.StreamWriter()
		}
		switch shape {
		case "deferred", "writer-deferred":
			defer done()
		case "later", "writer-later":
			go func() {
				time.Sleep(50 * time.Millisecond)
				done()
			}()
		default:
			done()
		}
		return failWith(kind)
	}
}

// failPlain is the same failure without Detach: what a detached one is
// compared with.
func failPlain(kind string) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		setAnswerHeaders(c)
		return failWith(kind)
	}
}

// waitRecorded waits for the collector's n-th request and returns its 5xx count.
func waitRecorded(t *testing.T, s *celeris.Server, n, errs uint64) uint64 {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap := s.Collector().Snapshot()
		// The collector counts a request and then its error: both are waited
		// for, or the count of errors can be read in between.
		if snap.RequestsTotal >= n && snap.ErrorsTotal >= errs {
			return snap.ErrorsTotal
		}
		if time.Now().After(deadline) {
			t.Fatalf("request %d was not recorded within 5 s (requests=%d, 5xx=%d, want %d and %d)", n, snap.RequestsTotal, snap.ErrorsTotal, n, errs)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func header(h http.Header) http.Header {
	h = h.Clone()
	h.Del("Date")
	return h
}

// sameAnswer compares two answers: status, body and every header but Date.
func sameAnswer(t *testing.T, got, want answer) {
	t.Helper()
	if got.err != nil {
		t.Fatalf("not a whole response: %v", got.err)
	}
	if got.resp.StatusCode != want.resp.StatusCode || got.body != want.body {
		t.Errorf("status %d, body %q, want %d, %q", got.resp.StatusCode, got.body, want.resp.StatusCode, want.body)
	}
	g, w := header(got.resp.Header), header(want.resp.Header)
	if len(g) != len(w) {
		t.Errorf("headers %v, want %v", g, w)
		return
	}
	for k := range w {
		if len(g[k]) != len(w[k]) || g.Get(k) != w.Get(k) {
			t.Errorf("header %s = %q, want %q (headers %v)", k, g[k], w[k], g)
		}
	}
}

// TestDetachedFailureIsAnswered: with and without OnError, for every order of
// done and the return, the client gets the default error answer of the same
// failure without Detach, the error handler's write is refused, and the
// collector records the status sent.
func TestDetachedFailureIsAnswered(t *testing.T) {
	for _, cl := range cells(t) {
		for _, onError := range []bool{false, true} {
			name := cl.name
			if onError {
				name += "/onerror"
			}
			t.Run(name, func(t *testing.T) {
				var (
					mu     sync.Mutex
					ran    = map[string]int{}
					writes = map[string]error{}
					srv    *celeris.Server
				)
				addr := startServer(t, cl, func(_ func(string, celeris.HandlerFunc), s *celeris.Server) {
					srv = s
					if onError {
						s.OnError(func(c *celeris.Context, _ error) {
							werr := c.String(418, "custom")
							mu.Lock()
							defer mu.Unlock()
							ran[c.Path()]++
							writes[c.Path()] = werr
						})
					}
					add := func(name string, hs ...celeris.HandlerFunc) {
						s.Any("/inline/"+name, hs...)
						for _, route := range s.Any("/async/"+name, hs...) {
							route.Async()
						}
					}
					for _, kind := range failKinds {
						var pre []celeris.HandlerFunc
						if kind == "panic+recovery" {
							pre = []celeris.HandlerFunc{recovery.New()}
						}
						// The control: the default path without Detach. With
						// recovery in front the control is a bare panic, whose
						// answer is what a detached one gets.
						if kind != "panic+recovery" {
							add(kind+"/plain", failPlain(kind))
						}
						for _, shape := range detachShapes {
							add(kind+"/"+shape, append(pre[:len(pre):len(pre)], failDetached(kind, shape))...)
						}
					}
				})
				var recorded uint64
				for _, proto := range protocols {
					for _, mode := range modes {
						for _, kind := range failKinds {
							for _, method := range []string{"GET", "HEAD"} {
								control := kind
								if kind == "panic+recovery" {
									control = "panic"
								}
								// Without OnError: the control answer, which
								// OnError would replace.
								var want answer
								if !onError || control == "panic" {
									errsBefore := srv.Collector().Snapshot().ErrorsTotal
									want = fetch(t, proto, method, "http://"+addr+"/"+mode+"/"+control+"/plain")
									recorded++
									waitRecorded(t, srv, recorded, errsBefore+uint64(failStatus[control]/500))
								}
								for _, shape := range detachShapes {
									path := "/" + mode + "/" + kind + "/" + shape
									t.Run(proto+path+"/"+method, func(t *testing.T) {
										mu.Lock()
										delete(ran, path)
										mu.Unlock()
										before := srv.Collector().Snapshot().ErrorsTotal
										a := fetch(t, proto, method, "http://"+addr+path)
										recorded++
										after := waitRecorded(t, srv, recorded, before+uint64(failStatus[kind]/500))
										checkFailed(t, a, method, kind)
										if want.resp != nil {
											sameAnswer(t, a, want)
										}
										if wantErrs := uint64(failStatus[kind] / 500); after-before != wantErrs {
											t.Errorf("collector counted %d 5xx for a %d, want %d", after-before, failStatus[kind], wantErrs)
										}
										if !onError {
											return
										}
										mu.Lock()
										defer mu.Unlock()
										// A returned error runs it once; with a
										// writer taken or a panic it does not.
										wantRan := 0
										if kind != "panic" && !hasWriter(shape) {
											wantRan = 1
										}
										if ran[path] != wantRan {
											t.Errorf("OnError ran %d times, want %d", ran[path], wantRan)
										}
										if wantRan == 1 && writes[path] == nil {
											t.Error("OnError's write on a detached Context was not refused")
										}
									})
								}
							}
						}
					}
				}
			})
		}
	}
}

func hasWriter(shape string) bool {
	return shape == "writer-deferred" || shape == "writer-later" || shape == "writer-inline-done"
}

// checkFailed asserts the default error answer with the headers set before
// Detach.
func checkFailed(t *testing.T, a answer, method, kind string) {
	t.Helper()
	if a.err != nil {
		t.Fatalf("not a whole response: %v", a.err)
	}
	wantBody := failBody[kind]
	if method == "HEAD" {
		wantBody = ""
	}
	if a.resp.StatusCode != failStatus[kind] || a.body != wantBody {
		t.Errorf("status %d, body %q, want %d, %q", a.resp.StatusCode, a.body, failStatus[kind], wantBody)
	}
	h := a.resp.Header
	if h.Get("Content-Type") != "text/plain" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("not the default error answer's headers: %v", h)
	}
	if h.Get("X-Set") != "v" || len(h.Values("Set-Cookie")) != 1 {
		t.Errorf("the headers set before Detach are not there once: %v", h)
	}
	if h.Get("X-After") != "" {
		t.Errorf("a header set after Detach went out: %v", h)
	}
}

// otherFail are the failed detached requests that are not the plain case.
type otherCase struct {
	name string
	h    celeris.HandlerFunc
	// std and native give the answer expected on std and HTTP/2, which end at
	// the handler's return, and on native HTTP/1.1, which ends after done and
	// the return. A status 0 is a response that is not whole.
	std, native wantAnswer
}

type wantAnswer struct {
	status int
	body   string
}

var otherCases = []otherCase{
	// A response that has begun is not touched.
	{name: "written-before-detach", h: func(c *celeris.Context) error {
		if err := c.String(201, "made"); err != nil {
			return err
		}
		done := c.Detach()
		defer done()
		return errors.New("boom")
	}, std: wantAnswer{201, "made"}, native: wantAnswer{201, "made"}},
	{name: "closed-with-a-body", h: func(c *celeris.Context) error {
		done := c.Detach()
		defer done()
		sw := c.StreamWriter()
		_, _ = sw.Write([]byte("part"))
		_ = sw.Close()
		return errors.New("boom")
	}, std: wantAnswer{200, "part"}, native: wantAnswer{200, "part"}},
	// A Close with nothing sent ends the response: the empty 200, as without
	// Detach.
	{name: "close-before-head", h: func(c *celeris.Context) error {
		done := c.Detach()
		defer done()
		_ = c.StreamWriter().Close()
		return errors.New("boom")
	}, std: wantAnswer{200, ""}, native: wantAnswer{200, ""}},
	{name: "close-before-head-panic", h: func(c *celeris.Context) error {
		done := c.Detach()
		defer done()
		_ = c.StreamWriter().Close()
		panic("kaboom")
	}, std: wantAnswer{200, ""}, native: wantAnswer{200, ""}},
	// Only an interim head: 500, as without Detach, whatever the error's status.
	{name: "interim-then-error", h: func(c *celeris.Context) error {
		done := c.Detach()
		defer done()
		_ = c.StreamWriter().WriteHeader(103, nil)
		return celeris.NewHTTPError(503, "down")
	}, std: wantAnswer{500, "Internal Server Error"}, native: wantAnswer{500, "Internal Server Error"}},
	{name: "interim-then-panic", h: func(c *celeris.Context) error {
		done := c.Detach()
		defer done()
		_ = c.StreamWriter().WriteHeader(103, nil)
		panic("kaboom")
	}, std: wantAnswer{500, "Internal Server Error"}, native: wantAnswer{500, "Internal Server Error"}},
	// The goroutine writes after the handler returned: on std and HTTP/2 the
	// response has ended and the write is refused; on native HTTP/1.1 it has
	// not, and the goroutine's response stands.
	{name: "late-write", h: func(c *celeris.Context) error {
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			defer done()
			time.Sleep(50 * time.Millisecond)
			_, _ = sw.Write([]byte("late"))
			_ = sw.Close()
		}()
		return errors.New("boom")
	}, std: wantAnswer{500, "Internal Server Error"}, native: wantAnswer{200, "late"}},
	// A goroutine that takes the writer while the handler's goroutine fails,
	// and sends nothing through it.
	{name: "late-take", h: func(c *celeris.Context) error {
		done := c.Detach()
		go func() {
			defer done()
			_ = c.StreamWriter()
		}()
		return errors.New("boom")
	}, std: wantAnswer{500, "Internal Server Error"}, native: wantAnswer{500, "Internal Server Error"}},
	// No StreamWriter and a goroutine that calls done later.
	{name: "no-writer-goroutine-panic", h: func(c *celeris.Context) error {
		done := c.Detach()
		go func() {
			time.Sleep(20 * time.Millisecond)
			done()
		}()
		panic("kaboom")
	}, std: wantAnswer{500, "Internal Server Error"}, native: wantAnswer{500, "Internal Server Error"}},
	// A detached request that succeeds is as before.
	{name: "success", h: func(c *celeris.Context) error {
		done := c.Detach()
		defer done()
		_ = c.StreamWriter()
		return nil
	}, std: wantAnswer{200, ""}, native: wantAnswer{200, ""}},
	{name: "success-written", h: func(c *celeris.Context) error {
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			defer done()
			_, _ = sw.Write([]byte("ok"))
			_ = sw.Close()
		}()
		if c.EngineSupportsAsyncDetach() {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
		return nil
	}, std: wantAnswer{200, "ok"}, native: wantAnswer{200, "ok"}},
}

// TestDetachedFailureLeavesBegunAndSuccess: what is not the plain case.
func TestDetachedFailureLeavesBegunAndSuccess(t *testing.T) {
	for _, cl := range cells(t) {
		t.Run(cl.name, func(t *testing.T) {
			addr := startServer(t, cl, func(add func(string, celeris.HandlerFunc), _ *celeris.Server) {
				for _, k := range otherCases {
					add(k.name, k.h)
				}
			})
			for _, proto := range protocols {
				native1 := proto == "h1" && cl.engine != celeris.Std
				for _, mode := range modes {
					for _, k := range otherCases {
						t.Run(proto+"/"+mode+"/"+k.name, func(t *testing.T) {
							want := k.std
							if native1 {
								want = k.native
							}
							// An HTTP/2 stream of the native engines with only
							// interim heads is reset, detached or not.
							reset := proto == "h2c" && cl.engine != celeris.Std &&
								(k.name == "interim-then-error" || k.name == "interim-then-panic")
							a := fetch(t, proto, "GET", "http://"+addr+"/"+mode+"/"+k.name)
							if reset {
								if a.err == nil {
									t.Errorf("status %d, body %q, want a reset stream", a.resp.StatusCode, a.body)
								}
								return
							}
							if a.err != nil || a.resp.StatusCode != want.status || a.body != want.body {
								var status int
								if a.resp != nil {
									status = a.resp.StatusCode
								}
								t.Errorf("status %d, body %q, err %v, want a whole %d, %q", status, a.body, a.err, want.status, want.body)
							}
						})
					}
				}
			}
		})
	}
}

// TestDetachedFailureNativeH1NothingWritten: the cells where the client got no
// response at all: epoll, io_uring and Adaptive over HTTP/1.1, Detach, no
// StreamWriter and nothing written, then a failure, done deferred or called
// 300 ms later, with and without OnError. The request answered nothing and its
// detached connection was under no timeout, so fetch ran out of time.
func TestDetachedFailureNativeH1NothingWritten(t *testing.T) {
	kinds := []string{"err", "http503", "panic", "panic+recovery"}
	failing := func(kind string, later bool) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			setAnswerHeaders(c)
			done := c.Detach()
			if later {
				go func() {
					time.Sleep(300 * time.Millisecond)
					done()
				}()
			} else {
				defer done()
			}
			return failWith(kind)
		}
	}
	for _, cl := range cells(t) {
		if cl.engine == celeris.Std {
			continue
		}
		for _, onError := range []bool{false, true} {
			name := cl.name
			if onError {
				name += "/onerror"
			}
			t.Run(name, func(t *testing.T) {
				addr := startServer(t, cl, func(_ func(string, celeris.HandlerFunc), s *celeris.Server) {
					if onError {
						s.OnError(func(c *celeris.Context, _ error) { _ = c.String(418, "custom") })
					}
					for _, kind := range kinds {
						for _, shape := range []string{"deferred", "later"} {
							hs := []celeris.HandlerFunc{failing(kind, shape == "later")}
							if kind == "panic+recovery" {
								hs = []celeris.HandlerFunc{recovery.New(), hs[0]}
							}
							s.Any("/inline/"+kind+"/"+shape, hs...)
							for _, route := range s.Any("/async/"+kind+"/"+shape, hs...) {
								route.Async()
							}
						}
					}
				})
				for _, mode := range modes {
					for _, kind := range kinds {
						for _, shape := range []string{"deferred", "later"} {
							path := "/" + mode + "/" + kind + "/" + shape
							t.Run(path[1:], func(t *testing.T) {
								t.Parallel()
								checkFailed(t, fetch(t, "h1", "GET", "http://"+addr+path), "GET", kind)
							})
						}
					}
				}
			})
		}
	}
}
