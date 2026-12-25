//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1801, on the real engines: on epoll, io_uring and Adaptive, Shutdown
// waits for a detached HTTP/1.1 request until its handler has returned and done
// has been called, but no longer than its budget. It does not wait for a
// request that installed a close function (SetWSDetachClose) or took the raw
// write function (WSRawWriteFn), an upgraded one or a hijacked one.
//
//	go test -race -count=1 -run 1801 .
//
// An engine that does not start here is skipped, and a skip is not a pass.

// job1801 is one detached request: it writes "one", then waits for release,
// writes what tail says, closes its writer and calls done.
type job1801 struct {
	started chan struct{}
	release chan struct{}
	over    atomic.Int64 // UnixNano of done, 0 before
	once    sync.Once
}

func newJob1801(t *testing.T) *job1801 {
	j := &job1801{started: make(chan struct{}, 4096), release: make(chan struct{})}
	t.Cleanup(j.free)
	return j
}

func (j *job1801) free() { j.once.Do(func() { close(j.release) }) }

func (j *job1801) handler(tail []byte) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			defer func() {
				done()
				j.over.Store(time.Now().UnixNano())
			}()
			_ = sw.WriteHeader(200, nil)
			_, _ = sw.Write([]byte("one"))
			j.started <- struct{}{}
			<-j.release
			if len(tail) > 0 {
				_, _ = sw.Write(tail)
			}
			_ = sw.Close()
		}()
		return nil
	}
}

// client1801 reads everything the server sends on one connection.
type client1801 struct {
	conn net.Conn
	mu   sync.Mutex
	got  []byte
	err  error
	at   time.Time
	eof  chan struct{}
}

func read1801(conn net.Conn) *client1801 {
	c := &client1801{conn: conn, eof: make(chan struct{})}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := conn.Read(buf)
			c.mu.Lock()
			c.got = append(c.got, buf[:n]...)
			if err != nil {
				c.at = time.Now()
				if err != io.EOF {
					c.err = err
				}
				c.mu.Unlock()
				close(c.eof)
				return
			}
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *client1801) wait(t *testing.T, bound time.Duration) (got []byte, at time.Time, err error) {
	t.Helper()
	select {
	case <-c.eof:
	case <-time.After(bound):
		c.mu.Lock()
		n := len(c.got)
		c.mu.Unlock()
		t.Fatalf("not closed within %v; %d bytes read", bound, n)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got, c.at, c.err
}

// stop1801 is a Shutdown on its own goroutine.
type stop1801 struct {
	began time.Time
	ch    chan error
	err   error
	took  time.Duration
	ended bool
}

func shutdown1801(s *celeris.Server, budget time.Duration) *stop1801 {
	st := &stop1801{began: time.Now(), ch: make(chan error, 1)}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		st.ch <- s.Shutdown(ctx)
	}()
	return st
}

func (st *stop1801) running(d time.Duration) bool {
	if st.ended {
		return false
	}
	select {
	case st.err = <-st.ch:
		st.took, st.ended = time.Since(st.began), true
		return false
	case <-time.After(d):
		return true
	}
}

func (st *stop1801) wait(t *testing.T, bound time.Duration) time.Duration {
	t.Helper()
	if st.running(bound) {
		t.Fatalf("Shutdown did not return within %v", bound)
	}
	return st.took
}

func awaitStart1801(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("the request did not start")
	}
}

// routes1801 is where a test's routes are registered: a group marked Async in
// the async cells. With AsyncHandlers alone a route runs inline on the loop
// until a timed run of it blocks, so a test's first request would not reach the
// connection's dispatch goroutine.
func routes1801(c cell1768, s *celeris.Server) *celeris.RouteGroup {
	g := s.Group("")
	if c.async {
		g.Async()
	}
	return g
}

// portFree1801 fails the test unless addr can be bound again. Go's Listen sets
// no SO_REUSEPORT, so a listener the engine has left open refuses it.
func portFree1801(t *testing.T, addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Errorf("the port is not free after Shutdown returned: %v", err)
		return
	}
	_ = ln.Close()
}

// TestShutdownWaitsForDetachedRequest1801: done 600 ms after Shutdown, the
// whole response reaches the client, also with a WriteTimeout shorter than the
// wait (the wait is bounded by the budget alone, and the io_uring drain's clock
// is restamped when the wait ends), also with a response larger than the socket
// buffers.
func TestShutdownWaitsForDetachedRequest1801(t *testing.T) {
	const big = 4 << 20
	for _, c := range cells1768() {
		for _, v := range []struct {
			name string
			wt   time.Duration
			tail int
		}{{"short-tail", 0, 3}, {"write-timeout-below-wait", 500 * time.Millisecond, 3}, {"big-tail-write-timeout-below-wait", 500 * time.Millisecond, big}} {
			t.Run(c.name+"/"+v.name, func(t *testing.T) {
				j := newJob1801(t)
				tail := make([]byte, v.tail)
				for i := range tail {
					tail[i] = 'y'
				}
				s, addr := start1768(t, c, celeris.Config{WriteTimeout: v.wt, SocketSendBuf: 32 << 10}, func(s *celeris.Server) {
					routes1801(c, s).GET("/d", j.handler(tail))
				})
				conn := smallBuffers1768(t, addr)
				send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
				cl := read1801(conn)
				awaitStart1801(t, j.started)
				st := shutdown1801(s, 10*time.Second)
				if !st.running(900 * time.Millisecond) {
					t.Fatalf("Shutdown returned after %v, before done (err %v)", st.took, st.err)
				}
				j.free()
				raw, _, err := cl.wait(t, 10*time.Second)
				if err != nil {
					t.Errorf("client: %v after %d bytes", err, len(raw))
				}
				a := parse1768(t, "GET", raw)
				if want := "one" + string(tail); a.body != want {
					t.Errorf("body %d bytes, want %d", len(a.body), len(want))
				}
				took := st.wait(t, 10*time.Second)
				if st.err != nil || took > 5*time.Second {
					t.Errorf("Shutdown: %v after %v, want nil soon after done", st.err, took)
				}
				portFree1801(t, addr)
			})
		}
	}
}

// TestShutdownReturnsAtBudgetWithoutDone1801: done never called, Shutdown
// returns at its budget and the connection is closed.
func TestShutdownReturnsAtBudgetWithoutDone1801(t *testing.T) {
	const budget = 1500 * time.Millisecond
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			j := newJob1801(t)
			s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) { routes1801(c, s).GET("/d", j.handler(nil)) })
			conn := dial1768(t, addr)
			send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
			cl := read1801(conn)
			awaitStart1801(t, j.started)
			st := shutdown1801(s, budget)
			took := st.wait(t, 10*time.Second)
			portFree1801(t, addr)
			if took < budget-50*time.Millisecond || took > budget+time.Second {
				t.Errorf("Shutdown returned after %v, want the budget %v", took, budget)
			}
			if st.err != nil && !errors.Is(st.err, context.DeadlineExceeded) {
				t.Errorf("Shutdown: %v", st.err)
			}
			_, at, _ := cl.wait(t, 5*time.Second)
			if d := at.Sub(st.began); d < budget-50*time.Millisecond {
				t.Errorf("the connection was closed %v into the Shutdown, before the budget", d)
			}
		})
	}
}

// TestShutdownDoesNotWaitForOwnedOrToldStreams1801: a request with a close
// function, one that took the raw write function, an upgraded one and a
// hijacked one do not hold Shutdown, and the close function is called at once.
func TestShutdownDoesNotWaitForOwnedOrToldStreams1801(t *testing.T) {
	for _, c := range cells1768() {
		for _, shape := range []string{"close-func", "raw", "upgrade", "hijack"} {
			t.Run(c.name+"/"+shape, func(t *testing.T) {
				if shape == "hijack" && c.name == "iouring-async" {
					return // refused there (celeris#539): no hijacked connection
				}
				release := make(chan struct{})
				t.Cleanup(func() { close(release) })
				started := make(chan struct{}, 1)
				var told atomic.Int64
				s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
					routes1801(c, s).GET("/s", func(cx *celeris.Context) error {
						switch shape {
						case "close-func":
							cx.SetWSDetachClose(func() { told.Store(time.Now().UnixNano()) })
						case "upgrade":
							if !cx.UpgradeWebSocket(func([]byte) {}) {
								return errors.New("no upgrade")
							}
						case "hijack":
							nc, err := cx.Hijack()
							if err != nil {
								return err
							}
							t.Cleanup(func() { _ = nc.Close() })
						}
						done := cx.Detach()
						if shape == "raw" {
							cx.WSRawWriteFn()([]byte("RAW"))
						}
						go func() {
							defer done()
							<-release
						}()
						started <- struct{}{}
						return nil
					})
				})
				conn := dial1768(t, addr)
				send1768(t, conn, "GET /s HTTP/1.1\r\nHost: x\r\n\r\n")
				awaitStart1801(t, started)
				st := shutdown1801(s, 8*time.Second)
				if took := st.wait(t, 10*time.Second); took > time.Second {
					t.Errorf("Shutdown took %v: it waited for a %s request", took, shape)
				}
				if shape == "close-func" {
					if at := told.Load(); at == 0 || time.Unix(0, at).Sub(st.began) > time.Second {
						t.Errorf("the close function was not called at once (at %v)", at)
					}
				}
			})
		}
	}
}

// TestShutdownTellsStreamsAtOnceWhileItWaits1801: while Shutdown waits for one
// detached request, a stream with a close function is told at once, and the
// waited one is not cut.
func TestShutdownTellsStreamsAtOnceWhileItWaits1801(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			j := newJob1801(t)
			told := make(chan time.Time, 1)
			streaming := make(chan struct{}, 1)
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				routes1801(c, s).GET("/d", j.handler([]byte("two")))
				routes1801(c, s).GET("/sse", func(cx *celeris.Context) error {
					cx.SetWSDetachClose(func() { told <- time.Now() })
					done := cx.Detach()
					go func() {
						defer done()
						<-release
					}()
					streaming <- struct{}{}
					return nil
				})
			})
			sse := dial1768(t, addr)
			send1768(t, sse, "GET /sse HTTP/1.1\r\nHost: x\r\n\r\n")
			awaitStart1801(t, streaming)
			conn := dial1768(t, addr)
			send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
			cl := read1801(conn)
			awaitStart1801(t, j.started)
			st := shutdown1801(s, 10*time.Second)
			select {
			case at := <-told:
				if d := at.Sub(st.began); d > 500*time.Millisecond {
					t.Errorf("the stream was told %v into the Shutdown", d)
				}
			case <-time.After(2 * time.Second):
				t.Error("the stream was not told while the Shutdown waited")
			}
			if !st.running(500 * time.Millisecond) {
				t.Fatalf("Shutdown returned after %v, before done", st.took)
			}
			j.free()
			raw, _, _ := cl.wait(t, 10*time.Second)
			if a := parse1768(t, "GET", raw); a.body != "onetwo" {
				t.Errorf("body %q, want onetwo", a.body)
			}
			st.wait(t, 10*time.Second)
		})
	}
}

// TestShutdownClosesIdleConnsAtOnceWhileItWaits1801: 200 idle keep-alive
// connections are closed at once, not when the wait ends.
func TestShutdownClosesIdleConnsAtOnceWhileItWaits1801(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			j := newJob1801(t)
			s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				routes1801(c, s).GET("/d", j.handler([]byte("two")))
				routes1801(c, s).GET("/p", func(cx *celeris.Context) error { return cx.String(200, "ok") })
			})
			idle := idle1801(t, addr, 200)
			conn := dial1768(t, addr)
			send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
			cl := read1801(conn)
			awaitStart1801(t, j.started)
			st := shutdown1801(s, 10*time.Second)
			worst := closedBy1801(t, idle, st.began, 5*time.Second)
			t.Logf("the last of %d idle connections was closed %v into the Shutdown", len(idle), worst)
			if worst > 700*time.Millisecond {
				t.Errorf("idle connections closed only %v into the Shutdown", worst)
			}
			if !st.running(200 * time.Millisecond) {
				t.Fatalf("Shutdown returned after %v, before done", st.took)
			}
			j.free()
			raw, _, _ := cl.wait(t, 10*time.Second)
			if a := parse1768(t, "GET", raw); a.body != "onetwo" {
				t.Errorf("body %q, want onetwo", a.body)
			}
			st.wait(t, 10*time.Second)
		})
	}
}

func idle1801(t *testing.T, addr string, n int) []*client1801 {
	t.Helper()
	out := make([]*client1801, n)
	for i := range out {
		conn := dial1768(t, addr)
		send1768(t, conn, "GET /p HTTP/1.1\r\nHost: x\r\n\r\n")
		br := bufio.NewReader(conn)
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		r, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("idle conn %d: %v", i, err)
		}
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Fatalf("idle conn %d: %v", i, err)
		}
		_ = conn.SetReadDeadline(time.Time{})
		out[i] = read1801(conn)
	}
	return out
}

func closedBy1801(t *testing.T, conns []*client1801, since time.Time, bound time.Duration) (worst time.Duration) {
	t.Helper()
	for _, c := range conns {
		_, at, _ := c.wait(t, bound)
		worst = max(worst, at.Sub(since))
	}
	return worst
}

// TestShutdownPeerThatLeftEndsTheWait1801: a FIN or a reset of the waited
// connection ends the wait, also after bytes it sent.
func TestShutdownPeerThatLeftEndsTheWait1801(t *testing.T) {
	for _, c := range cells1768() {
		for _, how := range []string{"fin", "rst", "bytes-then-fin"} {
			t.Run(c.name+"/"+how, func(t *testing.T) {
				j := newJob1801(t)
				gone := make(chan struct{}, 4)
				s, addr := start1768(t, c, celeris.Config{OnDisconnect: func(string) { gone <- struct{}{} }}, func(s *celeris.Server) {
					routes1801(c, s).GET("/d", j.handler(nil))
				})
				conn := dial1768(t, addr)
				send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
				awaitStart1801(t, j.started)
				st := shutdown1801(s, 10*time.Second)
				if !st.running(600 * time.Millisecond) {
					t.Fatalf("Shutdown returned after %v, before the client left", st.took)
				}
				left := time.Since(st.began)
				switch how {
				case "fin":
					_ = conn.CloseWrite()
				case "rst":
					_ = conn.SetLinger(0)
					_ = conn.Close()
				case "bytes-then-fin":
					_, _ = conn.Write([]byte("zz"))
					time.Sleep(50 * time.Millisecond)
					_ = conn.CloseWrite()
				}
				if took := st.wait(t, 12*time.Second); took > left+2*time.Second {
					t.Errorf("Shutdown took %v, the client left %v into it", took, left)
				}
				select {
				case <-gone:
				case <-time.After(5 * time.Second):
					t.Error("no OnDisconnect")
				}
			})
		}
	}
}

// TestShutdownWaitTakesNoPipelinedRequest1801: a second request sent on a
// waited connection is not served. It closes the connection, as when serving,
// which ends the wait.
func TestShutdownWaitTakesNoPipelinedRequest1801(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			j := newJob1801(t)
			var second atomic.Int32
			s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				routes1801(c, s).GET("/d", j.handler([]byte("two")))
				routes1801(c, s).GET("/second", func(cx *celeris.Context) error {
					second.Add(1)
					return cx.String(200, "second")
				})
			})
			conn := dial1768(t, addr)
			send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
			cl := read1801(conn)
			awaitStart1801(t, j.started)
			st := shutdown1801(s, 10*time.Second)
			if !st.running(600 * time.Millisecond) {
				t.Fatalf("Shutdown returned after %v, before done", st.took)
			}
			sent := time.Since(st.began)
			send1768(t, conn, "GET /second HTTP/1.1\r\nHost: x\r\n\r\n")
			raw, at, err := cl.wait(t, 8*time.Second)
			t.Logf("after the second request: closed %v after it, %v, %q", at.Sub(st.began)-sent, err, raw)
			if took := st.wait(t, 10*time.Second); took > sent+2*time.Second {
				t.Errorf("Shutdown took %v; the second request went %v into it", took, sent)
			}
			if n := second.Load(); n != 0 {
				t.Errorf("the second request was served %d times", n)
			}
		})
	}
}

// TestShutdownWaitBesideARequestInProgress1801: the wait for a request in
// progress (a body still arriving) runs the gate that ends detached streams; it
// spares the request Shutdown waits for.
func TestShutdownWaitBesideARequestInProgress1801(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			j := newJob1801(t)
			s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				routes1801(c, s).GET("/d", j.handler([]byte("two")))
				routes1801(c, s).POST("/up", func(cx *celeris.Context) error { return cx.String(200, "got %d", len(cx.Body())) })
			})
			conn := dial1768(t, addr)
			send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
			cl := read1801(conn)
			awaitStart1801(t, j.started)
			up := dial1768(t, addr)
			send1768(t, up, "POST /up HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\nab")
			time.Sleep(100 * time.Millisecond)
			upc := read1801(up)
			st := shutdown1801(s, 10*time.Second)
			time.Sleep(700 * time.Millisecond) // past the gate's 250 ms
			send1768(t, up, "cd")
			raw, _, _ := upc.wait(t, 8*time.Second)
			if a := parse1768(t, "POST", raw); a.body != "got 4" {
				t.Errorf("upload answered %q", a.body)
			}
			if !st.running(300 * time.Millisecond) {
				t.Fatalf("Shutdown returned after %v, before done", st.took)
			}
			j.free()
			raw, _, _ = cl.wait(t, 8*time.Second)
			if a := parse1768(t, "GET", raw); a.body != "onetwo" {
				t.Errorf("body %q, want onetwo", a.body)
			}
			st.wait(t, 10*time.Second)
		})
	}
}

// TestShutdownTwoWaitedOneAfterTheOtherStaysInBudget1801: two waited requests
// end one after the other, the second close to the budget's end, beside a
// client that reads nothing of a third response: Shutdown ends with its budget.
func TestShutdownTwoWaitedOneAfterTheOtherStaysInBudget1801(t *testing.T) {
	const budget = 2 * time.Second
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			a, b, stuck := newJob1801(t), newJob1801(t), newJob1801(t)
			s, addr := start1768(t, c, celeris.Config{WriteTimeout: 30 * time.Second, SocketSendBuf: 32 << 10}, func(s *celeris.Server) {
				routes1801(c, s).GET("/a", a.handler([]byte("two")))
				routes1801(c, s).GET("/b", b.handler([]byte("two")))
				routes1801(c, s).GET("/stuck", stuck.handler(make([]byte, bigBody1768)))
			})
			var cls []*client1801
			for _, p := range []struct {
				path string
				j    *job1801
			}{{"/a", a}, {"/b", b}} {
				conn := dial1768(t, addr)
				send1768(t, conn, "GET "+p.path+" HTTP/1.1\r\nHost: x\r\n\r\n")
				cls = append(cls, read1801(conn))
				awaitStart1801(t, p.j.started)
			}
			third := smallBuffers1768(t, addr)
			send1768(t, third, "GET /stuck HTTP/1.1\r\nHost: x\r\n\r\n")
			awaitStart1801(t, stuck.started)
			st := shutdown1801(s, budget)
			time.Sleep(400 * time.Millisecond)
			stuck.free()
			time.Sleep(200 * time.Millisecond)
			a.free()
			time.Sleep(budget - 900*time.Millisecond)
			b.free()
			took := st.wait(t, 15*time.Second)
			t.Logf("Shutdown returned after %v (budget %v): %v", took, budget, st.err)
			if took > budget+700*time.Millisecond {
				t.Errorf("Shutdown took %v, past its budget %v", took, budget)
			}
			for i, cl := range cls {
				raw, _, _ := cl.wait(t, 8*time.Second)
				if r := parse1768(t, "GET", raw); r.body != "onetwo" {
					t.Errorf("client %d: body %q, want onetwo", i, r.body)
				}
			}
		})
	}
}

// TestShutdownWaitsForAThousandDetachedRequests1801: a thousand waited requests
// do not delay the idle connections' close, each gets its whole response, and
// no descriptor or goroutine is left.
func TestShutdownWaitsForAThousandDetachedRequests1801(t *testing.T) {
	const n = 1000
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			if testing.Short() {
				t.Skip("short")
			}
			fds, goroutines := open1801(t), runtime.NumGoroutine()
			t.Run("serve", func(t *testing.T) {
				j := newJob1801(t)
				s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
					routes1801(c, s).GET("/d", j.handler([]byte("two")))
					routes1801(c, s).GET("/p", func(cx *celeris.Context) error { return cx.String(200, "ok") })
				})
				idle := idle1801(t, addr, 200)
				cls := make([]*client1801, n)
				for i := range cls {
					conn := dial1768(t, addr)
					send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
					cls[i] = read1801(conn)
				}
				for range n {
					awaitStart1801(t, j.started)
				}
				st := shutdown1801(s, 30*time.Second)
				worst := closedBy1801(t, idle, st.began, 10*time.Second)
				if !st.running(time.Second) {
					t.Fatalf("Shutdown returned after %v, before done", st.took)
				}
				before := cpu1801()
				time.Sleep(2 * time.Second)
				cpu := cpu1801() - before
				t.Logf("%d waited requests: the last idle connection closed %v into the Shutdown; process CPU over 2 s of the wait %v (%v per 10 ms look, both loops and the test)", n, worst, cpu, cpu/200)
				if worst > 1500*time.Millisecond {
					t.Errorf("idle connections closed only %v into the Shutdown", worst)
				}
				j.free()
				for i, cl := range cls {
					raw, _, err := cl.wait(t, 20*time.Second)
					if r := parse1768(t, "GET", raw); r.body != "onetwo" || err != nil {
						t.Fatalf("client %d: body %q, %v", i, r.body, err)
					}
				}
				st.wait(t, 30*time.Second)
			})
			// The subtest's cleanups have closed the clients and stopped the
			// server.
			deadline := time.Now().Add(10 * time.Second)
			for {
				f, g := open1801(t), runtime.NumGoroutine()
				if f <= fds+4 && g <= goroutines+4 {
					return
				}
				if time.Now().After(deadline) {
					t.Errorf("left: %d descriptors (%d before), %d goroutines (%d before)", f, fds, g, goroutines)
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
		})
	}
}

func open1801(t *testing.T) int {
	t.Helper()
	e, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(e)
}

func cpu1801() time.Duration {
	var u syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &u)
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// TestShutdownWithoutDeadlineDoesNotWait1801: a Shutdown whose ctx has no
// deadline, a cancellable one included, waits for no request: a stream that
// stops only when a write fails is ended at once (celeris#806), a request that
// does not call done is closed, and a close function is called at once. So
// too when another request is finished and going out.
func TestShutdownWithoutDeadlineDoesNotWait1801(t *testing.T) {
	for _, c := range cells1768() {
		for _, ctxKind := range []string{"background", "cancellable"} {
			t.Run(c.name+"/"+ctxKind, func(t *testing.T) {
				var stop atomic.Bool
				t.Cleanup(func() { stop.Store(true) })
				started := make(chan struct{}, 4)
				told := make(chan time.Time, 1)
				ended := make(chan time.Time, 1)
				silent := newJob1801(t)
				s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
					routes1801(c, s).GET("/push", func(cx *celeris.Context) error {
						done := cx.Detach()
						sw := cx.StreamWriter()
						go func() {
							defer done()
							started <- struct{}{}
							for !stop.Load() {
								if _, err := sw.Write([]byte("tick\n")); err != nil {
									ended <- time.Now()
									return
								}
								time.Sleep(5 * time.Millisecond)
							}
						}()
						return nil
					})
					routes1801(c, s).GET("/silent", silent.handler(nil))
					routes1801(c, s).GET("/told", func(cx *celeris.Context) error {
						cx.SetWSDetachClose(func() { told <- time.Now() })
						done := cx.Detach()
						go func() {
							defer done()
							<-silent.release
						}()
						started <- struct{}{}
						return nil
					})
				})
				var clients []*client1801
				for _, path := range []string{"/push", "/silent", "/told"} {
					conn := dial1768(t, addr)
					send1768(t, conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
					clients = append(clients, read1801(conn))
				}
				awaitStart1801(t, started)
				awaitStart1801(t, started)
				awaitStart1801(t, silent.started)
				ctx, cancel := context.Background(), func() {}
				if ctxKind == "cancellable" {
					ctx, cancel = context.WithCancel(context.Background())
				}
				defer cancel()
				began := time.Now()
				done := make(chan error, 1)
				go func() { done <- s.Shutdown(ctx) }()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("Shutdown: %v", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("Shutdown did not return: it waits without a deadline")
				}
				for _, ch := range []struct {
					name string
					at   <-chan time.Time
				}{{"the push stream's write did not fail", ended}, {"the close function was not called", told}} {
					select {
					case at := <-ch.at:
						if d := at.Sub(began); d > 2*time.Second {
							t.Errorf("%s until %v into the Shutdown", ch.name, d)
						}
					case <-time.After(3 * time.Second):
						t.Error(ch.name)
					}
				}
				for _, cl := range clients {
					_, _, _ = cl.wait(t, 5*time.Second)
				}
			})
		}
	}
}

// The four sentences of Server.Shutdown's godoc on detached requests, one test
// each. queued1801 is larger than the socket buffers, so that most of it is
// still queued in the engine while the client reads nothing.
const queued1801 = 2 << 20

// writes1801 detaches, writes queued1801 bytes, reports queued, waits for
// release, then closes its writer and calls done. closeFn, when not nil, is
// installed as the close function before Detach.
func writes1801(queued chan<- struct{}, release <-chan struct{}, closeFn func()) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		if closeFn != nil {
			c.SetWSDetachClose(closeFn)
		}
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			defer done()
			_ = sw.WriteHeader(200, nil)
			piece := bytes.Repeat([]byte("q"), 64<<10)
			for range queued1801 / len(piece) {
				if _, err := sw.Write(piece); err != nil {
					break
				}
			}
			queued <- struct{}{}
			<-release
			_ = sw.Close()
		}()
		return nil
	}
}

// read1801All reads the whole response on conn and reports how many body bytes
// arrived and how the body ended: nil for a whole one (its last chunk),
// io.ErrUnexpectedEOF for one cut by the server's close.
func read1801All(t *testing.T, conn net.Conn) (n int, end error) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	r, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	got, err := io.Copy(io.Discard, r.Body)
	return int(got), err
}

func shutdownCtx1801(s *celeris.Server, deadline time.Duration) *stop1801 {
	if deadline > 0 {
		return shutdown1801(s, deadline)
	}
	st := &stop1801{began: time.Now(), ch: make(chan error, 1)}
	go func() { st.ch <- s.Shutdown(context.Background()) }()
	return st
}

// "Shutdown tells a detached HTTP/1.1 request that has a close function to end,
// and sends what it has queued."
func TestShutdownTellsAndSendsQueued1801(t *testing.T) {
	for _, c := range cells1768() {
		for _, deadline := range []time.Duration{20 * time.Second, 0} {
			t.Run(c.name+"/"+map[bool]string{true: "deadline", false: "no-deadline"}[deadline > 0], func(t *testing.T) {
				queued, release := make(chan struct{}, 1), make(chan struct{})
				t.Cleanup(func() { close(release) })
				told := make(chan time.Time, 1)
				s, addr := start1768(t, c, celeris.Config{SocketSendBuf: 32 << 10}, func(s *celeris.Server) {
					routes1801(c, s).GET("/q", writes1801(queued, release, func() { told <- time.Now() }))
				})
				conn := smallBuffers1768(t, addr)
				send1768(t, conn, "GET /q HTTP/1.1\r\nHost: x\r\n\r\n")
				awaitStart1801(t, queued)
				st := shutdownCtx1801(s, deadline)
				select {
				case at := <-told:
					if d := at.Sub(st.began); d > time.Second {
						t.Errorf("told %v into the Shutdown", d)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("the close function was not called")
				}
				if !st.running(500 * time.Millisecond) {
					t.Errorf("Shutdown returned after %v with bytes still queued", st.took)
				}
				if n, _ := read1801All(t, conn); n != queued1801 {
					t.Errorf("%d of the %d queued bytes arrived", n, queued1801)
				}
				st.wait(t, 10*time.Second)
			})
		}
	}
}

// "One without a close function is waited for until done is called and its
// response has been sent, but only when ctx has a deadline."
func TestShutdownWaitsForDoneAndSendOnlyWithADeadline1801(t *testing.T) {
	for _, c := range cells1768() {
		for _, deadline := range []time.Duration{20 * time.Second, 0} {
			t.Run(c.name+"/"+map[bool]string{true: "deadline", false: "no-deadline"}[deadline > 0], func(t *testing.T) {
				queued, release := make(chan struct{}, 1), make(chan struct{})
				var once sync.Once
				free := func() { once.Do(func() { close(release) }) }
				t.Cleanup(free)
				s, addr := start1768(t, c, celeris.Config{SocketSendBuf: 32 << 10}, func(s *celeris.Server) {
					routes1801(c, s).GET("/q", writes1801(queued, release, nil))
				})
				conn := smallBuffers1768(t, addr)
				send1768(t, conn, "GET /q HTTP/1.1\r\nHost: x\r\n\r\n")
				awaitStart1801(t, queued)
				st := shutdownCtx1801(s, deadline)
				if !st.running(600 * time.Millisecond) {
					t.Fatalf("Shutdown returned after %v with bytes still queued", st.took)
				}
				if deadline == 0 {
					// Not waited for: done is never called while the client
					// reads, and Shutdown returns.
					_, end := read1801All(t, conn)
					if end == nil {
						t.Error("the response ended whole without done")
					}
					st.wait(t, 3*time.Second)
					return
				}
				// Waited for until done: the client takes nothing yet.
				free()
				if !st.running(600 * time.Millisecond) {
					t.Fatalf("Shutdown returned after %v, before the response was sent", st.took)
				}
				if n, end := read1801All(t, conn); n != queued1801 || end != nil {
					t.Errorf("%d of %d bytes, ended with %v", n, queued1801, end)
				}
				if took := st.wait(t, 10*time.Second); took > 10*time.Second || st.err != nil {
					t.Errorf("Shutdown: %v after %v", st.err, took)
				}
			})
		}
	}
}

// "A stream that only stops when a write fails holds Shutdown until that
// deadline, so give it a close function."
func TestShutdownWriteFailStreamNeedsACloseFunction1801(t *testing.T) {
	const deadline = 2 * time.Second
	for _, c := range cells1768() {
		for _, withClose := range []bool{false, true} {
			t.Run(c.name+"/"+map[bool]string{true: "close-function", false: "none"}[withClose], func(t *testing.T) {
				var stop atomic.Bool
				t.Cleanup(func() { stop.Store(true) })
				started := make(chan struct{}, 1)
				s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
					routes1801(c, s).GET("/push", func(cx *celeris.Context) error {
						if withClose {
							cx.SetWSDetachClose(func() {})
						}
						done := cx.Detach()
						sw := cx.StreamWriter()
						go func() {
							defer done()
							started <- struct{}{}
							for !stop.Load() {
								if _, err := sw.Write([]byte("tick\n")); err != nil {
									return
								}
								time.Sleep(5 * time.Millisecond)
							}
						}()
						return nil
					})
				})
				conn := dial1768(t, addr)
				send1768(t, conn, "GET /push HTTP/1.1\r\nHost: x\r\n\r\n")
				cl := read1801(conn)
				awaitStart1801(t, started)
				st := shutdownCtx1801(s, deadline)
				took := st.wait(t, deadline+5*time.Second)
				if withClose && took > time.Second {
					t.Errorf("with a close function Shutdown took %v", took)
				}
				if !withClose && took < deadline-50*time.Millisecond {
					t.Errorf("without one Shutdown took %v, less than its deadline %v", took, deadline)
				}
				_, _, _ = cl.wait(t, 5*time.Second)
			})
		}
	}
}

// "Without a deadline, it is closed once what it has queued has been sent."
// done is never called. What is queued arrives whole and then the server closes.
// A connection with nothing queued, beside one still sending, is closed when the
// send drain has gone on: on epoll once the loop's queued responses are sent, on
// io_uring after the drain's first 250 ms (its close is logged, not bounded).
func TestShutdownWithoutDeadlineSendsQueuedThenCloses1801(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			idle := newJob1801(t)
			queued, release := make(chan struct{}, 1), make(chan struct{})
			t.Cleanup(func() { close(release) })
			s, addr := start1768(t, c, celeris.Config{SocketSendBuf: 32 << 10}, func(s *celeris.Server) {
				routes1801(c, s).GET("/idle", idle.handler(nil))
				routes1801(c, s).GET("/q", writes1801(queued, release, nil))
			})
			quiet := dial1768(t, addr)
			send1768(t, quiet, "GET /idle HTTP/1.1\r\nHost: x\r\n\r\n")
			cl := read1801(quiet)
			awaitStart1801(t, idle.started)
			slow := smallBuffers1768(t, addr)
			send1768(t, slow, "GET /q HTTP/1.1\r\nHost: x\r\n\r\n")
			awaitStart1801(t, queued)
			st := shutdownCtx1801(s, 0)
			// The one with bytes queued is not closed at once: what it has
			// queued is sent first. Neither is waited for: done is not called.
			if !st.running(700 * time.Millisecond) {
				t.Errorf("Shutdown returned after %v with bytes still queued", st.took)
			}
			n, end := read1801All(t, slow)
			t.Logf("without a deadline, read 700ms late: %d of %d queued bytes, then %v", n, queued1801, end)
			if n != queued1801 {
				t.Errorf("%d of the %d queued bytes arrived", n, queued1801)
			}
			if !errors.Is(end, io.ErrUnexpectedEOF) {
				t.Errorf("after the queued bytes: %v, want the server's close", end)
			}
			st.wait(t, 5*time.Second)
			_, at, _ := cl.wait(t, 5*time.Second)
			t.Logf("the request with nothing queued was closed %v into the Shutdown", at.Sub(st.began))
		})
	}
}

// "On std, a detached response ends when its handler returns." Shutdown does
// not wait for done there.
func TestShutdownStdDetachedEndsAtReturn1801(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(free)
	late := make(chan error, 1)
	s, addr := start1768(t, cell1768{"std", celeris.Std, false}, celeris.Config{}, func(s *celeris.Server) {
		s.GET("/d", func(c *celeris.Context) error {
			done := c.Detach()
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, nil); err != nil {
				return err
			}
			if _, err := sw.Write([]byte("one")); err != nil {
				return err
			}
			go func() {
				defer done()
				<-release
				_, err := sw.Write([]byte("two"))
				late <- err
			}()
			return nil
		})
	})
	conn := dial1768(t, addr)
	send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
	// The body ends whole while done has not been called.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	r, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || string(body) != "one" {
		t.Fatalf("body %q, %v; want the whole response \"one\"", body, err)
	}
	st := shutdown1801(s, 10*time.Second)
	if took := st.wait(t, 15*time.Second); took > 2*time.Second || st.err != nil {
		t.Errorf("Shutdown: %v after %v: it waited on std", st.err, took)
	}
	free()
	select {
	case err := <-late:
		if err == nil {
			t.Error("a write after the handler returned was accepted")
		}
	case <-time.After(5 * time.Second):
		t.Error("the late write did not return")
	}
}

// "While it waits for a detached request, it stops accepting and closes those
// silent connections at once." (io_uring, with a response going out: without
// the wait it accepts, and keeps a silent connection, for 250 ms.) "It" is a
// worker: one with no waited request keeps the 250 ms. So the test holds many
// waited requests and several responses going out, enough that both workers
// have some wherever the connections land.
func TestShutdownWaitingClosesSilentConns1801(t *testing.T) {
	const nWaited, nSending, nSilent = 16, 8, 8
	for _, c := range cells1768() {
		if c.eng != celeris.IOUring {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			j := newJob1801(t)
			big := make([]byte, 1<<20)
			sending := make(chan struct{}, nSending)
			s, addr := start1768(t, c, celeris.Config{SocketSendBuf: 32 << 10, DisableDeferAccept: true}, func(s *celeris.Server) {
				routes1801(c, s).GET("/d", j.handler([]byte("two")))
				routes1801(c, s).GET("/big", func(cx *celeris.Context) error {
					sending <- struct{}{}
					return cx.Blob(200, "application/octet-stream", big)
				})
			})
			var waited []*client1801
			for range nWaited {
				conn := dial1768(t, addr)
				send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
				waited = append(waited, read1801(conn))
			}
			for range nWaited {
				awaitStart1801(t, j.started)
			}
			slow := make([]*net.TCPConn, nSending)
			for i := range slow {
				slow[i] = smallBuffers1768(t, addr)
				send1768(t, slow[i], "GET /big HTTP/1.1\r\nHost: x\r\n\r\n")
			}
			for range nSending {
				awaitStart1801(t, sending)
			}
			var silent []*client1801
			for range nSilent {
				silent = append(silent, read1801(dial1768(t, addr)))
			}
			time.Sleep(200 * time.Millisecond) // accepted
			st := shutdown1801(s, 10*time.Second)
			worst := closedBy1801(t, silent, st.began, 5*time.Second)
			t.Logf("the last silent connection was closed %v into the Shutdown", worst)
			if worst > 200*time.Millisecond {
				t.Errorf("a silent connection was closed %v into the Shutdown", worst)
			}
			if late, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				_ = late.Close()
				t.Error("a new connection was accepted while Shutdown waited")
			}
			if !st.running(400 * time.Millisecond) {
				t.Fatalf("Shutdown returned after %v, before done", st.took)
			}
			for _, conn := range slow {
				_, _ = read1801All(t, conn)
			}
			j.free()
			for _, cl := range waited {
				_, _, _ = cl.wait(t, 8*time.Second)
			}
			st.wait(t, 10*time.Second)
		})
	}
}

// TestShutdownRequestInFlightIsNoDetachedWait1801: the guard for a running
// async handler that never detaches. It holds the connection's detach lock, and
// Shutdown does what it did: for 250 ms a request on an idle keep-alive
// connection is still answered and, on io_uring, so is a new connection.
func TestShutdownRequestInFlightIsNoDetachedWait1801(t *testing.T) {
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			const nSlow, nIdle = 8, 32
			entered := make(chan struct{}, nSlow)
			s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
				routes1801(c, s).GET("/slow", func(cx *celeris.Context) error {
					entered <- struct{}{}
					time.Sleep(800 * time.Millisecond)
					return cx.String(200, "slow")
				}).Async()
				routes1801(c, s).GET("/p", func(cx *celeris.Context) error { return cx.String(200, "ok") })
			})
			idle := make([]net.Conn, nIdle)
			brs := make([]*bufio.Reader, nIdle)
			ask := func(i int) bool {
				if _, err := io.WriteString(idle[i], "GET /p HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					return false
				}
				_ = idle[i].SetReadDeadline(time.Now().Add(3 * time.Second))
				r, err := http.ReadResponse(brs[i], nil)
				if err != nil {
					return false
				}
				_, err = io.ReadAll(r.Body)
				return err == nil && r.StatusCode == 200
			}
			for i := range idle {
				idle[i] = dial1768(t, addr)
				brs[i] = bufio.NewReader(idle[i])
				if !ask(i) {
					t.Fatalf("idle conn %d: no answer before the Shutdown", i)
				}
			}
			var slow []*client1801
			for range nSlow {
				conn := dial1768(t, addr)
				send1768(t, conn, "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n")
				slow = append(slow, read1801(conn))
			}
			for range nSlow {
				awaitStart1801(t, entered)
			}
			st := shutdown1801(s, 10*time.Second)
			time.Sleep(80 * time.Millisecond)
			served := 0
			for i := range idle {
				if ask(i) {
					served++
				}
			}
			t.Logf("%d of %d idle connections answered 80 ms into the Shutdown", served, nIdle)
			if served == 0 {
				t.Error("no request on an idle connection was answered: the reads stopped at once")
			}
			if c.eng == celeris.IOUring {
				fresh := 0
				for range 4 {
					conn, err := net.DialTimeout("tcp", addr, time.Second)
					if err != nil {
						continue
					}
					_, _ = io.WriteString(conn, "GET /p HTTP/1.1\r\nHost: x\r\n\r\n")
					_ = conn.SetReadDeadline(time.Now().Add(time.Second))
					if r, err := http.ReadResponse(bufio.NewReader(conn), nil); err == nil && r.StatusCode == 200 {
						fresh++
					}
					_ = conn.Close()
				}
				t.Logf("%d of 4 new connections answered", fresh)
				if fresh == 0 {
					t.Error("no new connection was answered inside the first 250 ms: the accept stopped at once")
				}
			}
			for i, cl := range slow {
				raw, _, _ := cl.wait(t, 8*time.Second)
				if a := parse1768(t, "GET", raw); a.body != "slow" {
					t.Errorf("slow %d: %q", i, a.body)
				}
			}
			st.wait(t, 10*time.Second)
		})
	}
}

// TestShutdownDetachAfterItBeganIsWaited1801: a handler that calls Detach after
// Shutdown began becomes a waited request from then on. done comes inside the
// budget and the client gets the whole response: with the Detach inside the
// drain's first 250 ms, past them, and past a WriteTimeout shorter than the
// handler.
func TestShutdownDetachAfterItBeganIsWaited1801(t *testing.T) {
	for _, c := range cells1768() {
		for _, v := range []struct {
			name  string
			after time.Duration // from the Shutdown to the Detach
			wt    time.Duration
		}{{"inside-250ms", 100 * time.Millisecond, 0}, {"past-250ms", 700 * time.Millisecond, 0}, {"past-write-timeout", 900 * time.Millisecond, 300 * time.Millisecond}} {
			t.Run(c.name+"/"+v.name, func(t *testing.T) {
				entered, detach := make(chan struct{}, 1), make(chan struct{})
				var once sync.Once
				free := func() { once.Do(func() { close(detach) }) }
				t.Cleanup(free)
				s, addr := start1768(t, c, celeris.Config{WriteTimeout: v.wt}, func(s *celeris.Server) {
					routes1801(c, s).GET("/late", func(cx *celeris.Context) error {
						entered <- struct{}{}
						<-detach
						done := cx.Detach()
						sw := cx.StreamWriter()
						go func() {
							defer done()
							_ = sw.WriteHeader(200, nil)
							_, _ = sw.Write([]byte("one"))
							time.Sleep(400 * time.Millisecond)
							_, _ = sw.Write([]byte("two"))
							_ = sw.Close()
						}()
						return nil
					})
				})
				conn := dial1768(t, addr)
				send1768(t, conn, "GET /late HTTP/1.1\r\nHost: x\r\n\r\n")
				cl := read1801(conn)
				awaitStart1801(t, entered)
				st := shutdown1801(s, 10*time.Second)
				time.Sleep(v.after)
				free()
				raw, _, err := cl.wait(t, 10*time.Second)
				if err != nil {
					t.Errorf("client: %v", err)
				}
				if a := parse1768(t, "GET", raw); a.body != "onetwo" {
					t.Errorf("body %q, want onetwo", a.body)
				}
				if took := st.wait(t, 15*time.Second); st.err != nil || took > 8*time.Second {
					t.Errorf("Shutdown: %v after %v", st.err, took)
				}
			})
		}
	}
}
