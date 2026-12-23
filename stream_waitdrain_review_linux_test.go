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
			// The client reads nothing until the writer has found more than the
			// mark unsent: "never waited" then cannot come from a client that kept
			// pace with the writer on a loaded runner (celeris#1542).
			fw := newWdFirstWait()
			addr, _ := wdStartNative(t, e, Config{}, func(s *Server) {
				s.GET("/async", func(c *Context) error { return c.String(200, "ok") }).Async()
				paced := wdPacedTraced(wdRoute{goro: true}, 32<<20, 64<<10, 2<<20, 256<<10, res, tr, fw)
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
			got, err := wdSlowGetTraced("http://"+addr+"/x", 256<<10, 2*time.Millisecond, tr, fw, 2<<20)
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

// The stalled-client row of the async-mode inline route: a client that never
// reads, on the same server shape as the paced test above (one Async route
// makes the server async mode, the inline route detaches and starts a writer
// goroutine). With nothing read, the kernel's queues fill at any load and the
// engine must report more than 2 MiB unsent; WaitDrain must then really block
// (a ctx deadline ends it with DeadlineExceeded after the deadline, not at
// once), and when the client starts reading the wait must wake and drain to 0:
// the flushInline / async-mode wake path. Not reaching the mark is a failure,
// never a skip: the bytes the kernel refused have to be held and reported.
func TestWaitDrainNativeAsyncModeInlineRouteStalled(t *testing.T) {
	const mark = 2 << 20
	for _, e := range []EngineType{Epoll, IOUring} {
		t.Run(e.String(), func(t *testing.T) {
			type outcome struct {
				err          error // the writer's own failure before the wait
				unsentAtMark int
				deadline     error
				deadlineIn   time.Duration
				after        error
				unsentAfter  int
			}
			got := make(chan outcome, 1)
			release := make(chan struct{})
			waited := make(chan struct{}) // closed when the writer's deadline wait is over (or the writer ended)
			addr, _ := wdStartNative(t, e, Config{WriteTimeout: -1}, func(s *Server) {
				s.GET("/async", func(c *Context) error { return c.String(200, "ok") }).Async()
				s.GET("/x", func(c *Context) error { // inline: the handler runs on the loop
					sw := c.StreamWriter()
					done := c.Detach()
					go func() {
						var o outcome
						waitedClosed := false
						defer func() {
							if !waitedClosed {
								close(waited)
							}
							done()
							got <- o
						}()
						if o.err = sw.WriteHeader(200, nil); o.err != nil {
							return
						}
						buf := make([]byte, 64<<10)
						limit := time.Now().Add(30 * time.Second)
						for {
							if o.unsentAtMark = sw.Unsent(); o.unsentAtMark > mark {
								break
							}
							if time.Now().After(limit) {
								o.err = fmt.Errorf("the engine never reported more than %d KiB unsent within 30s with a client that reads nothing (last seen %d KiB): a product failure", mark>>10, o.unsentAtMark>>10)
								return
							}
							if _, o.err = sw.Write(buf); o.err != nil {
								return
							}
						}
						dctx, dcancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
						start := time.Now()
						o.deadline = sw.WaitDrain(dctx, 0)
						o.deadlineIn = time.Since(start)
						dcancel()
						waitedClosed = true
						close(waited)
						select {
						case <-release: // the client starts reading now
						case <-time.After(30 * time.Second):
							o.err = errors.New("the client was never released")
							return
						}
						actx, acancel := context.WithTimeout(context.Background(), 30*time.Second)
						defer acancel()
						o.after = sw.WaitDrain(actx, 0)
						o.unsentAfter = sw.Unsent()
						_ = sw.Close()
					}()
					return nil
				})
			})
			nc := wdHold(t, addr, "/x")
			// The writer reaches the mark by itself (no pace of ours is involved) and
			// then waits 300 ms under a deadline: release the client only after the
			// writer says that wait is over, however long both took on this runner.
			select {
			case <-waited:
			case <-time.After(60 * time.Second):
				t.Fatalf("the writer did not finish its deadline wait within 60s with a client that reads nothing: the mark was not reached or WaitDrain did not end")
			}
			close(release)
			go func() { _, _ = io.Copy(io.Discard, nc) }()
			o := wdWait(t, got, 60*time.Second, "outcome")
			if o.err != nil {
				t.Fatalf("writer: %v", o.err)
			}
			if o.unsentAtMark <= mark {
				t.Errorf("Unsent = %d at the mark check, want more than %d", o.unsentAtMark, mark)
			}
			if !errors.Is(o.deadline, context.DeadlineExceeded) || o.deadlineIn < 250*time.Millisecond || o.deadlineIn > 5*time.Second {
				t.Errorf("WaitDrain with a client that reads nothing = %v after %v, want DeadlineExceeded after about 300ms", o.deadline, o.deadlineIn)
			}
			if o.after != nil || o.unsentAfter != 0 {
				t.Errorf("after the client reads: WaitDrain = %v, Unsent = %d, want nil and 0", o.after, o.unsentAfter)
			}
			t.Logf("%v async-mode inline route, stalled client: %d KiB unsent at the mark, deadline wait %v", e, o.unsentAtMark>>10, o.deadlineIn)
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
