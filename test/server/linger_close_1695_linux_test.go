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
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1695: the lingering close. When the server ends an HTTP/1
// connection after a response (the handler said Connection: close, or the
// shutdown closes it), a client that keeps sending (a pipelined request
// written after the first bytes of the response arrived, a request written as
// Shutdown begins) must still receive the whole response and then a clean end
// of stream. Without the linger, close(2) finds the client's bytes unread and
// sends a reset, which destroys what the send queue still holds: the client
// reads part of the body, then ECONNRESET.
//
// The client's receive buffer is small and it reads slowly, so the response
// is far from delivered when the server closes. A reset is a failure here,
// never an accepted end. The CI step "lingering close control" builds these
// tests with the linger switched off (tag celeris_nolinger) and requires the
// repro tests to fail.

// lingerBody1695 is far larger than the client's receive buffer and the
// server's send buffer.
const lingerBody1695 = 4 << 20

// lingerEngines1695 are the engines the lingering close is built for; Adaptive
// serves on both of the others. ready false would skip an engine's cells.
var lingerEngines1695 = []struct {
	name  string
	eng   celeris.EngineType
	ready bool
}{{"epoll", celeris.Epoll, true}, {"io_uring", celeris.IOUring, true}, {"adaptive", celeris.Adaptive, true}}

func lingerEngineRun1695(t *testing.T, f func(t *testing.T, eng celeris.EngineType)) {
	for _, e := range lingerEngines1695 {
		t.Run(e.name, func(t *testing.T) {
			if !e.ready {
				t.Skip("celeris#1695: the lingering close on this engine comes in the change's second phase")
			}
			f(t, e.eng)
		})
	}
}

// lingerRoutes1695: /big-close and /small-close say Connection: close;
// /big is a keep-alive response. async adds the same on Async routes.
func lingerRoutes1695(async bool) func(*celeris.Server) {
	body := make([]byte, lingerBody1695)
	for i := range body {
		body[i] = byte(i*7 + i>>13)
	}
	return func(s *celeris.Server) {
		bigClose := func(c *celeris.Context) error {
			c.SetHeader("connection", "close")
			return c.Blob(http.StatusOK, "application/octet-stream", body)
		}
		smallClose := func(c *celeris.Context) error {
			c.SetHeader("connection", "close")
			return c.String(http.StatusOK, "hello")
		}
		big := func(c *celeris.Context) error {
			return c.Blob(http.StatusOK, "application/octet-stream", body)
		}
		// A StreamWriter response with a handler close and no Detach: chunked.
		streamClose := func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(http.StatusOK, [][2]string{{"content-type", "application/octet-stream"}, {"connection", "close"}}); err != nil {
				return err
			}
			for off := 0; off < len(body); off += 64 << 10 {
				if _, err := sw.Write(body[off:min(off+64<<10, len(body))]); err != nil {
					return err
				}
			}
			return sw.Close()
		}
		s.GET("/big-close", bigClose)
		s.GET("/stream-close", streamClose)
		s.GET("/small-close", smallClose)
		s.GET("/big", big)
		s.GET("/stays-open", func(c *celeris.Context) error { return c.String(http.StatusOK, "hello") })
		if async {
			s.GET("/big-close-async", bigClose).Async()
			s.GET("/big-async", big).Async()
		}
	}
}

// lingerFileRoutes1695 adds /file-close, a file with a handler close: on a
// server with no Async route epoll sends it with sendfile(2).
func lingerFileRoutes1695(t *testing.T) func(*celeris.Server) {
	path := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(path, bytes.Repeat([]byte("0123456789abcdef"), lingerBody1695/16), 0o600); err != nil {
		t.Fatal(err)
	}
	return func(s *celeris.Server) {
		lingerRoutes1695(false)(s)
		s.GET("/file-close", func(c *celeris.Context) error {
			c.SetHeader("connection", "close")
			return c.File(path)
		})
	}
}

// soError1695 reads and clears c's pending socket error (SO_ERROR): a reset
// the peer sent shows here (EPIPE or ECONNRESET) even when every read so far
// ended cleanly, because a Linux client that has the server's FIN reads 0 before
// it reports a reset that came after it.
func soError1695(t *testing.T, c net.Conn) error {
	t.Helper()
	rc, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var soErr int
	var gerr error
	if err := rc.Control(func(fd uintptr) {
		soErr, gerr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_ERROR)
	}); err != nil {
		t.Fatal(err)
	}
	if gerr != nil {
		t.Fatal(gerr)
	}
	if soErr != 0 {
		return syscall.Errno(soErr)
	}
	return nil
}

// dialSmallRcvBuf1695 dials addr with a 16 KiB receive buffer, set before the
// connect so the window the client offers is small from the handshake on.
func dialSmallRcvBuf1695(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	d := net.Dialer{Timeout: 5 * time.Second, Control: func(_, _ string, rc syscall.RawConn) error {
		var serr error
		if err := rc.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 16<<10)
		}); err != nil {
			return err
		}
		return serr
	}}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*net.TCPConn)
}

// slowReaderLinger1695 hands out at most 16 KiB per read and pauses 1 ms
// before each: about half a second for the 4 MiB body.
type slowReaderLinger1695 struct{ c net.Conn }

func (r slowReaderLinger1695) Read(p []byte) (int, error) {
	time.Sleep(time.Millisecond)
	return r.c.Read(p[:min(len(p), 16<<10)])
}

// keepSending1695 writes a small request to c every 50 ms until the returned
// stop is called, ignoring write errors: a client that keeps sending while it
// reads. Whatever the engine does with the first ones (reads and answers them,
// or leaves them unread), the later ones arrive while the server is closing,
// and without the linger the close finds them unread and resets.
func keepSending1695(c net.Conn) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-quit:
				return
			case <-tick.C:
				_ = c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
				_, _ = io.WriteString(c, "GET /stays-open HTTP/1.1\r\nHost: x\r\n\r\n")
			}
		}
	}()
	return func() { close(quit); <-done }
}

// readWholeThenEOF1695 reads one response from br and then the end of the
// stream: it fails t unless the response is whole (status 200, want bytes of
// body) and the stream then ends cleanly. A reset (ECONNRESET), anywhere, is a
// failure. It reports whether the response said Connection: close
// (http.ReadResponse takes that token out of the header into resp.Close).
func readWholeThenEOF1695(t *testing.T, br *bufio.Reader, want int) (saidClose bool) {
	t.Helper()
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("response head: %v", err)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || n != int64(want) {
		// The message names the error as it is: the CI control step tells a cut
		// by a reset ("connection reset", "broken pipe") from any other.
		t.Fatalf("status %d, %d of %d body bytes, then %v", resp.StatusCode, n, want, err)
	}
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("after the whole response the stream ended with %v, want a clean end (%d more bytes)", err, len(rest))
	}
	return resp.Close
}

// TestLingerServerCloseLargeBody1695 is the repro of the review of #1697,
// finding 1: the handler says Connection: close on a body larger than the
// socket buffers, and the client sends its next request in a separate write
// once the first bytes have arrived. The server must not answer that request,
// and the client must get the whole body, then a clean end.
func TestLingerServerCloseLargeBody1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		addr := startServer421(t, eng, lingerRoutes1695(true))
		// No Async route on this one: epoll sends /file-close with sendfile(2).
		syncAddr := startServer421(t, eng, lingerFileRoutes1695(t))
		for _, tc := range []struct{ addr, path string }{
			{addr, "/big-close"}, {addr, "/big-close-async"}, {addr, "/stream-close"}, {syncAddr, "/file-close"},
		} {
			addr, path := tc.addr, tc.path
			t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
				c := dialSmallRcvBuf1695(t, addr)
				_ = c.SetDeadline(time.Now().Add(30 * time.Second))
				if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				br := bufio.NewReaderSize(slowReaderLinger1695{c}, 16<<10)
				if _, err := br.Peek(1); err != nil {
					t.Fatalf("first byte: %v", err)
				}
				// The follow-up, in a write of its own, behind the first bytes.
				if _, err := io.WriteString(c, "GET /stays-open HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatalf("follow-up write: %v", err)
				}
				stop := keepSending1695(c)
				saidClose := readWholeThenEOF1695(t, br, lingerBody1695)
				stop()
				if !saidClose {
					t.Errorf("the response does not say Connection: close")
				}
			})
		}
	})
}

// TestLingerServerCloseSmallBody1695 is the small-body variant: the client
// reads the whole response and the server's FIN, then writes its next request.
// Without the linger the server has closed by then, and the request is answered
// with a reset; a Linux client that already read the end of the stream does not
// see it in a read, so the socket's pending error is checked (soError1695).
func TestLingerServerCloseSmallBody1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		addr := startServer421(t, eng, lingerRoutes1695(false))
		for i := range 10 {
			c, err := net.DialTimeout("tcp", addr, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.WriteString(c, "GET /small-close HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			br := bufio.NewReader(c)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "hello" {
				t.Fatalf("round %d: body %q, %v", i, body, err)
			}
			if rest, err := io.ReadAll(br); err != nil || len(rest) != 0 {
				t.Fatalf("round %d: after the response: %d bytes, %v; want a clean end", i, len(rest), err)
			}
			_, _ = io.WriteString(c, "GET /stays-open HTTP/1.1\r\nHost: x\r\n\r\n")
			time.Sleep(100 * time.Millisecond)
			if err := soError1695(t, c); err != nil {
				t.Fatalf("round %d: the follow-up written after the response was answered with a reset (SO_ERROR %v)", i, err)
			}
			_ = c.Close()
		}
	})
}

// TestLingerShutdownMidDownload1695: Shutdown begins while a client is still
// taking a keep-alive download, and the client writes its next request once
// Shutdown has begun (the loop reads no more, so the bytes stay unread). The
// shutdown's close must not destroy the rest of the body: the whole body, then
// a clean end. Fails on main: the shutdown's last close is a bare close(2).
//
// On io_uring the cut needs sends that are not zero-copy. With SEND_ZC on (the
// default wherever its probe finds it working) every remainder of a partial send
// of 4 KiB or more goes out zero-copy (prepSendSQE, useSendZC), and the send
// drain and the deferred close both wait for its notification (connSendInFlight
// counts zcNotifPending; closeConn defers on it), which the kernel posts only
// once the pages are freed, after the client acknowledged them. So today's
// io_uring already closes only once the response is delivered, and its default
// cell passes on both builds. The send-zc-off cell (CELERIS_IOURING_SEND_ZC=0, as
// on a kernel where the probe fails) is io_uring's repro: there a send is done
// once its bytes are copied, and the close comes with the response still queued.
func TestLingerShutdownMidDownload1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		type cell struct {
			path, name string
			zcOff      bool
		}
		cells := []cell{{"/big", "big", false}, {"/big-async", "big-async", false}}
		if eng == celeris.IOUring {
			cells = append(cells, cell{"/big", "big/send-zc-off", true}, cell{"/big-async", "big-async/send-zc-off", true})
		}
		for _, tc := range cells {
			path := tc.path
			t.Run(tc.name, func(t *testing.T) {
				if tc.zcOff {
					t.Setenv("CELERIS_IOURING_SEND_ZC", "0") // read once, when the engine is made
				}
				s, addr := startPickedPing1104(t, celeris.Config{Engine: eng}, func(s *celeris.Server) {
					ping1104(s) // the readiness probe's route
					lingerRoutes1695(true)(s)
				})
				c := dialSmallRcvBuf1695(t, addr)
				_ = c.SetDeadline(time.Now().Add(30 * time.Second))
				if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				// io_uring's send drain holds the worker until its floor
				// (shutdownSendDrainNanos, 250 ms, while a request the client sent is
				// unread in the kernel: sendDrainDone, shutdown_gate_884.go) and ends
				// the descriptors' owed ops (up to 250 ms more: endOwedOpsAtShutdown,
				// fd_lifetime.go) before it closes. Its client reads more slowly
				// (about 2 s for the body), so that with sends that are not
				// zero-copy the response is still being delivered at that close.
				pause := time.Millisecond
				if eng == celeris.IOUring {
					pause = 8 * time.Millisecond
				}
				br := bufio.NewReaderSize(pacedReader1695{c, pause}, 16<<10)
				if _, err := br.Peek(1); err != nil {
					t.Fatalf("first byte: %v", err)
				}
				shut := make(chan error, 1)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()
					shut <- s.Shutdown(ctx)
				}()
				time.Sleep(100 * time.Millisecond)
				_, _ = io.WriteString(c, "GET /stays-open HTTP/1.1\r\nHost: x\r\n\r\n")
				stop := keepSending1695(c)
				readWholeThenEOF1695(t, br, lingerBody1695)
				stop()
				_ = c.Close()
				select {
				case err := <-shut:
					if err != nil {
						t.Errorf("Shutdown: %v", err)
					}
				case <-time.After(25 * time.Second):
					t.Fatal("Shutdown did not return")
				}
			})
		}
	})
}

// TestLingerShutdownReturnsInBudget1695: a client that has read nothing of a
// large response and keeps its connection open cannot hold Shutdown past its
// budget, and the port is free afterwards (celeris#1573's guarantee).
//
// Server.Shutdown returns at its ctx whatever the engine does, so the check is
// on Start: it returns once the engine has stopped, linger stage included, and
// must do so within the budget plus slack; and the client's connection must
// have ended (EOF or a reset) by then.
func TestLingerShutdownReturnsInBudget1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		s, addr, done := startPicked1104(t, celeris.Config{Engine: eng}, func(s *celeris.Server) {
			ping1104(s)
			lingerRoutes1695(false)(s)
		}, func(_ *celeris.Server, addr string, done <-chan error) error { return waitReady761(addr, done) })
		c := dialSmallRcvBuf1695(t, addr)
		if _, err := io.WriteString(c, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		const budget = 500 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		start := time.Now()
		_ = s.Shutdown(ctx)
		select {
		case <-done:
			if took := time.Since(start); took > budget+1500*time.Millisecond {
				t.Errorf("the engine stopped %v after Shutdown began, with a %v budget", took, budget)
			}
		case <-time.After(budget + 5*time.Second):
			t.Fatalf("the engine had not stopped %v after Shutdown began, with a %v budget: a stage hangs", budget+5*time.Second, budget)
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.Copy(io.Discard, c); err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("the client's connection was still open after the engine stopped")
		}
		// The port is not left bound: a new listener can take it.
		deadline := time.Now().Add(5 * time.Second)
		for {
			ln, err := net.Listen("tcp", addr)
			if err == nil {
				_ = ln.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("port still bound after Shutdown: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}

// lingerServer1695 is a server whose OnDisconnect is counted.
type lingerServer1695 struct {
	addr string
	came atomic.Int64
	gone atomic.Int64
}

// startLingerServer1695 starts it with its readiness probed over connections
// that the client closes (Connection: close on the request), so no probe
// connection is left open to hold a MaxConns slot, and the counts start at 0
// once every probe connection has gone.
func startLingerServer1695(t *testing.T, eng celeris.EngineType, maxConns int) *lingerServer1695 {
	t.Helper()
	return startLingerServerCfg1695(t, eng, func(c *celeris.Config) { c.MaxConns = maxConns })
}

// startLingerServerCfg1695 is startLingerServer1695 with the Config set by tweak.
func startLingerServerCfg1695(t *testing.T, eng celeris.EngineType, tweak func(*celeris.Config)) *lingerServer1695 {
	t.Helper()
	ls := &lingerServer1695{}
	cfg := celeris.Config{Engine: eng,
		OnConnect:    func(string) { ls.came.Add(1) },
		OnDisconnect: func(string) { ls.gone.Add(1) },
	}
	tweak(&cfg)
	s, addr, done := startPicked1104(t, cfg, func(s *celeris.Server) {
		ping1104(s)
		lingerRoutes1695(false)(s)
	}, func(_ *celeris.Server, addr string, done <-chan error) error {
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
			select {
			case err := <-done:
				if err == nil {
					err = errors.New("Start returned nil before the server was ready")
				}
				return err
			default:
			}
			if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				_ = c.SetDeadline(time.Now().Add(time.Second))
				_, _ = io.WriteString(c, "GET /ping HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
				b, _ := io.ReadAll(c)
				_ = c.Close()
				if bytes.HasPrefix(b, []byte("HTTP/1.1 200")) {
					return nil
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		return errors.New("no answer on /ping")
	})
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
	ls.addr = addr
	deadline := time.Now().Add(5 * time.Second)
	for ls.gone.Load() != ls.came.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("probe connections: %d came, %d gone", ls.came.Load(), ls.gone.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	ls.came.Store(0)
	ls.gone.Store(0)
	return ls
}

func (ls *lingerServer1695) waitGone(t *testing.T, n int64, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for ls.gone.Load() < n {
		if time.Since(start) > within {
			t.Fatalf("%d of %d connections closed after %v", ls.gone.Load(), n, within)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return time.Since(start)
}

// closeResponse1695 asks /small-close on c and reads the whole response and
// the end of the stream, leaving c open.
func closeResponse1695(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, "GET /small-close HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	if rest, err := io.ReadAll(br); err != nil || len(rest) != 0 {
		t.Fatalf("after the response: %d bytes, %v", len(rest), err)
	}
}

// TestLingerBounds1695: lingering is bounded. A client that reads the whole
// response and then neither sends nor closes is closed by the time bound; a
// client that keeps sending is closed by the byte bound; a client that closes
// at once ends the linger at once.
func TestLingerBounds1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		t.Run("silent", func(t *testing.T) {
			ls := startLingerServer1695(t, eng, 0)
			c, err := net.DialTimeout("tcp", ls.addr, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			closeResponse1695(t, c)
			if took := ls.waitGone(t, 1, 3*time.Second); took > 2*time.Second {
				t.Errorf("a silent client held the lingering connection %v", took)
			}
		})
		t.Run("sender", func(t *testing.T) {
			ls := startLingerServer1695(t, eng, 0)
			c, err := net.DialTimeout("tcp", ls.addr, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			closeResponse1695(t, c)
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				chunk := bytes.Repeat([]byte("x"), 64<<10)
				for {
					select {
					case <-stop:
						return
					default:
					}
					_ = c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
					if _, err := c.Write(chunk); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
						return
					}
				}
			}()
			if took := ls.waitGone(t, 1, 3*time.Second); took > 2*time.Second {
				t.Errorf("a client that keeps sending held the lingering connection %v", took)
			}
		})
		t.Run("closer", func(t *testing.T) {
			ls := startLingerServer1695(t, eng, 0)
			c, err := net.DialTimeout("tcp", ls.addr, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			closeResponse1695(t, c)
			_ = c.Close()
			if took := ls.waitGone(t, 1, 3*time.Second); took > 300*time.Millisecond {
				t.Errorf("the client's FIN ended the linger only after %v", took)
			}
		})
	})
}

// TestLingerCountsTowardMaxConns1695: with MaxConns=2 and two connections
// lingering, a third is not served until one of them is really closed.
func TestLingerCountsTowardMaxConns1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		// Both must still linger when the third is dialled; the silent clients
		// keep them for about 500 ms after their responses, so this is all but
		// certain, and a try that misses it is made again on a new server.
		var ls *lingerServer1695
		for try := 0; ; try++ {
			ls = startLingerServer1695(t, eng, 2)
			for range 2 {
				c, err := net.DialTimeout("tcp", ls.addr, 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = c.Close() }()
				closeResponse1695(t, c)
			}
			if ls.gone.Load() == 0 {
				break
			}
			if try == 2 {
				t.Fatalf("in 3 tries a lingering connection closed before the third was dialled")
			}
		}
		third, err := net.DialTimeout("tcp", ls.addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = third.Close() }()
		if _, err := io.WriteString(third, "GET /stays-open HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		_ = third.SetReadDeadline(time.Now().Add(10 * time.Second))
		br := bufio.NewReader(third)
		if _, err := br.Peek(1); err != nil {
			// io_uring's multishot accept can take a connection the limit then
			// refuses, closing it at once (Config.MaxConns): refused while both
			// slots are held is the limit counting the lingering connections.
			if ls.gone.Load() != 0 {
				t.Fatalf("the third connection was not served after a slot was given back: %v", err)
			}
			return
		}
		if ls.gone.Load() == 0 {
			t.Fatal("the third connection was served while two lingering connections held both MaxConns slots")
		}
	})
}

// openFDs1695 counts the process's open descriptors.
func openFDs1695(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	return len(ents)
}

// TestLingerLeavesNoDescriptor1695: many lingering closes, ended every way
// (the client's FIN, the time bound), leave the process's descriptor count
// where it was.
func TestLingerLeavesNoDescriptor1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		ls := startLingerServer1695(t, eng, 0)
		before := openFDs1695(t)
		const n = 40
		var held []net.Conn
		for i := range n {
			c, err := net.DialTimeout("tcp", ls.addr, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			closeResponse1695(t, c)
			if i%2 == 0 {
				_ = c.Close()
			} else {
				held = append(held, c) // silent: ended by the time bound
			}
		}
		ls.waitGone(t, n, 5*time.Second)
		for _, c := range held {
			_ = c.Close()
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			after := openFDs1695(t)
			if after <= before {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d descriptors open after the lingering closes, %d before", after, before)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}

// TestLingerNotForClientClose1695: a close the client asked for
// (Connection: close on the request) does not linger: OnDisconnect follows
// the response at once even though the client keeps its socket open.
func TestLingerNotForClientClose1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		for _, tc := range []struct{ name, req string }{
			{"connection-close", "GET /stays-open HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"},
			{"http1.0", "GET /stays-open HTTP/1.0\r\nHost: x\r\n\r\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ls := startLingerServer1695(t, eng, 0)
				c, err := net.DialTimeout("tcp", ls.addr, 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := io.WriteString(c, tc.req); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadAll(c); err != nil {
					t.Fatal(err)
				}
				if took := ls.waitGone(t, 1, 3*time.Second); took > 200*time.Millisecond {
					t.Errorf("a client's own close was held %v (it must not linger)", took)
				}
			})
		}
	})
}

// TestLingerByteBoundWaitsForDelivery1695: a client that reads a large
// server-closed response slowly and meanwhile sends far more than the byte
// bound (a pipelined upload) must still get the whole response, then a clean
// end: the bound stops the reading, it does not close while the response is
// still in the send queue (HARD 1).
func TestLingerByteBoundWaitsForDelivery1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		addr := startServer421(t, eng, lingerRoutes1695(false))
		// flood: more than 1 MiB, written while the body is read; the writes
		// stall once the server reads no more, and give up at the stop.
		// half-close: a little more than the byte bound, then the client's FIN
		// (shutdown of its write side) while the body is still being read
		// slowly: the FIN must not end the linger while the response is queued.
		for _, tc := range []struct {
			name     string
			total    int
			halfDone bool
			pause    time.Duration
		}{
			{"flood", 2 << 20, false, time.Millisecond},
			{"half-close", 256<<10 + 32<<10, true, 5 * time.Millisecond},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := dialSmallRcvBuf1695(t, addr)
				_ = c.SetDeadline(time.Now().Add(30 * time.Second))
				if _, err := io.WriteString(c, "GET /big-close HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				br := bufio.NewReaderSize(pacedReader1695{c, tc.pause}, 16<<10)
				if _, err := br.Peek(1); err != nil {
					t.Fatalf("first byte: %v", err)
				}
				quit, sent := make(chan struct{}), make(chan int, 1)
				go func() {
					chunk := bytes.Repeat([]byte("x"), 32<<10)
					n := 0
					for n < tc.total {
						select {
						case <-quit:
							sent <- n
							return
						default:
						}
						_ = c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
						k, err := c.Write(chunk[:min(len(chunk), tc.total-n)])
						n += k
						if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
							break
						}
					}
					if tc.halfDone && n >= tc.total {
						_ = c.CloseWrite()
					}
					<-quit
					sent <- n
				}()
				readWholeThenEOF1695(t, br, lingerBody1695)
				close(quit)
				t.Logf("the client sent %d bytes while it read", <-sent)
			})
		}
	})
}

// pacedReader1695 is slowReaderLinger1695 with its pause given.
type pacedReader1695 struct {
	c     net.Conn
	pause time.Duration
}

func (r pacedReader1695) Read(p []byte) (int, error) {
	time.Sleep(r.pause)
	return r.c.Read(p[:min(len(p), 16<<10)])
}

// TestLingerErrorAnswers1695: a 413 (body too large) and a 417 (expectation
// refused) are answered while the client is still sending its body. The client
// must get the answer and then a clean end, with no reset for the body it sent
// after it (below the byte bound): without the linger the server has closed
// with the body unread.
func TestLingerErrorAnswers1695(t *testing.T) {
	lingerEngineRun1695(t, func(t *testing.T, eng celeris.EngineType) {
		ls := startLingerServerCfg1695(t, eng, func(c *celeris.Config) {
			c.MaxRequestBodySize = 1 << 10
			c.OnExpectContinue = func(_, path string, _ [][2]string) bool { return path != "/refuse" }
		})
		// The 413: a body over the 1 KiB limit. The 417: a body under it, so the
		// limit does not answer first and the expectation is what is refused.
		for _, tc := range []struct {
			name, head, status string
			bodyLen            int
		}{
			{"413", fmt.Sprintf("POST /stays-open HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", 128<<10), "413", 128 << 10},
			{"417", fmt.Sprintf("POST /refuse HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", 512), "417", 512},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, err := net.DialTimeout("tcp", ls.addr, 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := io.WriteString(c, tc.head); err != nil {
					t.Fatal(err)
				}
				br := bufio.NewReader(c)
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatalf("answer: %v", err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				if got := fmt.Sprint(resp.StatusCode); got != tc.status {
					t.Fatalf("status %s, want %s", got, tc.status)
				}
				if rest, err := io.ReadAll(br); err != nil || len(rest) != 0 {
					t.Fatalf("after the answer: %d bytes, %v; want a clean end", len(rest), err)
				}
				// The body the client was still sending.
				_, _ = c.Write(bytes.Repeat([]byte("y"), tc.bodyLen))
				time.Sleep(100 * time.Millisecond)
				if err := soError1695(t, c); err != nil {
					t.Fatalf("the body sent after the %s was answered with a reset (SO_ERROR %v)", tc.status, err)
				}
			})
		}
	})
}
