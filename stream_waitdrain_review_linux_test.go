//go:build linux

package celeris

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Rows added by the review of celeris#1542: the async-mode inline route, a
// mark above the limit and a wait after Close, an AsyncHandlers server (which
// does not move a route off the loop), and HTTP/2 on the native engines over
// h2c.

// A server in async mode (one Async route registered) whose other route is
// inline: the inline handler detaches and starts a goroutine that paces itself.
// This is the flushInline / async-mode wake path, which a server with only the
// inline route (sync mode) never reaches. Also probes the loop guard in the
// tryInline path of async mode.
func TestWaitDrainNativeAsyncModeInlineRoutePaced(t *testing.T) {
	for _, e := range []EngineType{Epoll, IOUring} {
		t.Run(e.String(), func(t *testing.T) {
			res := make(chan wdStreamResult, 1)
			guard := make(chan wdProbe, 1)
			tr := newWdTrace(32 << 20)
			wdReportOnFailure(t, e.String(), tr)
			addr, _ := wdStartNative(t, e, Config{}, func(s *Server) {
				s.GET("/async", func(c *Context) error { return c.String(200, "ok") }).Async()
				paced := wdPacedTraced(wdRoute{goro: true}, 32<<20, 64<<10, 2<<20, 256<<10, res, tr)
				s.GET("/x", func(c *Context) error {
					return paced(c)
				})
				s.GET("/guard", func(c *Context) error {
					sw := c.StreamWriter()
					done := c.Detach()
					defer done()
					_ = sw.WriteHeader(200, nil)
					_, _ = sw.Write(make([]byte, 1<<20))
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					guard <- wdProbeOf(ctx, sw)
					return sw.Close()
				})
			})
			got, err := wdSlowGetTraced("http://"+addr+"/x", 256<<10, 2*time.Millisecond, tr)
			out := wdWait(t, res, 60*time.Second, "writer")
			if err != nil || got != 32<<20 || out.err != nil {
				t.Fatalf("got %d (err %v), writer err %v", got, err, out.err)
			}
			if out.waits == 0 {
				t.Errorf("never waited")
			}
			t.Logf("%v async-mode inline route: %d waits, max unsent %d KiB", e, out.waits, out.maxUnsent>>10)
			nc := wdHold(t, addr, "/guard")
			p := wdWait(t, guard, 10*time.Second, "guard probe")
			_ = nc
			if !errors.Is(p.err, ErrWaitOnLoop) || p.elapsed > 200*time.Millisecond {
				t.Errorf("inline handler in async mode after Detach: WaitDrain = %v after %v, want ErrWaitOnLoop at once", p.err, p.elapsed)
			}
		})
	}
}

// WaitDrain and Unsent after the StreamWriter was closed, client slow: must not
// hang; nil (drained) or net.ErrClosed. Also a mark above the 64 MiB limit
// returns nil at once.
func TestWaitDrainNativeAfterCloseAndHugeMark(t *testing.T) {
	for _, e := range []EngineType{Epoll, IOUring} {
		t.Run(e.String(), func(t *testing.T) {
			type outT struct {
				huge       wdProbe
				afterClose error
				took       time.Duration
				unsentPost int
			}
			res := make(chan outT, 1)
			addr, _ := wdStartNative(t, e, Config{WriteTimeout: -1}, func(s *Server) {
				s.GET("/x", func(c *Context) error {
					sw := c.StreamWriter()
					done := c.Detach()
					go func() {
						var o outT
						defer func() { done(); res <- o }()
						_ = sw.WriteHeader(200, nil)
						for range 64 {
							if _, err := sw.Write(make([]byte, 64<<10)); err != nil {
								o.afterClose = fmt.Errorf("write: %w", err)
								return
							}
						}
						start := time.Now()
						u := sw.Unsent()
						err := sw.WaitDrain(context.Background(), 1<<30)
						o.huge = wdProbe{unsent: u, err: err, elapsed: time.Since(start)}
						_ = sw.Close()
						ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
						defer cancel()
						start = time.Now()
						o.afterClose = sw.WaitDrain(ctx, 0)
						o.took = time.Since(start)
						o.unsentPost = sw.Unsent()
					}()
					return nil
				})
			})
			go func() {
				time.Sleep(800 * time.Millisecond)
				_, _ = wdSlowGet("http://"+addr+"/x", 256<<10, time.Millisecond)
			}()
			o := wdWait(t, res, 30*time.Second, "after close")
			if o.huge.err != nil || o.huge.elapsed > 200*time.Millisecond {
				t.Errorf("mark 1 GiB with %d unsent: %v after %v, want nil at once", o.huge.unsent, o.huge.err, o.huge.elapsed)
			}
			if o.afterClose != nil && !errors.Is(o.afterClose, net.ErrClosed) {
				t.Errorf("WaitDrain after Close = %v after %v", o.afterClose, o.took)
			}
			t.Logf("%v: huge-mark %+v; after Close: %v after %v, unsent then %d", e, o.huge, o.afterClose, o.took, o.unsentPost)
		})
	}
}

// Config.AsyncHandlers alone does not move a route off the loop (celeris#356: an
// inheriting route starts inline until the adaptive promotion): a handler that
// detaches and waits in the handler itself, on the first request, gets
// ErrWaitOnLoop.
func TestWaitDrainNativeAsyncHandlersAloneKeepsTheRouteOnTheLoop(t *testing.T) {
	for _, e := range []EngineType{Epoll, IOUring} {
		t.Run(e.String(), func(t *testing.T) {
			got := make(chan wdProbe, 1)
			addr, _ := wdStartNative(t, e, Config{AsyncHandlers: true}, func(s *Server) {
				s.GET("/x", func(c *Context) error {
					sw := c.StreamWriter()
					done := c.Detach()
					defer done()
					_ = sw.WriteHeader(200, nil)
					_, _ = sw.Write(make([]byte, 1<<20))
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					got <- wdProbeOf(ctx, sw)
					return sw.Close()
				})
			})
			nc := wdHold(t, addr, "/x")
			_ = nc
			p := wdWait(t, got, 10*time.Second, "probe")
			t.Logf("%v AsyncHandlers=true, unmarked route, first request: WaitDrain=%v after %v", e, p.err, p.elapsed)
			if !errors.Is(p.err, ErrWaitOnLoop) || p.elapsed > 200*time.Millisecond {
				t.Errorf("WaitDrain = %v after %v, want ErrWaitOnLoop at once: the route is on the loop", p.err, p.elapsed)
			}
		})
	}
}

// The HTTP/2 rows on a real native engine over
// h2c (prior knowledge), not in memory: Async route, inline route, and a server
// with Config.AsyncHandlers.
func TestWaitDrainNativeHTTP2Rows(t *testing.T) {
	type row struct {
		name      string
		async     bool
		serverAsy bool
		size      int
		wantErr   error
	}
	rows := []row{
		{"async route, 512 KiB (over the window)", true, false, 512 << 10, nil},
		{"inline route, 200 KiB", false, false, 200 << 10, ErrWaitOnLoop},
		{"AsyncHandlers server, default route, 512 KiB", false, true, 512 << 10, ErrWaitOnLoop},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			for _, e := range []EngineType{Epoll, IOUring, Adaptive} {
				t.Run(e.String(), func(t *testing.T) {
					res := make(chan wdProbe, 1)
					addr, _ := wdStartNative(t, e, Config{AsyncHandlers: r.serverAsy}, func(s *Server) {
						rt := s.GET("/x", func(c *Context) error {
							sw := c.StreamWriter()
							if err := sw.WriteHeader(200, nil); err != nil {
								return err
							}
							if _, err := sw.Write(make([]byte, r.size)); err != nil {
								return err
							}
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							res <- wdProbeOf(ctx, sw)
							return sw.Close()
						})
						if r.async {
							rt.Async()
						}
					})
					var protos http.Protocols
					protos.SetUnencryptedHTTP2(true)
					cl := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Protocols: &protos}}
					resp, err := cl.Get("http://" + addr + "/x")
					if err != nil {
						t.Fatal(err)
					}
					n, _ := io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if resp.ProtoMajor != 2 || n != int64(r.size) {
						t.Fatalf("proto %d, body %d", resp.ProtoMajor, n)
					}
					p := wdWait(t, res, 10*time.Second, "probe")
					t.Logf("Unsent=%d WaitDrain=%v after %v", p.unsent, p.err, p.elapsed)
					if p.elapsed > 200*time.Millisecond {
						t.Errorf("WaitDrain took %v", p.elapsed)
					}
					if r.wantErr == nil && p.err != nil || r.wantErr != nil && !errors.Is(p.err, r.wantErr) {
						t.Errorf("WaitDrain = %v, want %v", p.err, r.wantErr)
					}
				})
			}
		})
	}
}

// The look at the sockets that the paced test prints on a failure works on a
// real connection pair: both buffer sizes are read, and the kernel's rows of
// both ends are found.
func TestWdSockLookReadsBuffersAndQueuesOfAPair(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	acc := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			acc <- nil
			return
		}
		acc <- c
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if s := wdWait(t, acc, 10*time.Second, "accept"); s != nil {
		defer func() { _ = s.Close() }()
	}
	s := wdSockLook(c, 123)
	if s.err != "" || s.snd <= 0 || s.rcv <= 0 || s.got != 123 || s.srvPort != ln.Addr().(*net.TCPAddr).Port || s.cliPort == 0 {
		t.Fatalf("look = %+v, want both buffer sizes and the ports of the pair", s)
	}
	q := wdTCPQueues(s.srvPort, s.cliPort)
	if q == "" {
		t.Fatal("no kernel queues text")
	}
	t.Logf("client SO_SNDBUF %d, SO_RCVBUF %d; kernel queues %s", s.snd, s.rcv, q)
	_ = c.Close()
	if s := wdSockLook(c, 1); s.err == "" && s.snd >= 0 {
		t.Fatalf("a closed conn was read: %+v", s)
	}
	if k := wdKernelSettings(); !strings.Contains(k, "tcp_wmem") || !strings.Contains(k, "GOMAXPROCS") {
		t.Fatalf("kernel settings = %q", k)
	}
}
