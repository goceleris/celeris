//go:build linux

package celeris

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// drainLog1589 is a slog.Handler that adds up what the native engines log at
// Debug when a graceful shutdown drains a listener's accept queue before its
// close (celeris#1589): the queue's length when the drain began, the
// connections it accepted, and the connections still queued at the close,
// which the close resets ("left_at_close"). Every other record is dropped.
type drainLog1589 struct {
	queued, accepted, left atomic.Int64
}

func (d *drainLog1589) Enabled(context.Context, slog.Level) bool { return true }
func (d *drainLog1589) WithAttrs([]slog.Attr) slog.Handler       { return d }
func (d *drainLog1589) WithGroup(string) slog.Handler            { return d }
func (d *drainLog1589) Handle(_ context.Context, r slog.Record) error {
	if !strings.Contains(r.Message, "drained the listener's accept queue") {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "queued":
			d.queued.Add(a.Value.Int64())
		case "accepted":
			d.accepted.Add(a.Value.Int64())
		case "left_at_close":
			d.left.Add(a.Value.Int64())
		}
		return true
	})
	return nil
}

// acceptQueue1589 is the number of connections in the accept queues of the
// listening sockets on local port, as the kernel lists them (/proc/net/tcp and
// tcp6, state 0A, rx_queue); -1 when neither file can be read.
func acceptQueue1589(port int) int {
	suffix := fmt.Sprintf(":%04X", port)
	n, read := 0, false
	for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		read = true
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 5 || f[3] != "0A" || !strings.HasSuffix(f[1], suffix) {
				continue
			}
			if _, rx, ok := strings.Cut(f[4], ":"); ok {
				if v, err := strconv.ParseInt(rx, 16, 64); err == nil {
					n += int(v)
				}
			}
		}
	}
	if !read {
		return -1
	}
	return n
}

// TestShutdownServesTheQueuedConnections1589 is the strict half of the
// shutdown's drain (celeris#1589): connections fully established and sitting
// in the listener's accept queue before the shutdown starts are every one
// accepted and answered, none reset and none left unanswered, on epoll,
// io_uring and adaptive, by Server.Shutdown ("shutdown") and by a cancel of
// StartWithContext's context ("cancel").
//
// The server runs two loops (Workers: 2, the minimum; io_uring may run fewer
// where RLIMIT_MEMLOCK funds fewer rings), and requests to /hold keep each of
// them in a handler, so none accepts: connections to /hold are
// opened until both handlers are in (one that lands on a held loop waits in
// its queue and is answered like the others). The test then connects n
// clients, each of which sends its request (TCP_DEFER_ACCEPT hands a
// connection to the accept queue with its first bytes), and waits until the
// kernel lists all n in the listener's queue (a PREMISE, not a sleep). The
// shutdown begins, the handler is released, and every one of the n must be
// answered. Which path accepted them (the drain at the listener's close, or
// an ordinary accept before it) is logged, not asserted.
func TestShutdownServesTheQueuedConnections1589(t *testing.T) {
	const n = 32
	for _, e := range nativeEngines1589 {
		for _, how := range []string{"shutdown", "cancel"} {
			t.Run(e.String()+"/"+how, func(t *testing.T) {
				requireEngine1589(t, e)
				port := port1589(t)
				addr := "127.0.0.1:" + strconv.Itoa(port)
				drains := &drainLog1589{}
				s := New(Config{Engine: e, Workers: 2, Addr: addr, ShutdownTimeout: 10 * time.Second, Logger: slog.New(drains)})
				entered := make(chan struct{}, 8)
				release := make(chan struct{})
				var releaseOnce sync.Once
				let := func() { releaseOnce.Do(func() { close(release) }) }
				t.Cleanup(let)
				s.GET("/hold", func(c *Context) error {
					select {
					case entered <- struct{}{}:
					default: // a /hold served after the release
					}
					<-release
					return c.String(http.StatusOK, "held")
				})
				s.GET("/x", func(c *Context) error { return c.String(http.StatusOK, "x") })
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- s.StartWithContext(ctx) }()
				for dl := time.Now().Add(20 * time.Second); s.Addr() == nil; time.Sleep(2 * time.Millisecond) {
					select {
					case err := <-done:
						t.Fatalf("%v did not start: %v", e, err)
					default:
					}
					if time.Now().After(dl) {
						t.Fatalf("%v did not start", e)
					}
				}
				dial := func() net.Conn {
					c, err := net.DialTimeout("tcp", addr, 3*time.Second)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = c.Close() })
					_ = c.SetDeadline(time.Now().Add(20 * time.Second))
					return c
				}
				// Hold every loop the engine runs (io_uring runs as many workers as
				// RLIMIT_MEMLOCK funds, which can be one). A /hold that lands on a
				// loop already held waits in that loop's accept queue.
				loops := 2
				if p := s.EventLoopProvider(); p != nil {
					loops = p.NumWorkers()
				}
				var holds []net.Conn
				for in := 0; in < loops; {
					if len(holds) == 16 {
						t.Fatalf("PREMISE: %d connections to /hold, %d of %d handlers entered", len(holds), in, loops)
					}
					b := dial()
					if _, err := io.WriteString(b, "GET /hold HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
					holds = append(holds, b)
					select {
					case <-entered:
						in++
					case <-time.After(300 * time.Millisecond):
					}
				}
				waiting := len(holds) - loops
				conns := make([]net.Conn, n)
				for i := range conns {
					conns[i] = dial()
					if _, err := io.WriteString(conns[i], "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
				}
				q := -1
				for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
					if q = acceptQueue1589(port); q >= n+waiting {
						break
					}
				}
				if q != n+waiting {
					t.Fatalf("PREMISE: the kernel lists %d connections in the listeners' accept queues, want the %d the held loops have not accepted (%d of them to /hold)", q, n+waiting, waiting)
				}
				shut := make(chan error, 1)
				if how == "shutdown" {
					go func() {
						sctx, scancel := context.WithTimeout(context.Background(), 15*time.Second)
						defer scancel()
						shut <- s.Shutdown(sctx)
					}()
				} else {
					cancel()
					shut <- nil
				}
				// Server.Shutdown runs Engine.Shutdown, which does not wait, and
				// then cancels Listen's context: by now the held loop will see
				// the cancel at its next turn, with the n still queued.
				time.Sleep(100 * time.Millisecond)
				let()
				answered, reset, eof, other := 0, 0, 0, 0
				first := ""
				for _, c := range append(conns, holds[loops:]...) {
					resp, err := http.ReadResponse(bufio.NewReader(c), nil)
					if err == nil {
						_, err = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
					switch {
					case err == nil && resp.StatusCode == http.StatusOK:
						answered++
					case errors.Is(err, syscall.ECONNRESET):
						reset++
					case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
						eof++
					default:
						other++
						if first == "" {
							first = fmt.Sprint(err)
						}
					}
				}
				select {
				case <-done:
				case <-time.After(20 * time.Second):
					t.Fatal("the server did not stop")
				}
				if err := <-shut; err != nil {
					t.Errorf("Shutdown: %v", err)
				}
				t.Logf("celeris1589 queued before shutdown: engine=%v how=%s queued=%d (of them to /hold: %d) answered=%d reset=%d unanswered_eof=%d other=%d first_other=%q drain_queued=%d drain_accepted=%d left_at_close=%d",
					e, how, n+waiting, waiting, answered, reset, eof, other, first, drains.queued.Load(), drains.accepted.Load(), drains.left.Load())
				if answered != n+waiting {
					t.Errorf("%d of the %d connections queued before the shutdown were answered: %d reset, %d closed unanswered, %d other (%s); want every one answered", answered, n+waiting, reset, eof, other, first)
				}
			})
		}
	}
}

// TestShutdownUnderNewConnections1589: one server, a stream of new
// connections (each sends its request at once), a graceful stop in the middle
// of it, by Server.Shutdown ("shutdown") and by a cancel of StartWithContext's
// context ("cancel").
//
// STRICT: no connection a native server accepted goes unanswered (client
// connections that failed after their handshake, minus those no process
// accepted, by the server's AcceptCount), and nothing else fails.
// REPORTED, never asserted (what the kernel decides): the connections the
// client saw established that the server never accepted (the kernel's window
// at the listener's close: a handshake still in progress, or a connection
// TCP_DEFER_ACCEPT held back), the connect(2) calls that were reset, and the
// connections the drain left queued at the close (left_at_close, from the
// engines' Debug record). std is the reference: it reports its own losses.
// Rounds: CELERIS_1589_SHUTDOWN_ROUNDS (default 10).
func TestShutdownUnderNewConnections1589(t *testing.T) {
	rounds := 10
	if v, err := strconv.Atoi(os.Getenv("CELERIS_1589_SHUTDOWN_ROUNDS")); err == nil && v > 0 {
		rounds = v
	}
	for _, e := range allEngines1589 {
		for _, how := range []string{"shutdown", "cancel"} {
			t.Run(e.String()+"/"+how, func(t *testing.T) {
				requireEngine1589(t, e)
				var served, refused, lost, other, dials, accepts, hsReset int
				var lostAt []string
				firstOther := ""
				drains := &drainLog1589{}
				for range rounds {
					addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
					s := New(Config{Engine: e, Workers: 2, Addr: addr, ShutdownTimeout: 10 * time.Second, Logger: slog.New(drains)})
					s.GET("/who", func(c *Context) error { return c.String(http.StatusOK, "A") })
					ctx, cancel := context.WithCancel(context.Background())
					done := make(chan error, 1)
					go func() { done <- s.StartWithContext(ctx) }()
					for dl := time.Now().Add(20 * time.Second); s.Addr() == nil; time.Sleep(2 * time.Millisecond) {
						if time.Now().After(dl) {
							cancel()
							t.Fatalf("%v did not start", e)
						}
					}
					var mu sync.Mutex
					var term atomic64
					stop := make(chan struct{})
					var wg sync.WaitGroup
					for range 4 {
						wg.Go(func() {
							for {
								select {
								case <-stop:
									return
								default:
								}
								c, err := net.DialTimeout("tcp", addr, 2*time.Second)
								if err != nil {
									mu.Lock()
									switch {
									case errors.Is(err, syscall.ECONNREFUSED):
										refused++
									case errors.Is(err, syscall.ECONNRESET):
										// connect(2) itself was reset: the handshake was
										// in flight when the listener closed. The kernel's
										// window; the connection was never established.
										hsReset++
									default:
										other++
										if firstOther == "" {
											firstOther = err.Error()
										}
									}
									mu.Unlock()
									time.Sleep(time.Millisecond)
									continue
								}
								_ = c.SetDeadline(time.Now().Add(5 * time.Second))
								_, werr := io.WriteString(c, "GET /who HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
								resp, err := http.ReadResponse(bufio.NewReader(c), nil)
								mu.Lock()
								dials++
								if werr == nil && err == nil {
									_, _ = io.Copy(io.Discard, resp.Body)
									_ = resp.Body.Close()
									served++
								} else {
									lost++
									lostAt = append(lostAt, term.since())
								}
								mu.Unlock()
								_ = c.Close()
								time.Sleep(500 * time.Microsecond)
							}
						})
					}
					time.Sleep(200 * time.Millisecond)
					term.mark()
					if how == "shutdown" {
						sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
						_ = s.Shutdown(sctx)
						scancel()
					} else {
						cancel()
					}
					select {
					case <-done:
					case <-time.After(15 * time.Second):
						t.Fatal("the server did not stop")
					}
					time.Sleep(100 * time.Millisecond)
					close(stop)
					wg.Wait()
					cancel()
					if info := s.EngineInfo(); info != nil {
						accepts += int(info.Metrics.AcceptCount)
					}
				}
				neverAccepted, acceptedUnanswered := -1, -1
				if e != Std {
					neverAccepted = dials - accepts
					acceptedUnanswered = lost - neverAccepted
				}
				t.Logf("celeris1589 shutdown: engine=%v how=%s rounds=%d established=%d served=%d refused=%d handshake_reset=%d lost_after_handshake=%d never_accepted=%d accepted_unanswered=%d left_at_close=%d drain_accepted=%d other=%d first_other=%q lost_at=%v",
					e, how, rounds, dials, served, refused, hsReset, lost, neverAccepted, acceptedUnanswered, drains.left.Load(), drains.accepted.Load(), other, firstOther, lostAt)
				if e != Std && (acceptedUnanswered > 0 || other != 0) {
					t.Errorf("%d connections accepted and then not answered, %d other failures, across the stop; want 0", acceptedUnanswered, other)
				}
			})
		}
	}
}

// atomic64 stamps a moment and reports times relative to it, for the log.
type atomic64 struct{ t0 atomic.Int64 }

func (a *atomic64) mark() { a.t0.Store(time.Now().UnixNano()) }
func (a *atomic64) since() string {
	t0 := a.t0.Load()
	if t0 == 0 {
		return "pre"
	}
	return strconv.FormatInt((time.Now().UnixNano()-t0)/1e6, 10) + "ms"
}
