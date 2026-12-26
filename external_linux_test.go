//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/middleware/sse"
	"github.com/goceleris/celeris/middleware/websocket"
)

// ---- from detach_close_1768_linux_test.go ----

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

// ---- from detach_write_inflight_linux_test.go ----

// celeris#1577: the handler takes its StreamWriter, starts a goroutine that
// writes, and then calls Detach. On epoll, io_uring and Adaptive over HTTP/1 the
// goroutine could be inside StreamWriter.Write while Detach switched the
// connection's write hook, error query and chunk scratch: a data race, and a stale
// pre-Detach append beside the guarded one. These tests run that order against
// the real engines, under the race detector in CI, and check the bytes the client
// receives: every record once, in order.
//
//   - HTTP/1, three engines, the handler on the event loop and on the dispatch
//     goroutine (a route marked Async), two shapes: small records written flat
//     out across the Detach (the goroutine is inside Write when Detach runs), and
//     12 MiB written in 1 MiB chunks with Detach called as the first chunk begins.
//   - HTTP/2 (h2c), the same three engines: the 12 MiB shape, with the writer
//     parked on the peer's flow-control window when Detach runs. Stream.OnDetach
//     is installed for HTTP/1 only, so Detach swaps nothing there; the test shows
//     it is also safe.
//
// An engine the kernel cannot run is skipped, or fails under
// CELERIS_REQUIRE_IOURING_WORKERS=1 (the convention of the io_uring tests).

type dw1577Engine struct {
	name string
	eng  celeris.EngineType
}

var dw1577Engines = []dw1577Engine{
	{"epoll", celeris.Epoll},
	{"iouring", celeris.IOUring},
	{"adaptive", celeris.Adaptive},
}

// dw1577Start starts a native engine with the routes of the test and returns its
// address.
func dw1577Start(t *testing.T, e dw1577Engine, proto celeris.Protocol, async bool, routes func(*celeris.Server)) string {
	t.Helper()
	cfg := celeris.Config{Engine: e.eng, Protocol: proto, Addr: "127.0.0.1:0", WriteTimeout: -1,
		ShutdownTimeout: 5 * time.Second, Workers: 2, AsyncHandlers: async}
	s := celeris.New(cfg)
	routes(s)
	ctx, cancel := context.WithCancel(context.Background())
	sdone := make(chan error, 1)
	go func() { sdone <- s.StartWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-sdone:
		case <-time.After(20 * time.Second):
			t.Error("the server did not stop within 20 s of its context ending")
		}
	})
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-sdone:
			if e.eng == celeris.Epoll {
				t.Fatalf("the epoll engine did not start on linux: %v", err)
			}
			if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
				t.Fatalf("%s engine did not start: %v (CELERIS_REQUIRE_IOURING_WORKERS=1 forbids skipping)", e.name, err)
			}
			t.Skipf("%s engine did not start here: %v", e.name, err)
		default:
		}
		if a := s.Addr(); a != nil {
			return a.String()
		}
	}
	t.Fatal("no listener within 15 s")
	return ""
}

const dw1577Rec = 1024 // bytes of one record of the flat-out shape

// dw1577Record is record seq: its number in the first 8 bytes, then a filler that
// depends on it, so that a lost, repeated or shifted byte is found.
func dw1577Record(buf []byte, seq uint64) []byte {
	binary.BigEndian.PutUint64(buf, seq)
	for i := 8; i < len(buf); i++ {
		buf[i] = byte(seq) + byte(i)
	}
	return buf
}

type dw1577Result struct {
	wrote    int64 // records or MiB the writer finished
	werr     error
	panicked any
	detachAt time.Duration
}

func TestDetachWithAWriteInFlightHTTP1Native1577(t *testing.T) {
	for _, e := range dw1577Engines {
		for _, async := range []bool{false, true} {
			for _, shape := range []string{"flat", "12MiB"} {
				name := fmt.Sprintf("%s/h1/async=%v/%s", e.name, async, shape)
				t.Run(name, func(t *testing.T) { dw1577H1(t, e, async, shape) })
			}
		}
	}
}

func dw1577H1(t *testing.T, e dw1577Engine, async bool, shape string) {
	res := make(chan dw1577Result, 1)
	addr := dw1577Start(t, e, celeris.HTTP1, async, func(s *celeris.Server) {
		r := s.GET("/s", func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, [][2]string{{"content-type", "application/octet-stream"}}); err != nil {
				return err
			}
			var wrote atomic.Int64
			var stop atomic.Bool
			started := make(chan struct{})
			wdone := make(chan dw1577Result, 1)
			go func() {
				var w dw1577Result
				defer func() {
					if p := recover(); p != nil {
						w.panicked = p
					}
					wdone <- w
				}()
				if shape == "12MiB" {
					chunk := make([]byte, 1<<20)
					close(started)
					for k := range 12 {
						for i := range chunk {
							chunk[i] = byte(k)
						}
						if _, w.werr = sw.Write(chunk); w.werr != nil {
							return
						}
						wrote.Add(1)
					}
					return
				}
				rec := make([]byte, dw1577Rec)
				close(started)
				for seq := uint64(0); !stop.Load(); seq++ {
					if _, w.werr = sw.Write(dw1577Record(rec, seq)); w.werr != nil {
						return
					}
					wrote.Add(1)
				}
			}()
			<-started
			if shape == "flat" {
				// the goroutine is in the middle of its stream when Detach runs
				for dl := time.Now().Add(10 * time.Second); wrote.Load() < 20 && time.Now().Before(dl); {
					runtime.Gosched()
				}
			}
			t0 := time.Now()
			done := c.Detach()
			dd := time.Since(t0)
			if shape == "flat" {
				for post, dl := wrote.Load()+500, time.Now().Add(10*time.Second); wrote.Load() < post && time.Now().Before(dl); {
					runtime.Gosched()
				}
				stop.Store(true)
			}
			var w dw1577Result
			select {
			case w = <-wdone:
			case <-time.After(30 * time.Second):
				w.werr = fmt.Errorf("the writer did not finish in 30 s")
			}
			w.wrote = wrote.Load()
			w.detachAt = dd
			if w.werr == nil {
				_ = sw.Close()
			}
			done()
			res <- w
			return nil
		})
		if async {
			r.Async()
		}
	})

	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(40 * time.Second))
	_, _ = conn.Write([]byte("GET /s HTTP/1.1\r\nHost: x\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, rerr := io.ReadAll(resp.Body)
	var w dw1577Result
	select {
	case w = <-res:
	case <-time.After(30 * time.Second):
		t.Fatal("the handler did not finish")
	}
	t.Logf("%s: Detach took %v; the writer finished %d writes, err=%v panic=%v; the client read %d bytes err=%v",
		e.name, w.detachAt.Round(time.Microsecond), w.wrote, w.werr, w.panicked, len(body), rerr)
	if w.panicked != nil {
		t.Fatalf("the writer panicked: %v", w.panicked)
	}
	if w.werr != nil {
		t.Fatalf("the writer failed: %v", w.werr)
	}
	if rerr != nil {
		t.Fatalf("the client read failed after %d bytes: %v", len(body), rerr)
	}
	if shape == "12MiB" {
		if len(body) != 12<<20 {
			t.Fatalf("the client read %d bytes, want %d", len(body), 12<<20)
		}
		for k := range 12 {
			if body[k<<20] != byte(k) || body[(k+1)<<20-1] != byte(k) {
				t.Fatalf("chunk %d of the body is not what was written (lost or repeated bytes)", k)
			}
		}
		return
	}
	if len(body) != int(w.wrote)*dw1577Rec {
		t.Fatalf("the client read %d bytes, the writer wrote %d records of %d (lost or repeated bytes)", len(body), w.wrote, dw1577Rec)
	}
	want := make([]byte, dw1577Rec)
	for seq := uint64(0); seq < uint64(w.wrote); seq++ {
		if !bytes.Equal(body[seq*dw1577Rec:(seq+1)*dw1577Rec], dw1577Record(want, seq)) {
			t.Fatalf("record %d is not where it belongs (lost, repeated or torn bytes)", seq)
		}
	}
}

// The same order on native HTTP/2: the writer is parked on the client's
// flow-control window (the client reads nothing for a while) when Detach runs.
func TestDetachAfterTakingTheWriterWhileAWriteIsParkedH2CNative1577(t *testing.T) {
	for _, e := range dw1577Engines {
		t.Run(e.name+"/h2c", func(t *testing.T) { dw1577H2C(t, e) })
	}
}

func dw1577H2C(t *testing.T, e dw1577Engine) {
	const chunks = 12 // MiB: more than the client's windows, so the write parks
	res := make(chan dw1577Result, 1)
	addr := dw1577Start(t, e, celeris.H2C, true, func(s *celeris.Server) {
		s.GET("/s", func(c *celeris.Context) error {
			sw := c.StreamWriter()
			_ = sw.WriteHeader(200, [][2]string{{"content-type", "application/octet-stream"}})
			_ = sw.Flush()
			wdone := make(chan dw1577Result, 1)
			go func() {
				var w dw1577Result
				defer func() {
					if p := recover(); p != nil {
						w.panicked = p
					}
					wdone <- w
				}()
				chunk := make([]byte, 1<<20)
				for k := range chunks {
					for i := range chunk {
						chunk[i] = byte(k)
					}
					if _, w.werr = sw.Write(chunk); w.werr != nil {
						return
					}
					w.wrote++
				}
				w.werr = sw.Flush()
			}()
			time.Sleep(300 * time.Millisecond) // the write is inside Write, parked on the window
			t0 := time.Now()
			done := c.Detach()
			dd := time.Since(t0)
			var w dw1577Result
			select {
			case w = <-wdone:
			case <-time.After(30 * time.Second):
				w.werr = fmt.Errorf("the writer did not finish in 30 s")
			}
			w.detachAt = dd
			if w.werr == nil {
				_ = sw.Close()
			}
			done()
			res <- w
			return nil
		})
	})
	tr := &http.Transport{}
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetUnencryptedHTTP2(true)
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: 40 * time.Second}).Get("http://" + addr + "/s")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second) // reads nothing
	body, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var w dw1577Result
	select {
	case w = <-res:
	case <-time.After(30 * time.Second):
		t.Fatal("the handler did not finish")
	}
	t.Logf("%s h2c: Detach took %v; the writer finished %d MiB, err=%v panic=%v; the client read %d bytes err=%v",
		e.name, w.detachAt.Round(time.Millisecond), w.wrote, w.werr, w.panicked, len(body), rerr)
	if w.panicked != nil {
		t.Fatalf("the writer panicked: %v", w.panicked)
	}
	if w.werr != nil || w.wrote != chunks {
		t.Fatalf("the write did not complete: %d of %d MiB, err=%v", w.wrote, chunks, w.werr)
	}
	if rerr != nil || len(body) != chunks<<20 {
		t.Fatalf("the client read %d bytes of %d, err=%v", len(body), chunks<<20, rerr)
	}
	for k := range chunks {
		if body[k<<20] != byte(k) || body[(k+1)<<20-1] != byte(k) {
			t.Fatalf("chunk %d of the body is not what was written", k)
		}
	}
}

// ---- from halfclose_1855_linux_test.go ----

// celeris#1855: a client that half-closes (a FIN: it has finished sending) is
// still reading. What it is owed is sent whole, then the connection is closed,
// as io_uring and std do. A connection that is owed nothing closes at once, a
// reset ends it at once, a client that takes nothing is bounded by
// WriteTimeout, and a detached request that is not done is ended by the read
// end as before (celeris#1800).
//
//	go test -race -count=1 -run 1855 .

const (
	body1855    = 8 << 20
	sendBuf1855 = 256 << 10
	// heldPieces1855 is how many 64 KiB pieces /held-stream writes.
	heldPieces1855 = 16
	// wait1855 is how long a FIN is given to reach the server, and how long a
	// handler that must still be running when it does is held.
	wait1855 = 300 * time.Millisecond
)

// rig1855 is a server with the routes of these tests.
type rig1855 struct {
	s            *celeris.Server
	addr         string
	entered      chan string // a handler that has started to write, or to wait
	finished     chan struct{}
	marked       chan (<-chan struct{}) // of a detached request: its close mark
	disconnected atomic.Int32
	release      chan struct{}
	goOn         chan struct{} // closed once a held stream may write on
}

func start1855(t *testing.T, c cell1768, writeTimeout time.Duration) *rig1855 {
	t.Helper()
	r := &rig1855{entered: make(chan string, 64), finished: make(chan struct{}, 64), release: make(chan struct{}), marked: make(chan (<-chan struct{}), 8), goOn: make(chan struct{})}
	free := sync.OnceFunc(func() { close(r.release) })
	note := func(path string) {
		select {
		case r.entered <- path:
		default:
		}
	}
	// stream writes n bytes through sw.
	stream := func(sw *celeris.StreamWriter, n int) {
		if err := sw.WriteHeader(200, nil); err != nil {
			return
		}
		piece := make([]byte, 64<<10)
		for ; n > 0; n -= len(piece) {
			if _, err := sw.Write(piece[:min(n, len(piece))]); err != nil {
				return
			}
		}
	}
	// detached answers a detached request: body bytes, then done, or, if open,
	// done only when the test ends.
	detached := func(cx *celeris.Context, open bool) error {
		done := cx.Detach()
		sw := cx.StreamWriter()
		select {
		case r.marked <- celeris.CloseMarkedForTest1855(cx):
		default:
		}
		over := make(chan struct{})
		go func() {
			defer close(over)
			n := body1855
			if open {
				n = 1 << 10
			}
			note(cx.Path())
			stream(sw, n)
			if open {
				<-r.release
			}
			_ = sw.Close()
			done()
			r.finished <- struct{}{}
		}()
		if c.eng == celeris.Std {
			<-over // on std a detached response ends when the handler returns
		}
		return nil
	}
	cfg := celeris.Config{
		SocketSendBuf: sendBuf1855, WriteTimeout: writeTimeout,
		OnDisconnect: func(string) { r.disconnected.Add(1) },
	}
	r.s, r.addr = start1768(t, c, cfg, func(s *celeris.Server) {
		g := s.Group("")
		if c.async {
			// With AsyncHandlers alone a route runs inline until a timed run of
			// it blocks.
			g.Async()
		}
		g.GET("/blob", func(cx *celeris.Context) error {
			note("/blob")
			return cx.Blob(200, "application/octet-stream", make([]byte, body1855))
		})
		g.GET("/half", func(cx *celeris.Context) error {
			note("/half")
			return cx.Blob(200, "application/octet-stream", make([]byte, 3<<19))
		})
		g.GET("/slow-handler", func(cx *celeris.Context) error {
			note("/slow-handler")
			time.Sleep(2 * wait1855)
			return cx.Blob(200, "application/octet-stream", make([]byte, body1855))
		})
		g.GET("/stream", func(cx *celeris.Context) error {
			sw := cx.StreamWriter()
			note("/stream")
			stream(sw, body1855)
			return sw.Close()
		})
		g.GET("/held-stream", func(cx *celeris.Context) error {
			sw := cx.StreamWriter()
			if err := sw.WriteHeader(200, nil); err != nil {
				return err
			}
			piece := make([]byte, 64<<10)
			for i := range heldPieces1855 {
				if i == 1 {
					note("/held-stream")
					<-r.goOn
				}
				if _, err := sw.Write(piece); err != nil {
					return err
				}
			}
			return sw.Close()
		})
		g.GET("/detached", func(cx *celeris.Context) error { return detached(cx, false) })
		g.GET("/open", func(cx *celeris.Context) error { return detached(cx, true) })
		g.GET("/late-detach", func(cx *celeris.Context) error {
			note("/late-detach")
			time.Sleep(2 * wait1855)
			return detached(cx, true)
		})
		g.GET("/small", func(cx *celeris.Context) error { return cx.String(200, "ok") })
		g.GET("/sleep", func(cx *celeris.Context) error {
			note("/sleep")
			time.Sleep(1200 * time.Millisecond)
			return cx.String(200, "ok")
		})
		g.GET("/small-slow", func(cx *celeris.Context) error {
			note("/small-slow")
			time.Sleep(50 * time.Millisecond)
			return cx.String(200, "ok")
		})
	})
	t.Cleanup(free) // before the server's own cleanup
	return r
}

func (r *rig1855) dial(t *testing.T, requests ...string) *net.TCPConn {
	t.Helper()
	conn := dial1768(t, r.addr)
	var b strings.Builder
	for _, path := range requests {
		b.WriteString("GET " + path + " HTTP/1.1\r\nHost: x\r\n\r\n")
	}
	send1768(t, conn, b.String())
	return conn
}

func (r *rig1855) await(t *testing.T) {
	t.Helper()
	select {
	case <-r.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no handler started")
	}
}

func halfClose1855(t *testing.T, conn *net.TCPConn) {
	t.Helper()
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
}

// read1855 reads one response; n is its body length and err why it ended early.
// rate, if set, is the reader's pace in bytes per second.
func read1855(br *bufio.Reader, rate int) (n int, err error) {
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	buf := make([]byte, 32<<10)
	start := time.Now()
	for {
		m, rerr := resp.Body.Read(buf)
		n += m
		if rerr == io.EOF {
			return n, nil
		}
		if rerr != nil {
			return n, rerr
		}
		if rate > 0 {
			time.Sleep(time.Until(start.Add(time.Duration(n) * time.Second / time.Duration(rate))))
		}
	}
}

// wantWhole1855 reads one response of want bytes for every entry, then the end
// of the connection.
func wantWhole1855(t *testing.T, conn net.Conn, rate int, want ...int) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	br := bufio.NewReader(conn)
	for i, size := range want {
		if n, err := read1855(br, rate); n != size || err != nil {
			t.Fatalf("response %d: %d of %d bytes, %v; want it whole", i+1, n, size, err)
		}
	}
	if b, err := br.ReadByte(); err != io.EOF {
		t.Errorf("after the response: %q, %v; want the connection closed", b, err)
	}
}

// endsWithin1855 reads conn to its end, which must come within bound.
func endsWithin1855(t *testing.T, conn net.Conn, bound time.Duration) {
	t.Helper()
	start := time.Now()
	_ = conn.SetReadDeadline(start.Add(bound))
	_, err := io.Copy(io.Discard, conn)
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Errorf("the connection was still open %v on", bound)
	}
}

func (r *rig1855) disconnectsOnce(t *testing.T, bound time.Duration) {
	t.Helper()
	for dl := time.Now().Add(bound); r.disconnected.Load() == 0 && time.Now().Before(dl); {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if n := r.disconnected.Load(); n != 1 {
		t.Errorf("OnDisconnect ran %d times, want once", n)
	}
}

// noneActive waits for the engine to count no connection: each was taken off
// the count once.
func (r *rig1855) noneActive(t *testing.T) {
	t.Helper()
	var n int64
	for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(10 * time.Millisecond) {
		info := r.s.EngineInfo()
		if info == nil {
			return
		}
		if n = info.Metrics.ActiveConnections; n == 0 {
			return
		}
	}
	t.Errorf("the engine counts %d connections", n)
}

func cpu1855() time.Duration {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		return 0
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

func TestHalfCloseSendsWhatIsOwed1855(t *testing.T) {
	cells := append(cells1768(), cell1768{"std", celeris.Std, false})
	for _, c := range cells {
		native := c.eng != celeris.Std
		run := func(name string, on bool, f func(t *testing.T)) {
			if on {
				t.Run(c.name+"/"+name, f)
			}
		}
		// The response is owed when the FIN arrives.
		for _, path := range []string{"/blob", "/stream", "/detached"} {
			run(path[1:], true, func(t *testing.T) {
				r := start1855(t, c, 0)
				conn := r.dial(t, path)
				r.await(t)
				time.Sleep(wait1855)
				halfClose1855(t, conn)
				time.Sleep(wait1855)
				wantWhole1855(t, conn, 0, body1855)
				r.disconnectsOnce(t, 5*time.Second)
			})
		}
		run("detached-fin-just-after-done", true, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/detached")
			if c.eng == celeris.Std {
				r.await(t) // done waits for the client to read
			} else {
				select {
				case <-r.finished:
				case <-time.After(10 * time.Second):
					t.Fatal("done was not called")
				}
				// done only signals: the engine learns of it from the
				// goroutine that waits for it, a moment later, and a FIN read
				// in that moment meets a request not yet done, and closes (a
				// known window). Wait for the mark itself.
				if marked := <-r.marked; marked != nil {
					select {
					case <-marked:
					case <-time.After(10 * time.Second):
						t.Fatal("the request was not marked close-when-sent")
					}
				} else {
					time.Sleep(5 * time.Millisecond)
				}
			}
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			wantWhole1855(t, conn, 0, body1855)
		})
		run("fin-with-the-request", true, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/blob")
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			wantWhole1855(t, conn, 0, body1855)
		})
		run("handler-still-running", true, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/slow-handler")
			r.await(t)
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			wantWhole1855(t, conn, 0, body1855)
			r.disconnectsOnce(t, 5*time.Second)
			r.noneActive(t)
		})
		// A connection left open for its handler costs no CPU meanwhile,
		// alone or with a response before it still going out.
		for _, pipelined := range []bool{false, true} {
			name := "no-spin-while-the-handler-runs"
			if pipelined {
				name += "-pipelined"
			}
			run(name, native, func(t *testing.T) {
				r := start1855(t, c, 30*time.Second)
				paths, want := []string{"/sleep"}, []int{2}
				if pipelined {
					paths, want = []string{"/half", "/sleep"}, []int{3 << 19, 2}
				}
				conn := r.dial(t, paths...)
				for range paths {
					r.await(t)
				}
				halfClose1855(t, conn)
				time.Sleep(100 * time.Millisecond)
				before := cpu1855()
				time.Sleep(800 * time.Millisecond)
				if used := cpu1855() - before; used > 400*time.Millisecond {
					t.Errorf("%v of CPU in 800 ms of a handler that sleeps", used)
				}
				wantWhole1855(t, conn, 0, want...)
				r.disconnectsOnce(t, 5*time.Second)
				r.noneActive(t)
			})
		}
		run("pipelined", true, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/half", "/half")
			r.await(t)
			time.Sleep(wait1855)
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			wantWhole1855(t, conn, 0, 3<<19, 3<<19)
		})
		// Longer in all than WriteTimeout, but never without progress for it.
		run("slow-reader", native, func(t *testing.T) {
			r := start1855(t, c, time.Second)
			conn := r.dial(t, "/blob")
			r.await(t)
			halfClose1855(t, conn)
			wantWhole1855(t, conn, 3<<20, body1855)
		})
		// The client takes nothing: WriteTimeout ends it, and meanwhile the
		// read end costs no CPU.
		run("takes-nothing", native, func(t *testing.T) {
			r := start1855(t, c, 2*time.Second)
			conn := r.dial(t, "/blob")
			r.await(t)
			time.Sleep(wait1855)
			halfClose1855(t, conn)
			time.Sleep(200 * time.Millisecond)
			before := cpu1855()
			time.Sleep(time.Second)
			if used := cpu1855() - before; used > 600*time.Millisecond {
				t.Errorf("%v of CPU in one second beside a half-closed client that takes nothing", used)
			}
			r.disconnectsOnce(t, 10*time.Second)
			endsWithin1855(t, conn, 5*time.Second)
		})
		run("reset-in-the-middle", true, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := r.dial(t, "/blob")
			r.await(t)
			time.Sleep(wait1855)
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			if _, err := io.ReadFull(conn, make([]byte, 64<<10)); err != nil {
				t.Fatal(err)
			}
			_ = conn.SetLinger(0)
			_ = conn.Close()
			r.disconnectsOnce(t, 5*time.Second)
		})
		run("nothing-owed", true, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := r.dial(t, "/small")
			br := bufio.NewReader(conn)
			if n, err := read1855(br, 0); n != 2 || err != nil {
				t.Fatalf("%d bytes, %v", n, err)
			}
			halfClose1855(t, conn)
			endsWithin1855(t, conn, 2*time.Second)
			r.disconnectsOnce(t, 5*time.Second)
		})
		// The known limit: an async handler that streams without Detach and is
		// still running when the FIN arrives has its response cut, as before
		// (epoll, io_uring and Adaptive; celeris#1800). One that has returned,
		// and any handler run inline, is covered above.
		run("limit-async-handler-still-streaming", native && c.async, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/held-stream")
			r.await(t)
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			close(r.goOn)
			_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
			// Cut, and ended: a response that stays open is not the limit.
			switch n, err := read1855(bufio.NewReader(conn), 0); {
			case err == nil:
				t.Errorf("the response arrived whole, %d bytes: the limit is gone, so say so in the release note", n)
			case !errors.Is(err, io.ErrUnexpectedEOF):
				t.Errorf("after %d bytes: %v; want the response cut and ended", n, err)
			}
		})
		// A request that has arrived is answered, however small and whether
		// its handler has started or not: the FIN with the request, or while
		// the handler runs. Many times: which of the two it meets is a race.
		for _, during := range []bool{false, true} {
			name := "small-fin-with-request"
			if during {
				name = "small-fin-during"
			}
			run(name, true, func(t *testing.T) {
				r := start1855(t, c, 0)
				for i := range 20 {
					conn := r.dial(t, "/small-slow")
					if during {
						r.await(t)
					}
					halfClose1855(t, conn)
					_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
					br := bufio.NewReader(conn)
					if n, err := read1855(br, 0); n != 2 || err != nil {
						t.Fatalf("try %d: %d of 2 bytes, %v", i, n, err)
					}
					if _, err := br.ReadByte(); err != io.EOF {
						t.Fatalf("try %d: after the response, %v; want the connection closed", i, err)
					}
					_ = conn.Close()
				}
			})
		}
		run("fin-before-any-request", true, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := dial1768(t, r.addr)
			time.Sleep(wait1855)
			halfClose1855(t, conn)
			endsWithin1855(t, conn, 2*time.Second)
		})
		// The close the dispatch goroutine owes after a read end meets another:
		// a Shutdown, a reset, the WriteTimeout stall bound. The connection is
		// closed once (run these with -race).
		run("read-end-then-shutdown", native && c.async, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := r.dial(t, "/slow-handler")
			r.await(t)
			halfClose1855(t, conn)
			time.Sleep(50 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- r.s.Shutdown(ctx) }()
			wantWhole1855(t, conn, 0, body1855)
			if err := <-done; err != nil {
				t.Errorf("Shutdown: %v", err)
			}
			time.Sleep(200 * time.Millisecond)
			if n := r.disconnected.Load(); n > 1 {
				t.Errorf("OnDisconnect ran %d times", n)
			}
			// ActiveConnections is not asked: what epoll's shutdown() closes
			// is not counted down, this connection or any other.
		})
		run("read-end-then-reset", native && c.async, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := r.dial(t, "/slow-handler")
			r.await(t)
			halfClose1855(t, conn)
			time.Sleep(50 * time.Millisecond)
			_ = conn.SetLinger(0)
			_ = conn.Close()
			r.disconnectsOnce(t, 5*time.Second)
			r.noneActive(t)
		})
		run("read-end-then-stall", native && c.async, func(t *testing.T) {
			r := start1855(t, c, time.Second)
			conn := r.dial(t, "/slow-handler")
			r.await(t)
			halfClose1855(t, conn)
			r.disconnectsOnce(t, 10*time.Second)
			endsWithin1855(t, conn, 5*time.Second)
			r.noneActive(t)
		})
		// celeris#1800: the read end is how a detached request that is not
		// done learns that the client left.
		for _, path := range []string{"/open", "/late-detach"} {
			run(path[1:]+"-not-done", native, func(t *testing.T) {
				r := start1855(t, c, 30*time.Second)
				conn := r.dial(t, path)
				r.await(t)
				if path == "/open" {
					time.Sleep(wait1855)
				}
				halfClose1855(t, conn)
				endsWithin1855(t, conn, 5*time.Second)
				r.disconnectsOnce(t, 5*time.Second)
			})
		}
	}
}

// TestHalfCloseWithH2CUpgrade1855: an h2c upgrade request sent with its FIN.
// Whatever is answered, the connection ends: nothing reports the FIN twice, and
// no timeout but WriteTimeout is set here.
func TestHalfCloseWithH2CUpgrade1855(t *testing.T) {
	const upgrade = "GET /small HTTP/1.1\r\nHost: x\r\nConnection: Upgrade, HTTP2-Settings\r\n" +
		"Upgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAAP__\r\n\r\n"
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			s := celeris.New(celeris.Config{
				Engine: c.eng, AsyncHandlers: c.async, Protocol: celeris.Auto, Addr: "127.0.0.1:0", Workers: 2,
				IdleTimeout: -1, ReadTimeout: -1, WriteTimeout: 30 * time.Second, ShutdownTimeout: 2 * time.Second,
			})
			route := s.GET("/small", func(cx *celeris.Context) error { return cx.String(200, "ok") })
			if c.async {
				route.Async()
			}
			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan error, 1)
			go func() { stopped <- s.StartWithContext(ctx) }()
			t.Cleanup(func() {
				cancel()
				select {
				case <-stopped:
				case <-time.After(20 * time.Second):
					t.Error("server did not stop")
				}
			})
			var addr net.Addr
			for dl := time.Now().Add(10 * time.Second); addr == nil && time.Now().Before(dl); addr = s.Addr() {
				time.Sleep(5 * time.Millisecond)
			}
			if addr == nil {
				t.Fatal("no listener")
			}
			said := map[string]int{}
			for range 20 {
				conn := dial1768(t, addr.String())
				send1768(t, conn, upgrade)
				halfClose1855(t, conn)
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				got, err := io.ReadAll(conn)
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					t.Errorf("the connection was still open 5 s on, after %d bytes", len(got))
					break
				}
				line, _, _ := strings.Cut(string(got), "\r\n")
				said[fmt.Sprintf("%q, stream 1 answered %v", line, strings.Contains(string(got), "ok"))]++
				_ = conn.Close()
			}
			t.Logf("H2C %s: %v", c.name, said)
		})
	}
}

// ---- from hijack_after_read_end_1855_linux_test.go ----

// celeris#1855: the client's FIN is there first, then the handler calls Hijack.
// The connection is the application's from then on: the engine writes not one
// byte to it and closes nothing by its descriptor number, which the kernel
// hands to whoever opens something next. A read end now leaves a connection
// with a request still to be served to that request's goroutine, so it can
// meet a Hijack it did not before.

// pairs1855 are socket pairs opened right after Hijack returned, so that one of
// them takes the number the engine's descriptor had. Whatever is still written
// to that number, or closed by it, lands on them.
type pairs1855 [16][2]int

func (p *pairs1855) open() error {
	for i := range p {
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, 0)
		if err != nil {
			return err
		}
		p[i] = fds
	}
	return nil
}

// untouched fails the test unless every end is open, has nothing to read and
// has not seen its peer end.
func (p *pairs1855) untouched(t *testing.T) {
	t.Helper()
	var buf [64]byte
	for i := range p {
		for _, fd := range p[i] {
			n, err := syscall.Read(fd, buf[:])
			if err != syscall.EAGAIN {
				t.Errorf("descriptor %d, reissued after Hijack: read %d bytes (%q), %v; the engine wrote to it or closed it",
					fd, n, buf[:max(n, 0)], err)
				return
			}
		}
	}
}

func (p *pairs1855) close() {
	for i := range p {
		_ = syscall.Close(p[i][0])
		_ = syscall.Close(p[i][1])
	}
}

func TestHijackAfterReadEndLeavesTheConnectionAlone1855(t *testing.T) {
	// io_uring with AsyncHandlers refuses Hijack (celeris#539), so it has no
	// async cell here. Adaptive runs on epoll.
	cells := []cell1768{
		{"epoll-sync", celeris.Epoll, false}, {"epoll-async", celeris.Epoll, true},
		{"iouring-sync", celeris.IOUring, false},
		{"adaptive-sync", celeris.Adaptive, false}, {"adaptive-async", celeris.Adaptive, true},
	}
	for _, c := range cells {
		// fin-behind-a-request: an earlier request is still being served
		// when the hijacking one and the FIN arrive, so the read end is
		// seen, and left to the goroutine, before Hijack is called. Only a
		// dispatch goroutine can be in that state.
		for _, when := range []string{"fin-with-the-request", "fin-while-the-handler-runs", "fin-behind-a-request"} {
			if when == "fin-behind-a-request" && !c.async {
				continue
			}
			t.Run(c.name+"/"+when, func(t *testing.T) { hijackAfterReadEnd1855(t, c, when) })
		}
	}
}

func hijackAfterReadEnd1855(t *testing.T, c cell1768, when string) {
	var pairs pairs1855
	entered, firstEntered := make(chan struct{}, 1), make(chan struct{}, 1)
	gate, firstGate := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	openFirst := sync.OnceFunc(func() { close(firstGate) })
	free := sync.OnceFunc(func() { close(release) })
	hijacked := make(chan error, 1)
	var writer sync.WaitGroup

	_, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
		g := s.Group("")
		if c.async {
			g.Async()
		}
		g.GET("/first", func(cx *celeris.Context) error {
			firstEntered <- struct{}{}
			<-firstGate
			return cx.String(200, "first")
		})
		g.GET("/hj", func(cx *celeris.Context) error {
			entered <- struct{}{}
			<-gate
			nc, err := cx.Hijack()
			if err == nil {
				err = pairs.open()
			}
			hijacked <- err
			if err != nil {
				return err
			}
			writer.Add(1)
			go func() {
				defer writer.Done()
				_, _ = nc.Write([]byte("mine"))
				<-release
				_ = nc.Close()
			}()
			return nil
		})
	})
	t.Cleanup(func() { openFirst(); openGate(); free(); writer.Wait() }) // before the server's own

	conn := dial1768(t, addr)
	const hj = "GET /hj HTTP/1.1\r\nHost: x\r\n\r\n"
	await := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal("the handler did not start")
		}
	}
	switch when {
	case "fin-with-the-request":
		send1768(t, conn, hj)
		halfClose1855(t, conn)
		await(entered)
	case "fin-while-the-handler-runs":
		send1768(t, conn, hj)
		await(entered)
		halfClose1855(t, conn)
	case "fin-behind-a-request":
		send1768(t, conn, "GET /first HTTP/1.1\r\nHost: x\r\n\r\n")
		await(firstEntered)
		send1768(t, conn, hj)
		halfClose1855(t, conn)
	}
	time.Sleep(wait1855) // the FIN is at the server, and read where a loop is free
	openFirst()
	openGate()
	select {
	case err := <-hijacked:
		if err != nil {
			t.Fatalf("Hijack: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the request was not served: Hijack never ran")
	}
	defer pairs.close()

	// The client gets what was owed before the Hijack, then the hijacker's
	// bytes, and then nothing: the connection stays open while it is held.
	var got []byte
	buf := make([]byte, 4096)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for !bytes.HasSuffix(got, []byte("mine")) {
		n, err := conn.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("after %q: %v; want the hijacker's bytes", got, err)
		}
	}
	if owed := bytes.Contains(got, []byte("first")); owed != (when == "fin-behind-a-request") {
		t.Errorf("got %q: the earlier response's presence is wrong", got)
	}
	if when != "fin-behind-a-request" && string(got) != "mine" {
		t.Errorf("got %q, want only the hijacker's bytes", got)
	}
	_ = conn.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	n, err := conn.Read(buf)
	if ne, ok := err.(net.Error); n != 0 || !ok || !ne.Timeout() {
		t.Errorf("while the hijacker holds the connection the client read %q, %v; want nothing", buf[:n], err)
	}
	pairs.untouched(t)
	free()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if rest, err := io.ReadAll(conn); err != nil || len(rest) != 0 {
		t.Errorf("after the hijacker closed: %q, %v; want the end", rest, err)
	}
}

// ---- from iouring_conn_revert_regression_linux_test.go ----

// The io_uring conn revert (celeris#364, PR #380) is a conn's return to inline
// dispatch, at its dispatch goroutine's park, once the route that promoted it
// has de-promoted. The epoll port of it left io_uring's behaviour as it was;
// these are the two cases of io_uring's that were
// examined and found harmless, kept as regression tests of that behaviour:
//
//   - a detached conn (a WebSocket upgraded on a promoted conn): the revert
//     has no Detached condition, so a detached conn can go back to the
//     worker's inline path, whose ProcessH1 hands its frames to the same
//     WSDataDelivery the goroutine did. Frames come back byte-exact, in
//     order, split anywhere, ping, pong, close.
//   - a chunked body at a chunk edge: canRevertToInline asks
//     HasPendingData, which is true at every edge of a chunked body because
//     the request head stays in the parser's buffer until the request is
//     served (celeris#1029). A body that arrives in pieces, with the route
//     expiring before it or between its chunks, is read whole, once, and the
//     conn serves the requests after it.
//
// The router's own clock is stepped (StepAdaptiveClock), the TTL is never
// slept. These tests assert what a client sees and the one counter the engine
// publishes (AsyncPromotedConns), so they hold whether or not the revert runs
// in a given configuration (it does not with a provided-buffer ring, which is
// opt-in); the assertions that the revert was reached at all, with a Detached
// state or a chunked body in progress, need counters in the io_uring worker
// and live in a separate branch.

// startIOUringRevert starts an io_uring server with AsyncHandlers on and the
// routes of the test, and skips (or fails under CELERIS_REQUIRE_IOURING_WORKERS)
// when the kernel will not run it.
func startIOUringRevert(t *testing.T, routes func(*celeris.Server)) (*celeris.Server, string) {
	t.Helper()
	// The engine binds 127.0.0.1:0 and holds the port itself
	// (nativetest.StartAddr, celeris#1653), and the helper hands over the
	// server's own address once it is bound. Any other Start error skips the
	// test (fails it under CELERIS_REQUIRE_IOURING_WORKERS=1); an address
	// refusal is never read as an io_uring that cannot run.
	// A server that does not bind fails the test, as it did (the
	// helper never asks Skip or Absent about that).
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		s := celeris.New(celeris.Config{Engine: celeris.IOUring, AsyncHandlers: true, Workers: 2, Addr: addr})
		routes(s)
		return s
	}, nativetest.Options[*celeris.Server]{
		Skip: func(error) bool { return os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") != "1" },
		// As before: under REQUIRE=1 any Start error fails at once, ENOMEM
		// included; without it, it skips.
		NoMemlockRetry: true,
	})
	return r.Server, r.Addr
}

func ioRevertSlow(c *celeris.Context) error {
	time.Sleep(3 * time.Millisecond) // over the 2 ms bar: promotes the route at once
	return c.String(http.StatusOK, "slow")
}

func ioRevertDial(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, bufio.NewReader(c)
}

func ioRevertGet(t *testing.T, c net.Conn, br *bufio.Reader, path string) string {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: a\r\n\r\n", path); err != nil {
		t.Fatalf("write GET %s: %v", path, err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read GET %s: %v", path, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: status %d", path, resp.StatusCode)
	}
	return string(b)
}

// ioRevertPromote runs /slow twice on c: the first (inline) run promotes the
// route, the second hands the conn to its dispatch goroutine.
func ioRevertPromote(t *testing.T, s *celeris.Server, c net.Conn, br *bufio.Reader) {
	t.Helper()
	before := s.EngineInfo().Metrics.AsyncPromotedConns
	ioRevertGet(t, c, br, "/slow")
	ioRevertGet(t, c, br, "/slow")
	if got := s.EngineInfo().Metrics.AsyncPromotedConns - before; got < 1 {
		t.Fatalf("premise: the conn was not promoted (AsyncPromotedConns rose by %d)", got)
	}
}

func ioRevertRand(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func ioWSFrame(op byte, payload []byte) []byte {
	var b bytes.Buffer
	b.WriteByte(0x80 | op)
	n := len(payload)
	switch {
	case n <= 125:
		b.WriteByte(0x80 | byte(n))
	case n <= 65535:
		b.WriteByte(0x80 | 126)
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(n))
		b.Write(l[:])
	default:
		b.WriteByte(0x80 | 127)
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(n))
		b.Write(l[:])
	}
	mask := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	b.Write(mask[:])
	m := make([]byte, n)
	for i := range payload {
		m[i] = payload[i] ^ mask[i%4]
	}
	b.Write(m)
	return b.Bytes()
}

func ioWSRead(br *bufio.Reader) (op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(br, h[:]); err != nil {
		return
	}
	op = h[0] & 0x0f
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		var l [2]byte
		if _, err = io.ReadFull(br, l[:]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(l[:]))
	case 127:
		var l [8]byte
		if _, err = io.ReadFull(br, l[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(l[:])
	}
	payload = make([]byte, n)
	_, err = io.ReadFull(br, payload)
	return
}

func ioWSUpgrade(t *testing.T, c net.Conn, br *bufio.Reader) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, "GET /ws HTTP/1.1\r\nHost: a\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	line, err := br.ReadString('\n')
	if err != nil || len(line) < 12 || line[9:12] != "101" {
		t.Fatalf("upgrade: %q %v", line, err)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if l == "\r\n" {
			return
		}
	}
}

func ioTrunc(b []byte) []byte {
	if len(b) > 24 {
		return b[:24]
	}
	return b
}

// TestIOUringDetachedConnAfterRouteExpiry: a WebSocket upgraded on a conn that
// an adaptive route promoted, with the route's promotion expiring before the
// upgrade or after it, then frames in both directions.
func TestIOUringDetachedConnAfterRouteExpiry(t *testing.T) {
	for _, variant := range []string{"expire-before-upgrade", "expire-after-upgrade"} {
		t.Run(variant, func(t *testing.T) {
			step := celeris.StepAdaptiveClock(t)
			s, addr := startIOUringRevert(t, func(s *celeris.Server) {
				s.GET("/slow", ioRevertSlow)
				s.GET("/ws", websocket.New(websocket.Config{Handler: func(c *websocket.Conn) {
					for {
						mt, msg, err := c.ReadMessage()
						if err != nil {
							return
						}
						if err := c.WriteMessage(mt, msg); err != nil {
							return
						}
					}
				}}))
			})
			c, br := ioRevertDial(t, addr)
			ioRevertPromote(t, s, c, br)
			if variant == "expire-before-upgrade" {
				step(6 * time.Second)
				ioWSUpgrade(t, c, br)
			} else {
				ioWSUpgrade(t, c, br)
				time.Sleep(100 * time.Millisecond) // the goroutine is parked, the route promoted
				step(6 * time.Second)
			}
			_ = c.SetDeadline(time.Now().Add(60 * time.Second))

			// One frame at a time, across the 7-bit, 16-bit and 64-bit length forms.
			sizes := []int{0, 1, 5, 125, 126, 127, 1000, 65535, 65536, 70000}
			for round := 0; round < 3; round++ {
				for i, n := range sizes {
					p := ioRevertRand(n)
					if _, err := c.Write(ioWSFrame(2, p)); err != nil {
						t.Fatalf("write size %d: %v", n, err)
					}
					op, got, err := ioWSRead(br)
					if err != nil || op != 2 || !bytes.Equal(got, p) {
						t.Fatalf("round %d frame %d (size %d): op=%d len=%d err=%v (echo not byte-exact)", round, i, n, op, len(got), err)
					}
				}
			}
			// Bursts: many frames in one write, the echoes come back in order.
			for burst := 0; burst < 20; burst++ {
				var wire bytes.Buffer
				var want [][]byte
				for i := 0; i < 16; i++ {
					p := append([]byte(fmt.Sprintf("b%02d-f%02d-", burst, i)), ioRevertRand(1+int(ioRevertRand(1)[0]))...)
					want = append(want, p)
					wire.Write(ioWSFrame(2, p))
				}
				if _, err := c.Write(wire.Bytes()); err != nil {
					t.Fatal(err)
				}
				for i, p := range want {
					op, got, err := ioWSRead(br)
					if err != nil || op != 2 || !bytes.Equal(got, p) {
						t.Fatalf("burst %d frame %d: op=%d err=%v got %q want %q (order or bytes)", burst, i, op, err, ioTrunc(got), ioTrunc(p))
					}
				}
			}
			// A frame split across writes, at the header and mid-payload.
			p := ioRevertRand(500)
			w := ioWSFrame(2, p)
			for _, cut := range []int{1, 3, 7, 100, 400} {
				_, _ = c.Write(w[:cut])
				time.Sleep(20 * time.Millisecond)
				_, _ = c.Write(w[cut:])
				op, got, err := ioWSRead(br)
				if err != nil || op != 2 || !bytes.Equal(got, p) {
					t.Fatalf("split at %d: op=%d err=%v", cut, op, err)
				}
			}
			// Ping, pong, then an orderly close.
			_, _ = c.Write(ioWSFrame(9, []byte("hi")))
			if op, got, err := ioWSRead(br); err != nil || op != 10 || string(got) != "hi" {
				t.Fatalf("pong: op=%d %q %v", op, got, err)
			}
			_, _ = c.Write(ioWSFrame(8, []byte{0x03, 0xe8}))
			if op, _, err := ioWSRead(br); err != nil || op != 8 {
				t.Fatalf("close frame: op=%d err=%v", op, err)
			}
		})
	}
}

func ioChunk(p []byte) []byte {
	return append(append([]byte(fmt.Sprintf("%x\r\n", len(p))), p...), '\r', '\n')
}

const ioChunkedHead = "POST /up HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\nContent-Type: application/octet-stream\r\n\r\n"

// TestIOUringChunkedBodyAcrossRouteExpiry: a chunked upload that arrives in
// pieces on a promoted conn whose route has expired, or expires between two
// of its chunks. Each piece is its own read, ending at a chunk edge or inside
// a chunk's framing. The body is read whole, byte for byte, by one handler
// call and answered once, and the conn then serves a GET and a second chunked
// upload.
func TestIOUringChunkedBodyAcrossRouteExpiry(t *testing.T) {
	pieces := [][]byte{ioRevertRand(10), ioRevertRand(300), ioRevertRand(7), ioRevertRand(1000), ioRevertRand(1), ioRevertRand(20000)}
	var full []byte
	for _, p := range pieces {
		full = append(full, p...)
	}
	sum := func(b []byte) string { return fmt.Sprintf("len=%d sha=%x", len(b), sha256.Sum256(b)) }

	var edges [][]byte // every chunk edge a segment boundary
	edges = append(edges, []byte(ioChunkedHead))
	for _, p := range pieces {
		edges = append(edges, ioChunk(p))
	}
	edges = append(edges, []byte("0\r\n"), []byte("\r\n"))
	var inside [][]byte // splits inside the size line, mid-data and before the chunk CRLF
	inside = append(inside, []byte(ioChunkedHead))
	for _, p := range pieces[:3] {
		ch := ioChunk(p)
		sz := bytes.IndexByte(ch, '\n') + 1
		inside = append(inside, ch[:1], ch[1:sz], ch[sz:sz+len(p)], ch[sz+len(p):sz+len(p)+1], ch[sz+len(p)+1:])
	}
	inside = append(inside, []byte("0"), []byte("\r\n\r"), []byte("\n"))
	short := append(append(append([]byte{}, pieces[0]...), pieces[1]...), pieces[2]...)

	plans := []struct {
		name     string
		segs     [][]byte
		expireAt int // step the clock after this many segments (0: before the first)
		want     string
	}{
		{"every-chunk-edge-expired-before", edges, 0, sum(full)},
		{"every-chunk-edge-expired-between-chunks", edges, 3, sum(full)},
		{"mid-structure-splits-expired-before", inside, 0, sum(short)},
		{"head-then-all-in-one", [][]byte{edges[0], bytes.Join(edges[1:], nil)}, 0, sum(full)},
		{"all-but-terminator", [][]byte{bytes.Join(edges[:len(edges)-2], nil), []byte("0\r\n\r\n")}, 0, sum(full)},
	}
	for _, pl := range plans {
		t.Run(pl.name, func(t *testing.T) {
			step := celeris.StepAdaptiveClock(t)
			var calls atomic.Int64
			s, addr := startIOUringRevert(t, func(s *celeris.Server) {
				s.GET("/slow", ioRevertSlow)
				s.GET("/ping", func(c *celeris.Context) error { return c.String(http.StatusOK, "ok") })
				s.POST("/up", func(c *celeris.Context) error {
					calls.Add(1)
					return c.String(http.StatusOK, "%s", sum(c.Body()))
				})
			})
			c, br := ioRevertDial(t, addr)
			ioRevertPromote(t, s, c, br)
			promoted0 := s.EngineInfo().Metrics.AsyncPromotedConns
			if pl.expireAt == 0 {
				step(6 * time.Second)
			}
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			for i, seg := range pl.segs {
				if _, err := c.Write(seg); err != nil {
					t.Fatalf("segment %d: %v", i, err)
				}
				time.Sleep(40 * time.Millisecond) // one read per segment
				if pl.expireAt > 0 && i+1 == pl.expireAt {
					step(6 * time.Second)
				}
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read response: %v (handler calls %d)", err, calls.Load())
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 200 || string(body) != pl.want {
				t.Fatalf("status %d body %q, want 200 %q (handler calls %d)", resp.StatusCode, body, pl.want, calls.Load())
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("handler ran %d times, want 1", n)
			}
			// Exactly one response: nothing more arrives.
			_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			if extra, err := br.Peek(1); err == nil {
				t.Fatalf("a second response byte arrived: %q", extra)
			}
			// The conn is sound afterwards: a GET, then a second chunked upload.
			if got := ioRevertGet(t, c, br, "/ping"); got != "ok" {
				t.Fatalf("GET /ping after the upload: %q", got)
			}
			second := append([]byte(ioChunkedHead), append(ioChunk(pieces[1]), []byte("0\r\n\r\n")...)...)
			if _, err := c.Write(second); err != nil {
				t.Fatal(err)
			}
			resp, err = http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("second upload: %v", err)
			}
			body, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if string(body) != sum(pieces[1]) {
				t.Fatalf("second upload body %q, want %q", body, sum(pieces[1]))
			}
			// The conn did go back to inline after the upload, which is what
			// made the cases above worth running: a conn that is still promoted
			// cannot promote again, so the count rises above what it was once
			// the conn was promoted only if it reverted. (Against that figure,
			// not one taken here: a run a loaded host stretched past 2 ms can
			// promote the route again, and the reverted conn with it, before
			// this point.) Not asserted with multishot recv (opt-in), where the
			// revert does not exist.
			ioRevertGet(t, c, br, "/slow") // inline, over 2 ms: promotes the route again
			ioRevertGet(t, c, br, "/slow") // the conn follows
			if after := s.EngineInfo().Metrics.AsyncPromotedConns; after <= promoted0 && os.Getenv("CELERIS_IOURING_MULTISHOT_RECV") != "1" {
				t.Fatalf("AsyncPromotedConns stayed at %d: the conn never reverted to inline, so the chunk edges were never read inline", after)
			}
		})
	}
}

// TestIOUringDetachedConnPushedToAndClosed: the WebSocket handler also writes
// from its own goroutine every 0.5 ms, racing the echoes, after the route has
// expired. 300 tagged frames echo byte-exact and in order (the pushes are
// skipped), and then the conn ends in each way a conn ends: a close frame, a
// reset, a FIN, the server's Shutdown. The handler must return each time, and
// Shutdown must return with the conn open.
func TestIOUringDetachedConnPushedToAndClosed(t *testing.T) {
	for _, closeKind := range []string{"close-frame", "peer-rst", "peer-fin", "server-shutdown"} {
		t.Run(closeKind, func(t *testing.T) {
			step := celeris.StepAdaptiveClock(t)
			var handlerDone atomic.Int64
			s, addr := startIOUringRevert(t, func(s *celeris.Server) {
				s.GET("/slow", ioRevertSlow)
				s.GET("/ws", websocket.New(websocket.Config{Handler: func(c *websocket.Conn) {
					defer handlerDone.Add(1)
					stop := make(chan struct{})
					var wg sync.WaitGroup
					wg.Add(1)
					go func() { // server-initiated writes racing the echoes
						defer wg.Done()
						for i := 0; ; i++ {
							select {
							case <-stop:
								return
							case <-time.After(500 * time.Microsecond):
							}
							if err := c.WriteMessage(websocket.OpText, []byte(fmt.Sprintf("push-%d", i))); err != nil {
								return
							}
						}
					}()
					defer func() { close(stop); wg.Wait() }()
					for {
						mt, msg, err := c.ReadMessage()
						if err != nil {
							return
						}
						if err := c.WriteMessage(mt, msg); err != nil {
							return
						}
					}
				}}))
			})
			c, br := ioRevertDial(t, addr)
			ioRevertPromote(t, s, c, br)
			ioWSUpgrade(t, c, br)
			time.Sleep(50 * time.Millisecond)
			step(6 * time.Second)
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			for i := 0; i < 300; i++ {
				want := append([]byte(fmt.Sprintf("e%04d-", i)), ioRevertRand(int(ioRevertRand(1)[0])*8)...)
				if _, err := c.Write(ioWSFrame(2, want)); err != nil {
					t.Fatal(err)
				}
				for {
					op, got, err := ioWSRead(br)
					if err != nil {
						t.Fatalf("read (echo %d): %v", i, err)
					}
					if op == 1 && bytes.HasPrefix(got, []byte("push-")) {
						continue
					}
					if op != 2 || !bytes.Equal(got, want) {
						t.Fatalf("echo %d: op=%d got %q... want %q...", i, op, ioTrunc(got), ioTrunc(want))
					}
					break
				}
			}
			switch closeKind {
			case "close-frame":
				_, _ = c.Write(ioWSFrame(8, []byte{0x03, 0xe8}))
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				for {
					op, _, err := ioWSRead(br)
					if err != nil {
						t.Fatalf("no close frame back: %v", err)
					}
					if op == 8 {
						break
					}
				}
			case "peer-rst":
				_ = c.(*net.TCPConn).SetLinger(0)
				_ = c.Close()
			case "peer-fin":
				_ = c.Close()
			case "server-shutdown":
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := s.Shutdown(ctx); err != nil {
					t.Fatalf("Shutdown with an open WS conn: %v", err)
				}
			}
			dl := time.Now().Add(5 * time.Second)
			for handlerDone.Load() == 0 && time.Now().Before(dl) {
				time.Sleep(10 * time.Millisecond)
			}
			if handlerDone.Load() != 1 {
				t.Fatalf("the WS handler did not return after %s (done=%d)", closeKind, handlerDone.Load())
			}
		})
	}
}

// TestIOUringSSEAfterRouteExpiry: a server-sent-events stream on a promoted
// conn, the route expiring before the request or while the stream runs. 60
// events arrive in order, and the handler ends when the peer goes away.
func TestIOUringSSEAfterRouteExpiry(t *testing.T) {
	for _, variant := range []string{"expire-before", "expire-after"} {
		t.Run(variant, func(t *testing.T) {
			step := celeris.StepAdaptiveClock(t)
			var ended atomic.Int64
			s, addr := startIOUringRevert(t, func(s *celeris.Server) {
				s.GET("/slow", ioRevertSlow)
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(cl *sse.Client) {
					defer ended.Add(1)
					for i := 0; ; i++ {
						select {
						case <-cl.Context().Done():
							return
						case <-time.After(5 * time.Millisecond):
						}
						if err := cl.SendData(fmt.Sprintf("ev-%d", i)); err != nil {
							return
						}
					}
				}}))
			})
			c, br := ioRevertDial(t, addr)
			ioRevertPromote(t, s, c, br)
			if variant == "expire-before" {
				step(6 * time.Second)
			}
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			_, _ = io.WriteString(c, "GET /events HTTP/1.1\r\nHost: a\r\nAccept: text/event-stream\r\n\r\n")
			line, err := br.ReadString('\n')
			if err != nil || !strings.Contains(line, "200") {
				t.Fatalf("status line %q %v", line, err)
			}
			for {
				l, err := br.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				if l == "\r\n" {
					break
				}
			}
			readEv := func(i int) {
				t.Helper()
				for {
					l, err := br.ReadString('\n')
					if err != nil {
						t.Fatalf("event %d: %v", i, err)
					}
					// chunk-size lines and blank separators are skipped; data lines are checked.
					if l = strings.TrimSpace(l); strings.HasPrefix(l, "data: ") {
						if l != fmt.Sprintf("data: ev-%d", i) {
							t.Fatalf("event %d: got %q (lost or reordered)", i, l)
						}
						return
					}
				}
			}
			for i := 0; i < 20; i++ {
				readEv(i)
			}
			if variant == "expire-after" {
				step(6 * time.Second)
			}
			for i := 20; i < 60; i++ {
				readEv(i)
			}
			_ = c.Close() // the peer goes away
			dl := time.Now().Add(5 * time.Second)
			for ended.Load() == 0 && time.Now().Before(dl) {
				time.Sleep(10 * time.Millisecond)
			}
			if ended.Load() != 1 {
				t.Fatalf("SSE handler did not end after the peer closed (ended=%d)", ended.Load())
			}
		})
	}
}

// ---- from stream_writer_kept_1598_linux_test.go ----

// celeris#1598: a handler takes its StreamWriter, writes a response (and closes
// it, or leaves the end to the engine: the probe's two tables), hands the writer
// to a goroutine and returns WITHOUT Detach. The
// goroutine calls it at one of three moments while the same kept-alive
// connection carries request 2:
//
//   - M1, the gap: after response 1 reached the client, before request 2 is sent;
//   - M2: inside request 2's handler, before it writes anything;
//   - M3: inside request 2's handler, between its two chunks (stream) or after
//     its Blob (plain).
//
// barrier rows make request 2's handler wait for the late call; race rows fire it
// and go on after a spin of 0 to 100 µs. Request 2 and a GET /ping behind it are
// compared byte for byte with two clean reference rounds (the Date value
// normalised). Before the fix, on epoll, io_uring and Adaptive every late write
// returned nil and its bytes landed in request 2's response (before its status
// line, inside its chunked body, or after it) in every barrier round and in 21
// to 40 of 40 race rounds (probe-latewrite-h1). The std engine is the reference.
// Every late call must return ErrStreamEnded and request 2 must be exact.

var kw1598Engines = append([]dw1577Engine{{"std", celeris.Std}}, dw1577Engines...)

// kw1598Round is one round: its row's shape and the channels that order the late
// call against request 2's handler.
type kw1598Round struct {
	variant, moment string // "stream" or "plain"; "M1", "M2" or "M3"
	barrier, spawn  bool
	second          bool // the handler answers through a second writer, the goroutine keeps the first
	noClose         bool // request 1 does not Close its writer: the engine ends the response at the handler's end
	spin            time.Duration
	fire, ack       chan struct{}
	late            chan map[string]error
	r1, r2          chan string // the handlers' RemoteAddr, and errors of their own
}

type kw1598Server struct {
	addr   string
	mu     sync.Mutex
	rounds map[int]*kw1598Round
	next   int
}

func (s *kw1598Server) round(c *celeris.Context) (int, *kw1598Round) {
	id, _ := strconv.Atoi(c.Param("id"))
	s.mu.Lock()
	defer s.mu.Unlock()
	return id, s.rounds[id]
}

var kw1598CT = [][2]string{{"content-type", "text/plain"}}

// kw1598LateWriter makes every call a kept StreamWriter can make, once fired.
func kw1598LateWriter(rd *kw1598Round, sw *celeris.StreamWriter, tag string) {
	<-rd.fire
	out := map[string]error{}
	func() {
		defer func() {
			if p := recover(); p != nil {
				out["panic"] = fmt.Errorf("%v", p)
			}
		}()
		_, out["Write"] = sw.Write([]byte(tag))
		out["Flush"] = sw.Flush()
		out["WriteHeader"] = sw.WriteHeader(200, [][2]string{{"x-late", tag}})
		out["Close"] = sw.Close()
	}()
	if rd.barrier {
		rd.ack <- struct{}{}
	}
	rd.late <- out
}

func (rd *kw1598Round) fireNow() {
	if !rd.spawn {
		return
	}
	close(rd.fire)
	if rd.barrier {
		select {
		case <-rd.ack:
		case <-time.After(5 * time.Second):
		}
		return
	}
	for s := time.Now(); time.Since(s) < rd.spin; {
	}
}

// kw1598R2 is request 2's handler, the same for the writer and the Context tests.
func kw1598R2(c *celeris.Context, rd *kw1598Round) string {
	var errs string
	if rd.moment == "M2" {
		rd.fireNow()
	}
	if rd.variant == "stream" {
		sw := c.StreamWriter()
		if sw == nil {
			return "nil StreamWriter"
		}
		if err := sw.WriteHeader(200, kw1598CT); err != nil {
			errs += "WriteHeader: " + err.Error() + "; "
		}
		if _, err := sw.Write([]byte("r2-part-A")); err != nil {
			errs += "WriteA: " + err.Error() + "; "
		}
		if rd.moment == "M3" {
			rd.fireNow()
		}
		if _, err := sw.Write([]byte("r2-part-B")); err != nil {
			errs += "WriteB: " + err.Error() + "; "
		}
		if err := sw.Close(); err != nil {
			errs += "Close: " + err.Error() + "; "
		}
		return errs
	}
	if err := c.Blob(200, "text/plain", []byte("r2-plain-body")); err != nil {
		errs += "Blob: " + err.Error() + "; "
	}
	if rd.moment == "M3" {
		rd.fireNow()
	}
	return errs
}

func kw1598Start(t *testing.T, e dw1577Engine, r1 func(*kw1598Server, *celeris.Context) error) *kw1598Server {
	srv := &kw1598Server{rounds: map[int]*kw1598Round{}}
	srv.addr = dw1577Start(t, e, celeris.HTTP1, false, func(s *celeris.Server) {
		s.GET("/r1/:id", func(c *celeris.Context) error { return r1(srv, c) })
		s.GET("/r2/:id", func(c *celeris.Context) error {
			_, rd := srv.round(c)
			errs := kw1598R2(c, rd)
			rd.r2 <- c.RemoteAddr() + "|" + errs
			return nil
		})
		s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "pong") })
	})
	return srv
}

// The writer kept: request 1 streams its response through the writer.
func kw1598R1Writer(srv *kw1598Server, c *celeris.Context) error {
	id, rd := srv.round(c)
	sw := c.StreamWriter()
	kept := sw
	if rd.second {
		sw = c.StreamWriter()
	}
	var errs string
	if err := sw.WriteHeader(200, kw1598CT); err != nil {
		errs += "WriteHeader: " + err.Error() + "; "
	}
	if _, err := sw.Write([]byte("r1-body")); err != nil {
		errs += "Write: " + err.Error() + "; "
	}
	if !rd.noClose {
		if err := sw.Close(); err != nil {
			errs += "Close: " + err.Error() + "; "
		}
	}
	if rd.spawn {
		go kw1598LateWriter(rd, kept, fmt.Sprintf("@@LATE%d@@", id))
	}
	rd.r1 <- c.RemoteAddr() + "|" + errs
	return nil // WITHOUT Detach
}

var kw1598Date = regexp.MustCompile(`(?i)\r\ndate: [^\r]*`)

// kw1598ReadResp reads one HTTP/1.1 response (content-length or chunked) and
// returns it and what was read past it.
func kw1598ReadResp(c net.Conn, buf []byte) (resp, rest []byte, err error) {
	tmp := make([]byte, 64<<10)
	more := func() error {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := c.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if n > 0 {
			return nil
		}
		return err
	}
	for {
		hend := bytes.Index(buf, []byte("\r\n\r\n"))
		if hend < 0 {
			if err := more(); err != nil {
				return buf, nil, err
			}
			continue
		}
		hend += 4
		head := strings.ToLower(string(buf[:hend]))
		if strings.Contains(head, "transfer-encoding: chunked") {
			pos := hend
			for {
				i := bytes.Index(buf[pos:], []byte("\r\n"))
				if i < 0 {
					if err := more(); err != nil {
						return buf, nil, err
					}
					continue
				}
				sz, perr := strconv.ParseInt(string(buf[pos:pos+i]), 16, 64)
				if perr != nil {
					return buf, nil, fmt.Errorf("chunk size %q", buf[pos:pos+i])
				}
				end := pos + i + 2 + int(sz) + 2
				for len(buf) < end {
					if err := more(); err != nil {
						return buf, nil, err
					}
				}
				pos = end
				if sz == 0 {
					return buf[:pos], buf[pos:], nil
				}
			}
		}
		cl := 0
		if i := strings.Index(head, "content-length: "); i >= 0 {
			cl, _ = strconv.Atoi(strings.TrimSpace(strings.SplitN(head[i+16:], "\r\n", 2)[0]))
		}
		for len(buf) < hend+cl {
			if err := more(); err != nil {
				return buf, nil, err
			}
		}
		return buf[:hend+cl], buf[hend+cl:], nil
	}
}

// kw1598ReadFor reads whatever arrives within d.
func kw1598ReadFor(c net.Conn, d time.Duration) []byte {
	var out []byte
	tmp := make([]byte, 64<<10)
	_ = c.SetReadDeadline(time.Now().Add(d))
	for {
		n, err := c.Read(tmp)
		out = append(out, tmp[:n]...)
		if err != nil {
			return out
		}
	}
}

// kw1598Run runs one round on a fresh connection: request 1, the late call at
// its moment, request 2, GET /ping. It returns the bytes of request 2 and /ping
// (Date normalised), the bytes seen in the gap, and the late call's results.
func kw1598Run(t *testing.T, srv *kw1598Server, rd *kw1598Round) (got, gap []byte, late map[string]error) {
	t.Helper()
	srv.mu.Lock()
	id := srv.next
	srv.next++
	srv.rounds[id] = rd
	srv.mu.Unlock()
	c, err := net.Dial("tcp", srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	local := c.LocalAddr().String()
	_, _ = fmt.Fprintf(c, "GET /r1/%d HTTP/1.1\r\nHost: x\r\n\r\n", id)
	_, rest, err := kw1598ReadResp(c, nil)
	if err != nil {
		t.Fatalf("round %d: response 1: %v", id, err)
	}
	r1 := <-rd.r1
	if a, e, _ := strings.Cut(r1, "|"); a != local || e != "" {
		t.Fatalf("round %d: request 1 on %s (client %s), errors %q", id, a, local, e)
	}
	waitLate := func() {
		select {
		case late = <-rd.late:
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: the late call did not return", id)
		}
	}
	if rd.moment == "M1" && rd.spawn {
		close(rd.fire)
		waitLate()
		gap = append(rest, kw1598ReadFor(c, 30*time.Millisecond)...)
		rest = nil
	}
	_, _ = fmt.Fprintf(c, "GET /r2/%d HTTP/1.1\r\nHost: x\r\n\r\n", id)
	var r2 string
	select {
	case r2 = <-rd.r2:
	case <-time.After(5 * time.Second):
		t.Fatalf("round %d: request 2's handler did not run", id)
	}
	if a, e, _ := strings.Cut(r2, "|"); a != local || e != "" {
		t.Errorf("round %d: request 2 on %s (client %s), errors %q", id, a, local, e)
	}
	if rd.moment != "M1" && rd.spawn {
		waitLate()
	}
	_, _ = fmt.Fprintf(c, "GET /ping HTTP/1.1\r\nHost: x\r\n\r\n")
	buf := rest
	for !bytes.HasSuffix(buf, []byte("pong")) {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		tmp := make([]byte, 64<<10)
		n, err := c.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			break
		}
	}
	return kw1598Date.ReplaceAll(buf, []byte("\r\ndate: X")), gap, late
}

type kw1598Row struct {
	moment  string
	barrier bool
	rounds  int
	second  bool
	noClose bool
}

// The probe's rows (barrier rounds 10, race rounds 40, its counts) in both of
// its tables: request 1 closes its writer, or leaves the end to the engine
// (the probe's "not closed" table). And the second writer of one request.
var kw1598Rows = func() []kw1598Row {
	var rows []kw1598Row
	for _, noClose := range []bool{false, true} {
		rows = append(rows,
			kw1598Row{"M1", true, 10, false, noClose},
			kw1598Row{"M2", true, 10, false, noClose},
			kw1598Row{"M2", false, 40, false, noClose},
			kw1598Row{"M3", true, 10, false, noClose},
			kw1598Row{"M3", false, 40, false, noClose},
		)
	}
	return append(rows, kw1598Row{"M2", true, 10, true, false})
}()

func (r kw1598Row) name() string {
	mode := "race"
	if r.barrier {
		mode = "barrier"
	}
	if r.second {
		mode += "/second-writer"
	}
	r1 := "r1-closed"
	if r.noClose {
		r1 = "r1-not-closed"
	}
	return r1 + "/" + r.moment + "/" + mode
}

func newKw1598Round(variant string, r kw1598Row, spawn bool, i int) *kw1598Round {
	return &kw1598Round{variant: variant, moment: r.moment, barrier: r.barrier, spawn: spawn, second: r.second, noClose: r.noClose,
		spin: time.Duration(i%6) * 20 * time.Microsecond,
		fire: make(chan struct{}), ack: make(chan struct{}, 1), late: make(chan map[string]error, 1),
		r1: make(chan string, 1), r2: make(chan string, 1)}
}

func TestKeptStreamWriterIsRefusedAtTheHandlersEnd1598(t *testing.T) {
	for _, e := range kw1598Engines {
		t.Run(e.name, func(t *testing.T) {
			srv := kw1598Start(t, e, kw1598R1Writer)
			for _, variant := range []string{"stream", "plain"} {
				for _, row := range kw1598Rows {
					t.Run(variant+"/"+row.name(), func(t *testing.T) {
						var ref []byte
						for i := range 2 {
							got, _, _ := kw1598Run(t, srv, newKw1598Round(variant, row, false, i))
							if ref == nil {
								ref = got
							} else if !bytes.Equal(ref, got) {
								t.Fatalf("the reference rounds differ: %q and %q", ref, got)
							}
						}
						bad := 0
						for i := range row.rounds {
							got, gap, late := kw1598Run(t, srv, newKw1598Round(variant, row, true, i))
							for call, err := range late {
								if !errors.Is(err, stream.ErrStreamEnded) {
									t.Errorf("round %d: the late %s returned %v, want ErrStreamEnded", i, call, err)
								}
							}
							if len(gap) > 0 || !bytes.Equal(ref, got) {
								bad++
								if bad <= 3 {
									t.Errorf("round %d: gap bytes %q; request 2 and /ping got\n%q\nwant\n%q", i, gap, got, ref)
								}
							}
						}
						if bad > 0 {
							t.Errorf("%d of %d rounds were not exact", bad, row.rounds)
						}
					})
				}
			}
		})
	}
}
