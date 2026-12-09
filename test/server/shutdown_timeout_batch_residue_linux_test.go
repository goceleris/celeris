//go:build linux

package celeris_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// TestShutdownTimeoutAbandonBatchResidue covers what the abandon at
// ShutdownTimeout leaves on purpose (celeris#1573): a request a worker (loop)
// had already taken from its connection when the deadline passed may still run
// its handler after the Start call returned, but NOTHING that handler writes
// reaches a client, because the abandon shut its connection down.
//
// One worker (loop). It is kept busy in /short while connection A sends
// GET /hang and connection C sends GET /probe, so that when /short returns the
// worker takes both requests in one batch (io_uring: two recv completions in
// one pass of the CQ ring; epoll: two readable connections in one
// epoll_wait), and /hang, first, holds it. /probe waits behind /hang in that
// batch. The deadline passes and the Start call returns with /hang inside.
//
//   - stuck: ShutdownTimeout 500 ms, /hang released 300 ms after the return.
//   - short-timeout: ShutdownTimeout 100 ms and /hang released at once after
//     the return, so the worker goes on inside its 250 ms send-drain floor,
//     where it still reads requests; an idle keep-alive connection E, open
//     since before the shutdown, then sends a request too.
//
// Asserted, every cell: zero bytes reach C and E after their /ping answers.
// Logged: whether /probe ran after the return. On io_uring it must have run
// (its recv completion was in the batch, so the request was read before the
// stall): otherwise the cell did not exercise its case and fails. On epoll
// and adaptive the request is read from the socket only when the loop gets to
// it, after the abandon shut the connection down for reading, so it may not
// run; either way no byte may reach the client.
func TestShutdownTimeoutAbandonBatchResidue(t *testing.T) {
	cells := []stallCell{
		{"epoll", celeris.Epoll, false},
		{"io_uring", celeris.IOUring, false},
		{"adaptive", celeris.Adaptive, false},
	}
	modes := []struct {
		name         string
		timeout      time.Duration
		releaseAfter time.Duration
	}{
		{"stuck", 500 * time.Millisecond, 300 * time.Millisecond},
		{"short-timeout", 100 * time.Millisecond, 0},
	}
	for _, cell := range cells {
		for _, mode := range modes {
			t.Run(cell.name+"/"+mode.name, func(t *testing.T) {
				var (
					shortIn   = make(chan struct{}, 1)
					hangIn    = make(chan struct{}, 1)
					release   = make(chan struct{})
					probeRan  atomic.Int64
					probe2Ran atomic.Int64
				)
				released := false
				let := func() {
					if !released {
						released = true
						close(release)
					}
				}
				t.Cleanup(let)
				var (
					s      *celeris.Server
					addr   string
					cancel context.CancelFunc
					done   chan error
				)
				for until := time.Now().Add(15 * time.Second); ; {
					addr = freeAddr(t)
					s = celeris.New(celeris.Config{Engine: cell.eng, Addr: addr, Workers: 1, ShutdownTimeout: mode.timeout})
					s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
					s.GET("/short", func(c *celeris.Context) error {
						shortIn <- struct{}{}
						time.Sleep(150 * time.Millisecond)
						return c.String(200, "short")
					})
					s.GET("/hang", func(c *celeris.Context) error {
						hangIn <- struct{}{}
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
					s.GET("/probe2", func(c *celeris.Context) error {
						probe2Ran.Add(1)
						return c.String(200, "late-probe2")
					})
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
				if info := s.EngineInfo(); info == nil {
					t.Fatal("no engine info")
				} else if w := info.Metrics.Workers; (cell.eng == celeris.Adaptive && (w < 1 || w > 2)) || (cell.eng != celeris.Adaptive && w != 1) {
					t.Fatalf("not exercised: %d workers, want one (adaptive: one per sub-engine)", w)
				}

				// A, C, E and H, each accepted and served once, so each is in
				// the worker's table with its next read armed.
				type kc struct {
					c  net.Conn
					br *bufio.Reader
				}
				dialServed := func(name string) kc {
					c, err := net.Dial("tcp", addr)
					if err != nil {
						t.Fatalf("not exercised: dial %s: %v", name, err)
					}
					t.Cleanup(func() { _ = c.Close() })
					br := bufio.NewReader(c)
					if _, err := c.Write([]byte("GET /ping HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
						t.Fatalf("not exercised: %s: %v", name, err)
					}
					_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
					resp, err := http.ReadResponse(br, nil)
					if err != nil {
						t.Fatalf("not exercised: %s: /ping: %v", name, err)
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					_ = c.SetReadDeadline(time.Time{})
					return kc{c, br}
				}
				a, cc, e, h := dialServed("A"), dialServed("C"), dialServed("E"), dialServed("H")

				// The worker is busy in /short while A's and C's requests arrive.
				if _, err := h.c.Write([]byte("GET /short HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
					t.Fatal(err)
				}
				select {
				case <-shortIn:
				case <-time.After(10 * time.Second):
					t.Fatal("not exercised: /short never started")
				}
				if _, err := a.c.Write([]byte("GET /hang HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
				if _, err := cc.c.Write([]byte("GET /probe HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
					t.Fatal(err)
				}
				select {
				case <-hangIn:
				case <-time.After(10 * time.Second):
					t.Fatal("not exercised: /hang never started")
				}
				time.Sleep(50 * time.Millisecond)
				if n := probeRan.Load(); n != 0 {
					t.Fatalf("not exercised: /probe ran before the shutdown (%d), it was not behind /hang", n)
				}

				begin := time.Now()
				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("Start returned %v", err)
					}
				case <-time.After(stallHold + 10*time.Second):
					t.Fatal("the Start call never returned")
				}
				took := time.Since(begin)
				if took > stallMax {
					t.Fatalf("not exercised: the Start call returned after %v, not at the deadline", took)
				}
				if n := probeRan.Load(); n != 0 {
					t.Fatalf("not exercised: /probe ran before the Start call returned (%d)", n)
				}

				time.Sleep(mode.releaseAfter)
				let()
				if mode.name == "short-timeout" {
					// A request on a connection the worker had in its table, sent
					// while the worker is inside its drain floor.
					_, _ = e.c.Write([]byte("GET /probe2 HTTP/1.1\r\nHost: x\r\n\r\n"))
				}
				time.Sleep(1500 * time.Millisecond)

				readRest := func(k kc) ([]byte, error) {
					_ = k.c.SetReadDeadline(time.Now().Add(2 * time.Second))
					return io.ReadAll(k.br)
				}
				gotC, errC := readRest(cc)
				gotE, errE := readRest(e)
				gotA, _ := readRest(a)
				t.Logf("%s/%s: Start returned after %v; after the return /probe ran %d, /probe2 ran %d; C read %d bytes %q (err %v), E read %d bytes %q (err %v), A read %q",
					cell.name, mode.name, took.Round(10*time.Millisecond), probeRan.Load(), probe2Ran.Load(),
					len(gotC), trimForLog(gotC), errC, len(gotE), trimForLog(gotE), errE, trimForLog(gotA))
				if len(gotC) != 0 {
					t.Errorf("%d bytes reached the client of the request in the stuck worker's batch: %q", len(gotC), trimForLog(gotC))
				}
				if len(gotE) != 0 {
					t.Errorf("%d bytes reached the client of a connection the abandon had shut down: %q", len(gotE), trimForLog(gotE))
				}
				if len(gotA) != 0 {
					t.Errorf("%d bytes of the stuck handler's late response reached its client: %q", len(gotA), trimForLog(gotA))
				}
				if cell.eng == celeris.IOUring && probeRan.Load() != 1 {
					t.Errorf("not exercised: /probe ran %d times after the return, want 1 (its request was read in the stuck worker's batch)", probeRan.Load())
				}
			})
		}
	}
}
