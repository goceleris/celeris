//go:build linux

package celeris_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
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
// Two workers (the least Config accepts; one where RLIMIT_MEMLOCK funds one
// io_uring ring). Sixteen connections H are served a /short (50 ms) request
// each, which keeps both workers busy; while they are, connection X0 sends
// GET /hang and the other fifteen X connections send GET /probe. When a worker
// is done with its /short requests it takes what its X connections sent in one
// batch (io_uring: their recv completions in one pass of the CQ ring; epoll:
// their readable events in one epoll_wait). The worker that has X0 meets
// /hang first and is held by it; the /probe requests of its connections wait
// behind /hang in that batch. The other worker answers its share before the
// deadline. The deadline passes and the Start call returns with /hang inside.
//
//   - stuck: ShutdownTimeout 500 ms, /hang released 300 ms after the return.
//   - short-timeout: ShutdownTimeout 100 ms and /hang released at once after
//     the return, so the worker goes on inside its 250 ms send-drain floor,
//     where it still reads requests; idle keep-alive connections E, open since
//     before the shutdown, then send /probe2.
//
// Asserted, every cell: zero bytes reach the X connections that were not
// answered when the Start call returned, the E connections, or X0; the abandon
// does not leave them open. Counted by a flag set as the Start call returns:
// the /probe handlers that started after it. On io_uring at least one must
// have (the request was read in the stuck worker's batch, before the stall), or
// the cell did not exercise its case and fails; on epoll and adaptive a
// request is read from its socket only when the loop reaches it, after the
// abandon shut the connection for reading, so it may not run: only the bytes
// are asserted there. A cell in which no X connection was left waiting at the
// deadline fails as not exercised.
func TestShutdownTimeoutAbandonBatchResidue(t *testing.T) {
	const nH, nX, nE = 16, 16, 8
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
					shortIn = make(chan struct{}, nH)
					hangIn  = make(chan struct{}, 4)
					release = make(chan struct{})
					plog    = newProbeLog()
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
					s = celeris.New(celeris.Config{Engine: cell.eng, Addr: addr, Workers: 2, ShutdownTimeout: mode.timeout})
					s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
					s.GET("/short", func(c *celeris.Context) error {
						shortIn <- struct{}{}
						time.Sleep(50 * time.Millisecond)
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
					s.GET("/probe", func(c *celeris.Context) error { return plog.handle(c, "late-probe") })
					s.GET("/probe2", func(c *celeris.Context) error { return plog.handle(c, "late-probe2") })
					var ctx context.Context
					ctx, cancel = context.WithCancel(context.Background())
					done = make(chan error, 1)
					plog.reset()
					go func() {
						err := s.StartWithContext(ctx)
						plog.markReturned()
						done <- err
					}()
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
				} else if w := info.Metrics.Workers; w < 1 || w > 4 {
					t.Fatalf("not exercised: %d workers", w)
				}

				// Every connection is accepted and served one /ping first, so it
				// is in a worker's table with its next read armed.
				dialServed := func(name string, id int) *probeConn {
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
					return &probeConn{c: c, br: br, id: id}
				}
				hs, xs, es := make([]*probeConn, nH), make([]*probeConn, nX), make([]*probeConn, nE)
				// X connections are numbered 0 to nX-1 and E connections from eBase
				// (the i of their request, which names the handler's record).
				const eBase = 100
				for i := range hs {
					hs[i] = dialServed("H", -1)
				}
				for i := range xs {
					xs[i] = dialServed("X", i)
				}
				for i := range es {
					es[i] = dialServed("E", eBase+i)
				}

				// Both workers get busy in /short while the X requests are sent.
				for _, h := range hs {
					if _, err := h.c.Write([]byte("GET /short HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case <-shortIn:
				case <-time.After(10 * time.Second):
					t.Fatal("not exercised: /short never started")
				}
				if _, err := xs[0].c.Write([]byte("GET /hang HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
					t.Fatal(err)
				}
				for _, x := range xs[1:] {
					if _, err := x.c.Write([]byte("GET /probe?i=" + strconv.Itoa(x.id) + " HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case <-hangIn:
				case <-time.After(15 * time.Second):
					t.Fatal("not exercised: /hang never started")
				}
				time.Sleep(100 * time.Millisecond)
				waiting := classifyAnswered(xs[1:], 300*time.Millisecond)
				if len(waiting) == 0 {
					t.Fatalf("not exercised: all %d /probe connections were answered before the deadline, none waited behind /hang", nX-1)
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
				select {
				case <-release:
					t.Fatal("not exercised: /hang was released before the return")
				default:
				}

				time.Sleep(mode.releaseAfter)
				let()
				if mode.name == "short-timeout" {
					// Requests on connections the worker had in its table, sent
					// while it is inside its drain floor.
					for _, e := range es {
						_, _ = e.c.Write([]byte("GET /probe2?i=" + strconv.Itoa(e.id) + " HTTP/1.1\r\nHost: x\r\n\r\n"))
					}
				}
				time.Sleep(1500 * time.Millisecond)

				// readRest reads what arrived for ks after the return. late is how
				// many of the connections got bytes that the server wrote after the
				// return (or that no handler of the server made). With anyBytesLate
				// every byte counts as late: the E connections' requests were sent
				// after the return, and X0's response was never to be delivered.
				readRest := func(ks []*probeConn, anyBytesLate bool) (n, open, late int, sample []byte) {
					for _, k := range ks {
						_ = k.c.SetReadDeadline(time.Now().Add(2 * time.Second))
						b, err := io.ReadAll(k.br)
						n += len(b)
						if len(b) > 0 && sample == nil {
							sample = b
						}
						if ne, ok := err.(net.Error); ok && ne.Timeout() {
							open++
						}
						if len(b) == 0 {
							continue
						}
						if why := plog.lateBytes(k.id); why != "" || anyBytesLate {
							late++
							t.Errorf("connection %d: %d bytes reached its client after the return (%s): %q", k.id, len(b), why, trimForLog(b))
						}
					}
					return
				}
				nW, openW, lateW, sampleW := readRest(waiting, false)
				nE2, _, lateE, _ := readRest(es, true)
				nA, _, _, sampleA := readRest(xs[:1], true)
				lateStarts, endedAfter := plog.lateStartsBelow(eBase), plog.endedAfterReturn()
				t.Logf("%s/%s: %d of %d /probe connections waiting at the deadline; Start returned after %v; after the return %d /probe handlers started and %d handlers returned; the waiting clients read %d bytes (%q), %d late, %d left open; E read %d bytes (%d late); the stuck request's client read %d bytes (%q)",
					cell.name, mode.name, len(waiting), nX-1, took.Round(10*time.Millisecond), lateStarts, endedAfter,
					nW, trimForLog(sampleW), lateW, openW, nE2, lateE, nA, trimForLog(sampleA))
				if openW != 0 {
					t.Errorf("%d connections of the stuck worker were left open: their descriptors were not closed", openW)
				}
				if cell.eng == celeris.IOUring && lateStarts == 0 {
					t.Errorf("not exercised: no /probe handler started after the return (the requests were to be read in the stuck worker's batch, before the stall)")
				}
			})
		}
	}
}
