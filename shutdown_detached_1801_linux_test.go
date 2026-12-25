//go:build linux

package celeris_test

import (
	"bufio"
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
					s.GET("/d", j.handler(tail))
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
			s, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) { s.GET("/d", j.handler(nil)) })
			conn := dial1768(t, addr)
			send1768(t, conn, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
			cl := read1801(conn)
			awaitStart1801(t, j.started)
			st := shutdown1801(s, budget)
			took := st.wait(t, 10*time.Second)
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
					s.GET("/s", func(cx *celeris.Context) error {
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
				s.GET("/d", j.handler([]byte("two")))
				s.GET("/sse", func(cx *celeris.Context) error {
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
				s.GET("/d", j.handler([]byte("two")))
				s.GET("/p", func(cx *celeris.Context) error { return cx.String(200, "ok") })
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
					s.GET("/d", j.handler(nil))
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
				s.GET("/d", j.handler([]byte("two")))
				s.GET("/second", func(cx *celeris.Context) error {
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
				s.GET("/d", j.handler([]byte("two")))
				s.POST("/up", func(cx *celeris.Context) error { return cx.String(200, "got %d", len(cx.Body())) })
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
				s.GET("/a", a.handler([]byte("two")))
				s.GET("/b", b.handler([]byte("two")))
				s.GET("/stuck", stuck.handler(make([]byte, bigBody1768)))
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
					s.GET("/d", j.handler([]byte("two")))
					s.GET("/p", func(cx *celeris.Context) error { return cx.String(200, "ok") })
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
