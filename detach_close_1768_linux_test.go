//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1768, on the real engines: on native HTTP/1.1 a detached request is
// the last on its connection. Once done has been called and the handler has
// returned, the server closes it after the queued bytes have gone; a head
// written after Detach says Connection: close. A request that took the
// connection for itself (UpgradeWebSocket, WSRawWriteFn) or hijacked it is left
// alone.
//
//	go test -race -count=1 -run 1768 .
//
// An engine that does not start here is skipped, and a skip is not a pass.

const (
	// closeBound1768 is how long after the response the close may take: the
	// sweep's period (25 ms on epoll, about 1 s on io_uring) and a loaded host.
	closeBound1768 = 8 * time.Second
	// openFor1768 is how long a connection that must stay open is watched: longer
	// than any sweep period.
	openFor1768 = 2500 * time.Millisecond
)

type cell1768 struct {
	name  string
	eng   celeris.EngineType
	async bool
}

func cells1768() []cell1768 {
	var out []cell1768
	for _, e := range []struct {
		n string
		e celeris.EngineType
	}{{"epoll", celeris.Epoll}, {"iouring", celeris.IOUring}, {"adaptive", celeris.Adaptive}} {
		out = append(out, cell1768{e.n + "-sync", e.e, false}, cell1768{e.n + "-async", e.e, true})
	}
	return out
}

func start1768(t *testing.T, c cell1768, cfg celeris.Config, routes func(s *celeris.Server)) (*celeris.Server, string) {
	t.Helper()
	cfg.Engine, cfg.AsyncHandlers, cfg.Protocol, cfg.Addr = c.eng, c.async, celeris.HTTP1, "127.0.0.1:0"
	if cfg.Workers == 0 {
		cfg.Workers = 2
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = 2 * time.Second
	}
	s := celeris.New(cfg)
	routes(s)
	ctx, cancel := context.WithCancel(context.Background())
	sdone := make(chan error, 1)
	go func() { sdone <- s.StartWithContext(ctx) }()
	for range 600 {
		select {
		case err := <-sdone:
			cancel()
			t.Skipf("engine %s did not start here: %v", c.name, err)
		default:
		}
		if a := s.Addr(); a != nil {
			t.Cleanup(func() {
				cancel()
				select {
				case <-sdone:
				case <-time.After(20 * time.Second):
					t.Error("server did not stop")
				}
			})
			return s, a.String()
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	t.Fatal("no listener")
	return nil, ""
}

func dial1768(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*net.TCPConn)
}

func send1768(t *testing.T, c net.Conn, s string) {
	t.Helper()
	if _, err := io.WriteString(c, s); err != nil {
		t.Fatal(err)
	}
}

// untilEOF1768 reads until the server closes or bound passes. closed is true
// only for a clean end (EOF): a reset is not one.
func untilEOF1768(c net.Conn, bound time.Duration) (got []byte, closed bool, err error) {
	_ = c.SetReadDeadline(time.Now().Add(bound))
	got, err = io.ReadAll(c)
	if err == nil {
		return got, true, nil
	}
	return got, false, err
}

func stillOpen1768(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

type answer1768 struct {
	interim []*http.Response
	final   *http.Response
	body    string
}

func parse1768(t *testing.T, method string, raw []byte) answer1768 {
	t.Helper()
	br := bufio.NewReader(bytes.NewReader(raw))
	var a answer1768
	for {
		r, err := http.ReadResponse(br, &http.Request{Method: method})
		if err != nil {
			t.Fatalf("response: %v in %q", err, raw)
		}
		if r.StatusCode < 200 {
			a.interim = append(a.interim, r)
			continue
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("body: %v in %q", err, raw)
		}
		a.final, a.body = r, string(b)
		break
	}
	if rest, _ := io.ReadAll(br); len(rest) != 0 {
		t.Errorf("bytes behind the response: %q", rest)
	}
	return a
}

type row1768 struct {
	name, method, version, header string
	h                             celeris.HandlerFunc
	body                          string
	// saysClose: the final head was written after Detach, or the request asked
	// for the close. A head written before Detach has no promise.
	saysClose bool
	// before: a header is set before Detach and the answer carries it.
	before bool
	// status is the answer's, 200 when zero.
	status int
}

// before1768 sets a response header before h runs, so before its Detach.
func before1768(h celeris.HandlerFunc) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		c.SetHeader("x-before", "1768")
		return h(c)
	}
}

// detached1768 detaches and runs write on a goroutine that owns the request
// until it returns, when done is called. The goroutine takes no StreamWriter.
func detached1768(write func(c *celeris.Context)) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		done := c.Detach()
		go func() {
			defer done()
			time.Sleep(20 * time.Millisecond)
			write(c)
		}()
		return nil
	}
}

// writing1768 is detached1768 for a goroutine that writes through a
// StreamWriter. The handler takes it, as sse.New does: a take on the goroutine
// stores c.written while Next may still be reading it (on main too, and not
// what these tests are about).
func writing1768(write func(c *celeris.Context, sw *celeris.StreamWriter)) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			defer done()
			time.Sleep(20 * time.Millisecond)
			write(c, sw)
		}()
		return nil
	}
}

func stream1768(body string, closeIt bool) func(*celeris.Context, *celeris.StreamWriter) {
	return func(_ *celeris.Context, sw *celeris.StreamWriter) {
		_ = sw.WriteHeader(200, nil)
		_, _ = sw.Write([]byte(body))
		if closeIt {
			_ = sw.Close()
		}
	}
}

func rows1768() []row1768 {
	closed := writing1768(stream1768("hello", true))
	return []row1768{
		{name: "writer-closed", h: closed, body: "hello", saysClose: true},
		{name: "writer-not-closed", h: writing1768(stream1768("hello", false)), body: "hello", saysClose: true},
		{name: "implicit-head", h: writing1768(func(_ *celeris.Context, sw *celeris.StreamWriter) { _, _ = sw.Write([]byte("hello")) }), body: "hello", saysClose: true},
		{name: "writer-never-begun", h: writing1768(func(*celeris.Context, *celeris.StreamWriter) {}), saysClose: true},
		{name: "nothing", h: before1768(detached1768(func(*celeris.Context) {})), saysClose: true, before: true},
		{name: "nothing-done-in-handler", h: func(c *celeris.Context) error { c.Detach()(); return nil }, saysClose: true},
		{name: "json-refused", h: detached1768(func(c *celeris.Context) {
			if err := c.JSON(200, 1); !errors.Is(err, celeris.ErrDetached) {
				panic("JSON after Detach was not refused")
			}
		}), saysClose: true},
		{name: "handler-error", h: before1768(func(c *celeris.Context) error {
			c.Detach()()
			return errors.New("after detach 1768")
		}), saysClose: true, before: true, status: 500, body: "Internal Server Error"},
		{name: "writer-taken-handler-error", h: before1768(func(c *celeris.Context) error {
			done := c.Detach()
			if c.StreamWriter() == nil {
				panic("no StreamWriter after Detach")
			}
			go func() {
				defer done()
				time.Sleep(20 * time.Millisecond)
			}()
			return errors.New("writer taken 1768")
		}), saysClose: true, before: true, status: 500, body: "Internal Server Error"},
		{name: "panic-deferred-done", h: before1768(func(c *celeris.Context) error {
			done := c.Detach()
			defer done()
			panic("panic 1768")
		}), saysClose: true, before: true, status: 500, body: "Internal Server Error"},
		{name: "string-before-detach", h: func(c *celeris.Context) error {
			if err := c.String(200, "hello"); err != nil {
				return err
			}
			c.Detach()()
			return nil
		}, body: "hello"},
		{name: "head-before-detach", h: func(c *celeris.Context) error {
			sw := c.StreamWriter()
			_ = sw.WriteHeader(200, nil)
			done := c.Detach()
			go func() {
				defer done()
				_, _ = sw.Write([]byte("hello"))
			}()
			return nil
		}, body: "hello"},
		{name: "head-request", method: "HEAD", h: closed, saysClose: true},
		{name: "request-says-close", header: "Connection: close\r\n", h: closed, body: "hello", saysClose: true},
		{name: "http-1.0", version: "1.0", h: closed, body: "hello", saysClose: true},
		{name: "deadline-cleared-before-done", h: writing1768(func(c *celeris.Context, sw *celeris.StreamWriter) {
			stream1768("hello", true)(c, sw)
			c.SetWSIdleDeadline(0)
		}), body: "hello", saysClose: true},
		{name: "deadline-ahead-before-done", h: writing1768(func(c *celeris.Context, sw *celeris.StreamWriter) {
			stream1768("hello", true)(c, sw)
			c.SetWSIdleDeadline(time.Now().Add(time.Hour).UnixNano())
		}), body: "hello", saysClose: true},
		{name: "interim", h: writing1768(func(_ *celeris.Context, sw *celeris.StreamWriter) {
			_ = sw.WriteHeader(103, [][2]string{{"link", "</a.css>"}})
		}), saysClose: true},
	}
}

// TestDetachedRequestClosesAfterDone1768: every shape of a finished detached
// request is answered whole and then closed with a clean EOF.
func TestDetachedRequestClosesAfterDone1768(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			rows := rows1768()
			_, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				for _, r := range rows {
					if r.method == "HEAD" {
						s.HEAD("/"+r.name, r.h)
					} else {
						s.GET("/"+r.name, r.h)
					}
				}
			})
			for _, r := range rows {
				t.Run(r.name, func(t *testing.T) {
					t.Parallel()
					method, version := r.method, r.version
					if method == "" {
						method = "GET"
					}
					if version == "" {
						version = "1.1"
					}
					conn := dial1768(t, addr)
					send1768(t, conn, method+" /"+r.name+" HTTP/"+version+"\r\nHost: x\r\n"+r.header+"\r\n")
					raw, closed, err := untilEOF1768(conn, closeBound1768)
					if !closed {
						t.Fatalf("the connection was not closed cleanly after done: %v; got %q", err, raw)
					}
					a := parse1768(t, method, raw)
					status := r.status
					if status == 0 {
						status = 200
					}
					if a.final.StatusCode != status || a.body != r.body {
						t.Errorf("status %d body %q, want %d %q", a.final.StatusCode, a.body, status, r.body)
					}
					if r.before && a.final.Header.Get("X-Before") != "1768" {
						t.Errorf("the header set before Detach is missing: %q", raw)
					}
					if r.saysClose && !a.final.Close {
						t.Errorf("the head does not say Connection: close: %q", raw)
					}
					for _, i := range a.interim {
						if i.Header.Get("Connection") != "" {
							t.Errorf("an interim head carries Connection: %q", raw)
						}
					}
				})
			}
		})
	}
}

// TestDetachedNothingAfterAStreamedResponse1768: the empty answer of a detached
// request that wrote nothing is not held back by the body count of the
// connection's earlier streamed response.
func TestDetachedNothingAfterAStreamedResponse1768(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			_, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				s.GET("/s", func(c *celeris.Context) error {
					_, err := c.StreamWriter().Write([]byte("first"))
					return err
				})
				s.GET("/n", func(c *celeris.Context) error { c.Detach()(); return nil })
			})
			conn := dial1768(t, addr)
			br := bufio.NewReader(conn)
			_ = conn.SetReadDeadline(time.Now().Add(closeBound1768))
			for _, path := range []string{"/s", "/n"} {
				send1768(t, conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
				r, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatalf("%s: %v", path, err)
				}
				if _, err := io.ReadAll(r.Body); err != nil || r.StatusCode != 200 {
					t.Fatalf("%s: status %d, %v", path, r.StatusCode, err)
				}
			}
			if _, err := br.ReadByte(); err != io.EOF {
				t.Errorf("after the detached request: %v, want EOF", err)
			}
		})
	}
}

// TestDetachedConnectionNotClosedWhileOwned1768: nothing is closed before done,
// however long the goroutine takes after the handler returned.
func TestDetachedConnectionNotClosedWhileOwned1768(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			_, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				s.GET("/late", writing1768(func(_ *celeris.Context, sw *celeris.StreamWriter) {
					_, _ = sw.Write([]byte("one"))
					_ = sw.Flush()
					time.Sleep(openFor1768)
					_, _ = sw.Write([]byte("two"))
				}))
				s.GET("/never", func(c *celeris.Context) error { c.Detach(); return nil })
			})
			late := dial1768(t, addr)
			send1768(t, late, "GET /late HTTP/1.1\r\nHost: x\r\n\r\n")
			never := dial1768(t, addr)
			send1768(t, never, "GET /never HTTP/1.1\r\nHost: x\r\n\r\n")
			raw, closed, err := untilEOF1768(late, openFor1768+closeBound1768)
			if !closed {
				t.Fatalf("late: not closed after done: %v; got %q", err, raw)
			}
			if a := parse1768(t, "GET", raw); a.body != "onetwo" {
				t.Errorf("late: body %q, want onetwo", a.body)
			}
			got, _, err := untilEOF1768(never, 500*time.Millisecond)
			if len(got) != 0 || !stillOpen1768(err) {
				t.Errorf("never done: got %q, %v; want nothing and an open connection", got, err)
			}
		})
	}
}

// TestDetachedOwnConnectionIsLeftAlone1768 (the exception, and Hijack): done
// sends nothing and closes nothing; SetWSIdleDeadline ends it. The upgrade and
// Hijack cells are guards, green without the change. The raw cells that take a
// StreamWriter are not: without it done wrote an HTTP head into the raw stream.
func TestDetachedOwnConnectionIsLeftAlone1768(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			var hijacked atomic.Pointer[net.Conn]
			var hijackErr atomic.Value
			_, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				// take: the handler takes the StreamWriter (see writing1768).
				upgraded := func(take bool, write func(c *celeris.Context, sw *celeris.StreamWriter)) celeris.HandlerFunc {
					return func(c *celeris.Context) error {
						if !c.UpgradeWebSocket(func([]byte) {}) {
							return errors.New("no upgrade")
						}
						done := c.Detach()
						var sw *celeris.StreamWriter
						if take {
							sw = c.StreamWriter()
						}
						go func() {
							defer done()
							write(c, sw)
						}()
						return nil
					}
				}
				raw := func(take bool, write func(sw *celeris.StreamWriter)) celeris.HandlerFunc {
					return func(c *celeris.Context) error {
						done := c.Detach()
						var sw *celeris.StreamWriter
						if take {
							sw = c.StreamWriter()
						}
						go func() {
							defer done()
							w := c.WSRawWriteFn()
							w([]byte("RAW"))
							write(sw)
						}()
						return nil
					}
				}
				nothing := func(*celeris.Context, *celeris.StreamWriter) {}
				s.GET("/upgrade", upgraded(false, nothing))
				s.GET("/upgrade-writer", upgraded(true, nothing))
				s.GET("/upgrade-writer-close", upgraded(true, func(_ *celeris.Context, sw *celeris.StreamWriter) { _ = sw.Close() }))
				s.GET("/raw", raw(false, func(*celeris.StreamWriter) {}))
				s.GET("/raw-writer", raw(true, func(*celeris.StreamWriter) {}))
				s.GET("/raw-writer-close", raw(true, func(sw *celeris.StreamWriter) { _ = sw.Close() }))
				s.GET("/upgrade-deadline", upgraded(false, func(c *celeris.Context, _ *celeris.StreamWriter) {
					c.SetWSIdleDeadline(time.Now().Add(300 * time.Millisecond).UnixNano())
				}))
				s.GET("/hijack", func(c *celeris.Context) error {
					nc, err := c.Hijack()
					if err != nil {
						hijackErr.Store(err.Error())
						return err
					}
					hijacked.Store(&nc)
					done := c.Detach()
					_, _ = nc.Write([]byte("HIJ"))
					done()
					return nil
				})
			})
			for _, tc := range []struct{ path, want string }{
				{"upgrade", ""}, {"upgrade-writer", ""}, {"upgrade-writer-close", ""},
				{"raw", "RAW"}, {"raw-writer", "RAW"}, {"raw-writer-close", "RAW"}, {"hijack", "HIJ"},
			} {
				t.Run(tc.path, func(t *testing.T) {
					if tc.path != "hijack" {
						t.Parallel()
					}
					conn := dial1768(t, addr)
					send1768(t, conn, "GET /"+tc.path+" HTTP/1.1\r\nHost: x\r\n\r\n")
					got, _, err := untilEOF1768(conn, openFor1768)
					if tc.path == "hijack" {
						if why := hijackErr.Load(); why != nil {
							// io_uring with AsyncHandlers refuses Hijack (celeris#539): there
							// is no hijacked connection to leave alone. That cell passes on
							// the refusal, not as a skip; any other refusal is a failure.
							if c.name == "iouring-async" && strings.Contains(why.(string), "celeris#539") {
								return
							}
							t.Fatalf("Hijack: %v", why)
						}
					}
					if string(got) != tc.want || !stillOpen1768(err) {
						t.Errorf("got %q, %v; want %q and an open connection", got, err, tc.want)
					}
				})
			}
			t.Run("upgrade-deadline", func(t *testing.T) {
				conn := dial1768(t, addr)
				send1768(t, conn, "GET /upgrade-deadline HTTP/1.1\r\nHost: x\r\n\r\n")
				got, closed, err := untilEOF1768(conn, closeBound1768)
				if len(got) != 0 || !closed {
					t.Errorf("got %q, %v; want the deadline's close with no byte", got, err)
				}
			})
			if p := hijacked.Load(); p != nil {
				_ = (*p).Close()
			}
		})
	}
}

// bigBody1768 is more than the socket buffers hold, so that bytes are queued in
// the engine when done is called.
const bigBody1768 = 6 << 20

func big1768(done1 chan<- struct{}) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			_ = sw.WriteHeader(200, nil)
			piece := bytes.Repeat([]byte("x"), 64<<10)
			for range bigBody1768 / len(piece) {
				if _, err := sw.Write(piece); err != nil {
					break
				}
			}
			_ = sw.Close()
			done()
			if done1 != nil {
				done1 <- struct{}{}
			}
		}()
		return nil
	}
}

func smallBuffers1768(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	d := net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
		return rc.Control(func(fd uintptr) {
			_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 32<<10)
		})
	}}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*net.TCPConn)
}

func checkBig1768(t *testing.T, raw []byte) {
	t.Helper()
	a := parse1768(t, "GET", raw)
	if len(a.body) != bigBody1768 {
		t.Errorf("body %d bytes, want %d", len(a.body), bigBody1768)
	}
}

// TestDetachedSlowReaderGetsEveryByte1768: a response queued at done reaches a
// client that reads it late, then the connection is closed; so also with
// WriteTimeout -1, and when the client sends a second request while the response
// is going out (dropped, as behind any Connection: close, not a cut).
func TestDetachedSlowReaderGetsEveryByte1768(t *testing.T) {
	for _, c := range cells1768() {
		for _, v := range []struct {
			name     string
			wt       time.Duration
			pipeline bool
		}{{"late", 0, false}, {"late-no-write-timeout", -1, false}, {"pipelined-mid-response", 0, true}} {
			t.Run(c.name+"/"+v.name, func(t *testing.T) {
				doneCalled := make(chan struct{}, 1)
				_, addr := start1768(t, c, celeris.Config{WriteTimeout: v.wt, SocketSendBuf: 32 << 10}, func(s *celeris.Server) {
					s.GET("/big", big1768(doneCalled))
				})
				conn := smallBuffers1768(t, addr)
				send1768(t, conn, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
				select {
				case <-doneCalled:
				case <-time.After(20 * time.Second):
					t.Fatal("done was not called")
				}
				// Longer than any sweep period and than the 1 s grace of an
				// expired idle deadline.
				time.Sleep(openFor1768)
				var first []byte
				if v.pipeline {
					first = make([]byte, 4096)
					_ = conn.SetReadDeadline(time.Now().Add(closeBound1768))
					if _, err := io.ReadFull(conn, first); err != nil {
						t.Fatal(err)
					}
					send1768(t, conn, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
					time.Sleep(500 * time.Millisecond)
				}
				raw, closed, err := untilEOF1768(conn, 30*time.Second)
				raw = append(first, raw...)
				if !closed {
					t.Fatalf("not closed cleanly: %v after %d bytes", err, len(raw))
				}
				checkBig1768(t, raw)
			})
		}
	}
}

// TestDetachedStoppedReaderIsCut1768: a client that reads nothing is closed by
// the closing drain's bound (WriteTimeout). A guard: the stall bound of a
// detached stream closes it without the change too.
func TestDetachedStoppedReaderIsCut1768(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			gone := make(chan struct{}, 4)
			_, addr := start1768(t, c, celeris.Config{WriteTimeout: time.Second, SocketSendBuf: 32 << 10,
				OnDisconnect: func(string) { gone <- struct{}{} }}, func(s *celeris.Server) {
				s.GET("/big", big1768(nil))
			})
			conn := smallBuffers1768(t, addr)
			send1768(t, conn, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
			select {
			case <-gone:
			case <-time.After(20 * time.Second):
				t.Fatal("a client that reads nothing was never closed")
			}
		})
	}
}

// TestDetachedPeerFINWithTheRequest1768: the client half-closes with its
// request. On epoll (adaptive starts on it) the server still answers, closes
// once done was called, and reports the disconnect; without celeris#1768 the
// socket stayed in CLOSE_WAIT. io_uring closes the connection at the peer's
// FIN, before the goroutine writes, so the client gets nothing: that is as it
// was, and asserted here so that a change to it is seen.
func TestDetachedPeerFINWithTheRequest1768(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			gone := make(chan struct{}, 4)
			_, addr := start1768(t, c, celeris.Config{OnDisconnect: func(string) { gone <- struct{}{} }}, func(s *celeris.Server) {
				s.GET("/d", writing1768(func(c *celeris.Context, sw *celeris.StreamWriter) {
					time.Sleep(200 * time.Millisecond)
					stream1768("hello", true)(c, sw)
				}))
			})
			conn := dial1768(t, addr)
			raw, err := conn.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			// Corked, so that the FIN rides the request's own segment.
			_ = raw.Control(func(fd uintptr) { _ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_CORK, 1) })
			send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
			if err := conn.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			got, closed, err := untilEOF1768(conn, closeBound1768)
			if !closed {
				t.Fatalf("not closed: %v; got %q", err, got)
			}
			if c.eng == celeris.IOUring {
				if len(got) != 0 {
					t.Errorf("io_uring answered a request sent with its FIN with %q, want nothing as before", got)
				}
			} else if a := parse1768(t, "GET", got); a.body != "hello" {
				t.Errorf("body %q, want hello", a.body)
			}
			select {
			case <-gone:
			case <-time.After(closeBound1768):
				t.Fatal("the server did not close its socket: no OnDisconnect (CLOSE_WAIT)")
			}
		})
	}
}

// serverFD1768 is the descriptor of the server's end of the connection from
// clientPort: the server runs in this process.
func serverFD1768(t *testing.T, serverPort, clientPort int) (int, bool) {
	t.Helper()
	var inode string
	for _, f := range []string{"/proc/self/net/tcp", "/proc/self/net/tcp6"} {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			fl := strings.Fields(line)
			if len(fl) > 9 && fl[3] == "01" && strings.HasSuffix(fl[1], fmt.Sprintf(":%04X", serverPort)) &&
				strings.HasSuffix(fl[2], fmt.Sprintf(":%04X", clientPort)) {
				inode = fl[9]
			}
		}
	}
	if inode == "" {
		return 0, false
	}
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if l, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && l == "socket:["+inode+"]" {
			n, err := strconv.Atoi(e.Name())
			return n, err == nil
		}
	}
	return 0, false
}

// dialOnto1768 dials so that the server's end of the new connection gets the
// free descriptor want: every free number up to it is filled, and the one at
// want is given back only after the client's own socket exists. The server
// accepts later (TCP_DEFER_ACCEPT: with the request), so the fillers stay until
// release is called.
func dialOnto1768(addr string, want int) (conn net.Conn, release func(), err error) {
	var fill []*os.File
	release = func() {
		for _, f := range fill {
			_ = f.Close()
		}
		fill = nil
	}
	var held *os.File
	for held == nil {
		f, err := os.Open(os.DevNull)
		if err != nil {
			release()
			return nil, release, err
		}
		switch n := int(f.Fd()); {
		case n < want:
			fill = append(fill, f)
		case n == want:
			held = f
		default:
			_ = f.Close()
			release()
			return nil, release, fmt.Errorf("descriptor %d is not free yet", want)
		}
	}
	d := net.Dialer{Control: func(string, string, syscall.RawConn) error { return held.Close() }}
	conn, err = d.Dial("tcp", addr)
	if err != nil {
		release()
	}
	return conn, release, err
}

// TestDetachedDoneAfterTheFDWasReused1768: the peer resets before done, the
// server closes, a new connection is accepted on the very same descriptor, and
// done then neither closes nor writes on it. A guard: green without the change.
func TestDetachedDoneAfterTheFDWasReused1768(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			release, returned := make(chan struct{}), make(chan struct{})
			gone := make(chan struct{}, 64)
			_, addr := start1768(t, c, celeris.Config{OnDisconnect: func(string) { gone <- struct{}{} }}, func(s *celeris.Server) {
				s.GET("/d", func(c *celeris.Context) error {
					done := c.Detach()
					go func() {
						<-release
						done()
						close(returned)
					}()
					return nil
				})
				s.GET("/k", func(c *celeris.Context) error { return c.String(200, "ok") })
			})
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				t.Fatal(err)
			}
			serverPort, _ := strconv.Atoi(port)
			first := dial1768(t, addr)
			send1768(t, first, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
			time.Sleep(200 * time.Millisecond)
			firstFD, ok := serverFD1768(t, serverPort, first.LocalAddr().(*net.TCPAddr).Port)
			if !ok {
				t.Fatal("the server's descriptor of the first connection was not found")
			}
			_ = first.SetLinger(0)
			_ = first.Close()
			select {
			case <-gone:
			case <-time.After(closeBound1768):
				t.Fatal("the server did not close the reset connection before done")
			}
			var second net.Conn
			var br *bufio.Reader
			get := func() {
				_ = second.SetDeadline(time.Now().Add(closeBound1768))
				send1768(t, second, "GET /k HTTP/1.1\r\nHost: x\r\n\r\n")
				r, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatalf("the new connection: %v", err)
				}
				if b, err := io.ReadAll(r.Body); err != nil || string(b) != "ok" || r.Close {
					t.Fatalf("the new connection: %q %v close=%v", b, err, r.Close)
				}
			}
			var tried []string
			for range 20 {
				time.Sleep(20 * time.Millisecond)
				conn, release, err := dialOnto1768(addr, firstFD)
				if err != nil {
					tried = append(tried, err.Error())
					continue
				}
				second, br = conn, bufio.NewReader(conn)
				get()
				got, ok := serverFD1768(t, serverPort, conn.LocalAddr().(*net.TCPAddr).Port)
				release()
				if ok && got == firstFD {
					break
				}
				tried = append(tried, fmt.Sprintf("accepted on %d (found %t)", got, ok))
				_ = conn.Close()
				second = nil
			}
			if second == nil {
				t.Fatalf("no connection was accepted on descriptor %d again: %v", firstFD, tried)
			}
			defer func() { _ = second.Close() }()
			close(release)
			<-returned
			time.Sleep(openFor1768)
			get()
		})
	}
}

// TestDetachedClosingAtShutdown1768: a response still going out after done
// reaches its reader although Shutdown begins meanwhile.
func TestDetachedClosingAtShutdown1768(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			doneCalled := make(chan struct{}, 1)
			s, addr := start1768(t, c, celeris.Config{SocketSendBuf: 32 << 10, ShutdownTimeout: 20 * time.Second}, func(s *celeris.Server) {
				s.GET("/big", big1768(doneCalled))
			})
			conn := smallBuffers1768(t, addr)
			send1768(t, conn, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
			select {
			case <-doneCalled:
			case <-time.After(20 * time.Second):
				t.Fatal("done was not called")
			}
			time.Sleep(openFor1768)
			stopped := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				stopped <- s.Shutdown(ctx)
			}()
			time.Sleep(200 * time.Millisecond)
			raw, closed, err := untilEOF1768(conn, 30*time.Second)
			if !closed {
				t.Errorf("not closed cleanly: %v after %d bytes", err, len(raw))
			} else {
				checkBig1768(t, raw)
			}
			select {
			case <-stopped:
			case <-time.After(30 * time.Second):
				t.Fatal("Shutdown did not return")
			}
		})
	}
}

// TestDetachedNextRequestOfAClientSucceeds1768: a client that pools its
// connections (net/http) sends a POST right after a detached GET. The GET's head
// says Connection: close, so the POST goes on a new connection; without that it
// went out on the old one, which the server closed on it.
func TestDetachedNextRequestOfAClientSucceeds1768(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			_, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				s.GET("/d", writing1768(stream1768("hello", true)))
				s.POST("/p", func(c *celeris.Context) error { return c.String(200, "posted") })
			})
			tr := &http.Transport{}
			defer tr.CloseIdleConnections()
			cl := &http.Client{Transport: tr, Timeout: closeBound1768}
			for i := range 5 {
				r, err := cl.Get("http://" + addr + "/d")
				if err != nil {
					t.Fatalf("GET %d: %v", i, err)
				}
				b, err := io.ReadAll(r.Body)
				_ = r.Body.Close()
				if err != nil || string(b) != "hello" {
					t.Fatalf("GET %d: %q, %v", i, b, err)
				}
				r, err = cl.Post("http://"+addr+"/p", "text/plain", strings.NewReader("x"))
				if err != nil {
					t.Fatalf("POST %d right after the detached GET: %v", i, err)
				}
				b, err = io.ReadAll(r.Body)
				_ = r.Body.Close()
				if err != nil || string(b) != "posted" {
					t.Fatalf("POST %d: %q, %v", i, b, err)
				}
			}
		})
	}
}

// TestDetachedH2CKeepsTheConnection1768: an h2c stream has no detach hook, so
// done closes nothing: the next request is served on the same connection. A
// guard.
func TestDetachedH2CKeepsTheConnection1768(t *testing.T) {
	cells := append([]cell1768{{name: "std", eng: celeris.Std}}, cells1768()...)
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			cfg := celeris.Config{Engine: c.eng, AsyncHandlers: c.async, Protocol: celeris.H2C, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second}
			if c.eng != celeris.Std {
				cfg.Workers = 2
			}
			s := celeris.New(cfg)
			s.GET("/n", func(c *celeris.Context) error { c.Detach()(); return nil })
			ctx, cancel := context.WithCancel(context.Background())
			sdone := make(chan error, 1)
			go func() { sdone <- s.StartWithContext(ctx) }()
			defer cancel()
			for i := 0; s.Addr() == nil; i++ {
				select {
				case err := <-sdone:
					t.Skipf("engine %s did not start here: %v", c.name, err)
				default:
				}
				if i > 600 {
					t.Fatal("no listener")
				}
				time.Sleep(5 * time.Millisecond)
			}
			tr := &http.Transport{Protocols: new(http.Protocols)}
			tr.Protocols.SetUnencryptedHTTP2(true)
			defer tr.CloseIdleConnections()
			for i := range 3 {
				var reused bool
				trace := &httptrace.ClientTrace{GotConn: func(g httptrace.GotConnInfo) { reused = g.Reused }}
				rctx, rcancel := context.WithTimeout(httptrace.WithClientTrace(context.Background(), trace), closeBound1768)
				req, _ := http.NewRequestWithContext(rctx, "GET", "http://"+s.Addr().String()+"/n", nil)
				r, err := tr.RoundTrip(req)
				if err != nil {
					rcancel()
					t.Fatalf("request %d: %v", i, err)
				}
				_, _ = io.ReadAll(r.Body)
				_ = r.Body.Close()
				rcancel()
				if r.ProtoMajor != 2 || r.StatusCode != 200 || (i > 0 && !reused) {
					t.Fatalf("request %d: HTTP/%d status %d reused=%v", i, r.ProtoMajor, r.StatusCode, reused)
				}
				time.Sleep(openFor1768)
			}
		})
	}
}

// TestDetachedStdKeepsTheConnection1768: std serves the next request on the same
// connection after done, as before. A guard.
func TestDetachedStdKeepsTheConnection1768(t *testing.T) {
	_, addr := start1768(t, cell1768{name: "std", eng: celeris.Std}, celeris.Config{}, func(s *celeris.Server) {
		s.GET("/n", func(c *celeris.Context) error { c.Detach()(); return nil })
	})
	conn := dial1768(t, addr)
	br := bufio.NewReader(conn)
	for i := range 2 {
		_ = conn.SetDeadline(time.Now().Add(closeBound1768))
		send1768(t, conn, "GET /n HTTP/1.1\r\nHost: x\r\n\r\n")
		r, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if _, err := io.ReadAll(r.Body); err != nil || r.StatusCode != 200 || r.Close || strings.EqualFold(r.Header.Get("Connection"), "close") {
			t.Fatalf("request %d: status %d close=%v %v", i, r.StatusCode, r.Close, err)
		}
	}
}
