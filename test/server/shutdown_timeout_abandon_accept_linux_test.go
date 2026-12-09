//go:build linux

package celeris_test

import (
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// TestShutdownTimeoutNoHandlerAfterAbandon forces the order of celeris#1573's
// late-write defect: a connection reaches the listener of a worker (loop) that
// is stuck in an inline handler, before the shutdown's deadline, and the stuck
// handler is released only after the Start call has returned. After the
// abandon at the deadline no handler may start: the request that connection
// sent is never served, and no byte reaches its client.
//
// One worker (loop), so the connection can only go to the stuck one. On
// io_uring at the base tier (no DEFER_TASKRUN) the kernel completes an armed
// accept while the worker is stuck, so the connection is accepted before the
// abandon and is in no table the abandon walks; on epoll it waits in the
// listen socket's queue. Adaptive is run for whichever engine it serves with.
//
// A cell that did not exercise its case fails: the stuck handler must be
// inside before the connection is made, the connection's request must not
// have been served before the shutdown began, and the Start call must return
// with the handler still inside.
func TestShutdownTimeoutNoHandlerAfterAbandon(t *testing.T) {
	cells := []stallCell{
		{"epoll", celeris.Epoll, false},
		{"io_uring", celeris.IOUring, false},
		{"adaptive", celeris.Adaptive, false},
	}
	for _, cell := range cells {
		t.Run(cell.name, func(t *testing.T) {
			var (
				entered  = make(chan struct{}, 4)
				release  = make(chan struct{})
				probeRan atomic.Int64
			)
			released := false
			let := func() {
				if !released {
					released = true
					close(release)
				}
			}
			t.Cleanup(let)
			mk := func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: cell.eng, Addr: addr, Workers: 1, ShutdownTimeout: stallTimeout})
				s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
				s.GET("/hang", func(c *celeris.Context) error {
					entered <- struct{}{}
					select {
					case <-release:
					case <-time.After(stallHold):
					}
					return c.String(200, "late-hang")
				})
				s.GET("/probe", func(c *celeris.Context) error {
					probeRan.Add(1)
					return c.String(200, "late-probe")
				})
				return s
			}
			var (
				s      *celeris.Server
				addr   string
				cancel context.CancelFunc
				done   chan error
			)
			for until := time.Now().Add(15 * time.Second); ; {
				addr = freeAddr(t)
				s = mk(addr)
				var ctx context.Context
				ctx, cancel = context.WithCancel(context.Background())
				done = make(chan error, 1)
				go func() { done <- s.StartWithContext(ctx) }()
				err := waitDrainOrderReady(addr, done)
				if err == nil {
					break
				}
				cancel()
				if isRingENOMEM(err) && time.Now().Before(until) {
					time.Sleep(10 * time.Millisecond)
					continue
				}
				t.Fatalf("%s: the server did not start: %v", cell.name, err)
			}
			t.Cleanup(cancel)
			info := s.EngineInfo()
			if info == nil {
				t.Fatal("no engine info")
			}
			// Adaptive reports the sum of its two sub-engines, one worker
			// (loop) each; only the active one listens.
			if w := info.Metrics.Workers; cell.eng == celeris.Adaptive && (w < 1 || w > 2) {
				t.Fatalf("not exercised: %d workers, want 1 per sub-engine", w)
			} else if cell.eng != celeris.Adaptive && w != 1 {
				t.Fatalf("not exercised: %d workers, want 1", w)
			}

			// The worker gets stuck in /hang.
			a, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			if _, err := a.Write([]byte("GET /hang HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("not exercised: the /hang handler never started")
			}

			// The connection the defect is about: made, and its request sent,
			// while the only worker is stuck.
			b, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatalf("not exercised: the connection to the stuck worker was not made: %v", err)
			}
			defer func() { _ = b.Close() }()
			if _, err := b.Write([]byte("GET /probe HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
				t.Fatalf("not exercised: the request to the stuck worker was not sent: %v", err)
			}
			time.Sleep(200 * time.Millisecond) // the kernel takes the connection (io_uring base: accepts it)
			if n := probeRan.Load(); n != 0 {
				t.Fatalf("not exercised: /probe was served %d times before the shutdown began (the worker was not stuck)", n)
			}

			begin := time.Now()
			cancel()
			var startErr error
			select {
			case startErr = <-done:
			case <-time.After(stallHold + 10*time.Second):
				t.Fatal("the Start call never returned")
			}
			took := time.Since(begin)
			if startErr != nil {
				t.Fatalf("Start returned %v", startErr)
			}
			if took > stallMax {
				t.Fatalf("not exercised: the Start call returned after %v, not at the deadline", took)
			}
			select {
			case <-release:
				t.Fatal("not exercised: the handler was released before the return")
			default:
			}
			if n := probeRan.Load(); n != 0 {
				t.Fatalf("/probe was served %d times before the Start call returned", n)
			}

			// After the return: the stuck handler returns, and the worker unwinds.
			let()
			time.Sleep(1500 * time.Millisecond) // past the engines' 250 ms send-drain floor
			_ = b.SetReadDeadline(time.Now().Add(2 * time.Second))
			got, rerr := io.ReadAll(b)
			_ = a.SetReadDeadline(time.Now().Add(2 * time.Second))
			gotA, _ := io.ReadAll(a)
			t.Logf("%s: Start returned after %v; after the return: /probe served %d times; the waiting client read %d bytes (%q, err %v); the stuck request's client read %q",
				cell.name, took.Round(10*time.Millisecond), probeRan.Load(), len(got), trimForLog(got), rerr, trimForLog(gotA))
			if n := probeRan.Load(); n != 0 {
				t.Errorf("a handler started after the Start call had returned (after the abandon): /probe served %d times", n)
			}
			if len(got) != 0 {
				t.Errorf("%d bytes reached the client of the connection made while the worker was stuck: %q", len(got), trimForLog(got))
			}
			if strings.Contains(string(gotA), "late-") {
				t.Errorf("the late response of the stuck handler reached its client: %q", trimForLog(gotA))
			}
		})
	}
}

func trimForLog(b []byte) string {
	if len(b) > 120 {
		return string(b[:120]) + "..."
	}
	return string(b)
}
