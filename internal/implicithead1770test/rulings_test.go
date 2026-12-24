package implicithead1770test

import (
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/ctxkit"
)

// celeris#1770: what a writer answers after done, what follows an interim head,
// and the head of a HEAD answer.

// afterDone1770 is what the calls made after done answered.
type afterDone1770 struct {
	n1, n2                                  int
	write1, write2, flush, writeHeader, clo error
}

func afterDoneHandler1770(out chan afterDone1770) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		kind, mode := c.Param("kind"), c.Param("mode")
		done := c.Detach()
		sw := c.StreamWriter()
		called := make(chan struct{})
		kept := make(chan struct{})
		returned := make(chan struct{})
		go func() {
			var got afterDone1770
			_, _ = sw.Write([]byte("kept"))
			if kind == "closed" {
				_ = sw.Close()
			}
			close(kept)
			if mode == "done-first" {
				done() // while the handler is still running
				close(called)
			}
			<-returned
			time.Sleep(100 * time.Millisecond) // the handler is gone
			if mode == "return-first" {
				done()
			}
			got.n1, got.write1 = sw.Write([]byte("lost"))
			time.Sleep(20 * time.Millisecond)
			got.n2, got.write2 = sw.Write([]byte("lost"))
			got.flush = sw.Flush()
			got.writeHeader = sw.WriteHeader(200, nil)
			got.clo = sw.Close()
			out <- got
		}()
		defer close(returned)
		// std and HTTP/2 end the response at the return: write first.
		<-kept
		if mode == "done-first" {
			<-called
		}
		return nil
	}
}

// TestWritesAfterDoneAreRefused1770: once done has been called and the handler
// has returned, in either order, Write, Flush and WriteHeader answer
// ErrStreamEnded and send nothing, at once and later. (std and HTTP/2 end the
// response when the handler returns, so there the goroutine's writes are
// refused by that already.)
func TestWritesAfterDoneAreRefused1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			out := make(chan afterDone1770, 1)
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				s.GET("/d/:kind/:mode", afterDoneHandler1770(out)).Async()
			})
			for _, proto := range []string{"h1", "h2"} {
				for _, mode := range []string{"done-first", "return-first"} {
					for _, kind := range []string{"open", "closed"} {
						t.Run(proto+"/"+mode+"/"+kind, func(t *testing.T) {
							client, closeIdle := client1770(proto)
							defer closeIdle()
							resp, err := client.Get("http://" + srv.addr + "/d/" + kind + "/" + mode)
							if err != nil {
								t.Fatalf("GET: %v", err)
							}
							body, err := io.ReadAll(resp.Body)
							_ = resp.Body.Close()
							if err != nil || string(body) != "kept" {
								t.Errorf("body %q, %v, want %q", body, err, "kept")
							}
							var got afterDone1770
							select {
							case got = <-out:
							case <-time.After(5 * time.Second):
								t.Fatal("the handler's goroutine did not finish")
							}
							for _, r := range []struct {
								name string
								err  error
							}{{"Write", got.write1}, {"Write 20ms later", got.write2}, {"Flush", got.flush}, {"WriteHeader", got.writeHeader}} {
								if !errors.Is(r.err, celeris.ErrStreamEnded) {
									t.Errorf("%s after done = %v, want ErrStreamEnded", r.name, r.err)
								}
							}
							if got.n1 != 0 || got.n2 != 0 {
								t.Errorf("Write after done counted %d and %d bytes", got.n1, got.n2)
							}
							// Once the request is released a Close answers ErrStreamEnded,
							// as it did; before that, nil.
							if got.clo != nil && !errors.Is(got.clo, celeris.ErrStreamEnded) {
								t.Errorf("Close after done = %v", got.clo)
							}
						})
					}
				}
			}
		})
	}
}

// beforeSend1770 counts the runs of the before-send function of the interim
// handler's requests.
var beforeSend1770 atomic.Int32

// afterInterimHandler1770 sends a 103 and then what the kind names.
func afterInterimHandler1770(c *celeris.Context) error {
	c.SetHeader("x-mw", "1")
	count := func() error { beforeSend1770.Add(1); return nil }
	ctxkit.BeforeSend(c, &count)
	sw := c.StreamWriter()
	if err := sw.WriteHeader(103, [][2]string{{"link", "</a.css>; rel=preload"}}); err != nil {
		return err
	}
	switch c.Param("next") {
	case "write":
		_, err := sw.Write([]byte("hello"))
		return err
	case "flush":
		if err := sw.Flush(); err != nil {
			return err
		}
		_, err := sw.Write([]byte("hello"))
		return err
	case "close":
		return sw.Close()
	}
	return nil // "return"
}

// TestInterimIsNotTheFinalHead1770: after a 103, the next Write, Flush or Close
// sends the 200 with the Context's headers; a return leaves the engine's own
// final 200.
func TestInterimIsNotTheFinalHead1770(t *testing.T) {
	want := map[string]string{"write": "hello", "flush": "hello", "close": "", "return": ""}
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				s.GET("/inline/:next", afterInterimHandler1770)
				s.GET("/pool/:next", afterInterimHandler1770).Async()
				s.GET("/next", func(c *celeris.Context) error { return c.String(200, markNext1770) })
			})
			for _, route := range []string{"inline", "pool"} {
				for _, next := range []string{"write", "flush", "close", "return"} {
					path := "/" + route + "/" + next
					t.Run("h1/"+route+"/"+next, func(t *testing.T) {
						beforeSend1770.Store(0)
						defer func() {
							if n := beforeSend1770.Load(); n != 1 {
								t.Errorf("the before-send function ran %d times", n)
							}
						}()
						c := dialH1(t, srv.addr)
						c.send(path)
						interim := c.readResponse(true)
						if interim.err != nil || interim.status != 103 {
							t.Fatalf("first head: status %d, %v, raw %q", interim.status, interim.err, interim.raw)
						}
						r := c.readResponse(false)
						if r.err != nil || r.status != 200 || string(r.body) != want[next] {
							t.Fatalf("final: status %d, body %q, %v; raw %q", r.status, r.body, r.err, r.raw)
						}
						if next == "return" {
							t.Logf("RETURN1770 x-mw on the final head: %q", r.hdr["x-mw"])
						} else if r.hdr["x-mw"] != "1" {
							t.Errorf("the final head has no x-mw: %q", r.head())
						}
						checkH1Next(t, c)
					})
					t.Run("h2/"+route+"/"+next, func(t *testing.T) {
						beforeSend1770.Store(0)
						defer func() {
							if n := beforeSend1770.Load(); n != 1 {
								t.Errorf("the before-send function ran %d times", n)
							}
						}()
						c := dialH2(t, srv.addr)
						c.get(1, path)
						if !c.waitEnded(1, readTimeout1770) {
							t.Fatalf("stream 1 did not end: %s; %s", describe1770(c.stream(1)), c.connIssues())
						}
						c.get(3, "/next")
						if !c.settle(3) {
							t.Errorf("the next stream did not answer: %s", c.connIssues())
						}
						var statuses []string
						var body []byte
						var final map[string]string
						fs := c.stream(1)
						for _, f := range fs {
							if f.typ == http2.FrameHeaders {
								statuses = append(statuses, f.status)
								if f.status == "200" {
									final = f.fields
								}
							}
							if f.typ == http2.FrameData {
								body = append(body, f.data...)
							}
						}
						if strings.Join(statuses, ",") != "103,200" || string(body) != want[next] || !fs[len(fs)-1].endStream() {
							t.Fatalf("want 103, 200, body %q and the end: %s", want[next], describe1770(fs))
						}
						if next == "return" {
							t.Logf("RETURN1770 x-mw on the final head: %q", final["x-mw"])
						} else if final["x-mw"] != "1" {
							t.Errorf("the final head has no x-mw: %s", describe1770(fs))
						}
						if issues := c.connIssues(); issues != "" {
							t.Errorf("connection: %s", issues)
						}
					})
				}
			}
		})
	}
}

// headLengthHandler1770 declares a length with WriteHeader, detached or not.
func headLengthHandler1770(c *celeris.Context) error {
	var done func()
	if c.Param("mode") == "detached" {
		done = c.Detach()
		defer done()
	}
	sw := c.StreamWriter()
	if err := sw.WriteHeader(200, [][2]string{{"content-length", "5"}}); err != nil {
		return err
	}
	if _, err := sw.Write([]byte("hello")); err != nil {
		return err
	}
	return sw.Close()
}

// TestHeadKeepsTheDeclaredLength1770: on native HTTP/1.1 the head of a HEAD
// answer keeps the Content-Length given to WriteHeader and is not chunked; the
// GET's head is chunked and carries none. The connection serves its next
// request.
func TestHeadKeepsTheDeclaredLength1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		if cell.engine == celeris.Std {
			continue // net/http writes its own framing
		}
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				for _, route := range []string{"/inline/:mode", "/pool/:mode"} {
					r := s.GET(route, headLengthHandler1770)
					h := s.HEAD(route, headLengthHandler1770)
					if strings.HasPrefix(route, "/pool") {
						r.Async()
						h.Async()
					}
				}
				s.GET("/next", func(c *celeris.Context) error { return c.String(200, markNext1770) })
				s.HEAD("/closefirst", func(c *celeris.Context) error {
					c.SetHeader("content-length", "5")
					return c.StreamWriter().Close()
				})
			})
			t.Run("close-first", func(t *testing.T) {
				c := dialH1(t, srv.addr)
				c.sendMethod("HEAD", "/closefirst")
				r := c.readResponse(true)
				if r.err != nil || r.hdr["content-length"] != "5" || r.hdr["transfer-encoding"] != "" {
					t.Errorf("HEAD: %v %q", r.err, r.head())
				}
				checkH1Next(t, c)
			})
			for _, route := range []string{"inline", "pool"} {
				for _, mode := range []string{"attached", "detached"} {
					t.Run(route+"/"+mode, func(t *testing.T) {
						path := "/" + route + "/" + mode
						if mode == "attached" {
							c := dialH1(t, srv.addr)
							c.sendMethod("HEAD", path)
							r := c.readResponse(true)
							if r.err != nil || r.hdr["content-length"] != "5" || r.hdr["transfer-encoding"] != "" {
								t.Errorf("HEAD: %v %q", r.err, r.head())
							}
							checkH1Next(t, c)
							c.send(path)
							g := c.readResponse(false)
							if g.err != nil || g.hdr["content-length"] != "" || g.hdr["transfer-encoding"] != "chunked" || string(g.body) != "hello" {
								t.Errorf("GET: %v %q body %q", g.err, g.head(), g.body)
							}
							return
						}
						c := dialH1(t, srv.addr)
						c.sendMethod("HEAD", path)
						r := c.readResponse(true)
						if r.err != nil || r.hdr["content-length"] != "5" || r.hdr["transfer-encoding"] != "" {
							t.Errorf("HEAD: %v %q", r.err, r.head())
						}
					})
				}
			}
		})
	}
}

// TestHeadKeepsTheContextLength1770: a HEAD answer that begins with a Write or
// a Flush keeps the Content-Length set on the Context, on every engine, over
// HTTP/1.1 and HTTP/2.
func TestHeadKeepsTheContextLength1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				s.HEAD("/h/:first", func(c *celeris.Context) error {
					c.SetHeader("content-length", "5")
					sw := c.StreamWriter()
					if c.Param("first") == "flush" {
						return sw.Flush()
					}
					_, err := sw.Write([]byte("hello"))
					return err
				})
			})
			for _, proto := range []string{"h1", "h2"} {
				for _, first := range []string{"write", "flush"} {
					t.Run(proto+"/"+first, func(t *testing.T) {
						client, closeIdle := client1770(proto)
						defer closeIdle()
						resp, err := client.Head("http://" + srv.addr + "/h/" + first)
						if err != nil {
							t.Fatalf("HEAD: %v", err)
						}
						_ = resp.Body.Close()
						if got := resp.Header.Get("Content-Length"); got != "5" {
							t.Errorf("Content-Length %q, want 5", got)
						}
					})
				}
			}
		})
	}
}
