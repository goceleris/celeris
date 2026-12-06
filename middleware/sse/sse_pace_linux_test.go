//go:build linux

package sse_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/adaptive"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/probe"
	"github.com/goceleris/celeris/middleware/sse"
)

// A producer faster than its client, on the native engines: Client.Send in
// blocking mode and ClientPolicyBlock wait for the client instead of being cut
// at 64 MiB unsent (celeris#1542 gave the StreamWriter the wait). Run them with
// -race.

const (
	paceEvent = 64 << 10 // the payload of one event
	paceTotal = 96 << 20 // more than the 64 MiB the engine holds for a client

	// paceSlow is the sleep of a slow client after each MiB it reads: about
	// 50 MB/s, slow enough that a producer, even under -race, is more than 64 MiB
	// ahead of it by the end of the stream when nothing makes it wait.
	paceSlow = 20 * time.Millisecond
)

var paceBody = strings.Repeat("x", paceEvent)

// paceEngines are the engines the rows run on; std is the control of the rows
// that ask for it.
func paceEngines() []celeris.EngineType {
	return []celeris.EngineType{celeris.Epoll, celeris.IOUring, celeris.Adaptive}
}

// paceSkipUnlessIOUring skips a row that needs io_uring where it cannot run,
// and fails it under CELERIS_REQUIRE_IOURING_WORKERS=1, as the other native
// tests do.
func paceSkipUnlessIOUring(t *testing.T) {
	t.Helper()
	p := probe.Probe()
	if p.IOUringTier >= celerisengine.High && p.ProvidedBuffers {
		return
	}
	if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
		t.Fatalf("io_uring tier=%v kernel=%s: no usable io_uring, and CELERIS_REQUIRE_IOURING_WORKERS=1 forbids skipping", p.IOUringTier, p.KernelVersion)
	}
	t.Skipf("io_uring tier=%v kernel=%s: no usable io_uring", p.IOUringTier, p.KernelVersion)
}

// paceServer starts a server on a free port with the routes register adds, and
// stops it when the test ends (stop does it earlier, once).
func paceServer(t *testing.T, cfg celeris.Config, register func(*celeris.Server)) (addr string, s *celeris.Server, stop func()) {
	t.Helper()
	if cfg.Engine == celeris.IOUring {
		paceSkipUnlessIOUring(t)
	}
	if cfg.Workers == 0 && cfg.Engine != celeris.Std {
		cfg.Workers = 2
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = 2 * time.Second
	}
	cfg.Addr = "127.0.0.1:0"
	s = celeris.New(cfg)
	register(s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithContext(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Error("the server did not stop")
			}
		})
	}
	t.Cleanup(stop)
	for range 1500 {
		select {
		case err := <-done:
			if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" || cfg.Engine != celeris.IOUring {
				t.Fatalf("%v did not start: %v", cfg.Engine, err)
			}
			t.Skipf("%v did not start here: %v", cfg.Engine, err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), time.Second); err == nil {
				_ = c.Close()
				return a.String(), s, stop
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%v: no listener", cfg.Engine)
	return "", nil, stop
}

// paceOut is what a producer saw.
type paceOut struct {
	err       error
	sent      int
	maxUnsent int
	dropped   uint64
}

func paceWait(t *testing.T, ch <-chan paceOut, d time.Duration, what string) paceOut {
	t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
	return paceOut{}
}

// paceEventOf is event n of the stream: the id carries the number.
func paceEventOf(n int) sse.Event {
	return sse.Event{ID: strconv.Itoa(n), Data: paceBody}
}

// slowConn throttles a client's reads: after every per bytes it sleeps, which
// caps the client at about per/sleep bytes a second (1 MiB and 5 ms: 200 MB/s)
// and leaves the rest of the stream to the server's buffers.
type slowConn struct {
	net.Conn
	per   int
	sleep time.Duration
	n     int
}

func (c *slowConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.n += n
	if c.n >= c.per {
		c.n = 0
		time.Sleep(c.sleep)
	}
	return n, err
}

// paceRead is what a reading client saw of an SSE stream.
type paceRead struct {
	ids  []int
	last string // the event: field of the last event, if any
	err  error  // nil for a body that ended cleanly
}

// paceReadStream opens /events, reads it through a client that sleeps for
// sleep after every per bytes, and returns when the body ends or fails.
func paceReadStream(t *testing.T, addr string, per int, sleep time.Duration) paceRead {
	t.Helper()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, a)
			if err != nil {
				return nil, err
			}
			return &slowConn{Conn: c, per: per, sleep: sleep}, nil
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	cl := &http.Client{Transport: tr, Timeout: 120 * time.Second}
	resp, err := cl.Get("http://" + addr + "/events")
	if err != nil {
		return paceRead{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	var out paceRead
	br := bufio.NewReaderSize(resp.Body, 256<<10)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if err != io.EOF {
				out.err = err
			}
			return out
		}
		switch {
		case strings.HasPrefix(line, "id: "):
			n, aerr := strconv.Atoi(strings.TrimSpace(line[4:]))
			if aerr != nil {
				out.err = fmt.Errorf("bad id line %q", line)
				return out
			}
			out.ids = append(out.ids, n)
		case strings.HasPrefix(line, "event: "):
			out.last = strings.TrimSpace(line[7:])
		}
	}
}

// paceCheckOrder fails the test unless ids are strictly increasing; with full
// it also wants every id from 1 to n, in order.
func paceCheckOrder(t *testing.T, ids []int, full bool, n int) {
	t.Helper()
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("event %d followed event %d: out of order", ids[i], ids[i-1])
		}
	}
	if full {
		if len(ids) != n {
			t.Fatalf("the client got %d events, want %d", len(ids), n)
		}
		for i, id := range ids {
			if id != i+1 {
				t.Fatalf("event %d of the stream is id %d", i+1, id)
			}
		}
	}
}

// paceRawStuckClient connects, sends the request and reads nothing: its
// connection stays open and its receive buffer fills.
func paceRawStuckClient(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	if _, err := c.Write([]byte("GET /events HTTP/1.1\r\nHost: " + addr + "\r\nAccept: text/event-stream\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	return c
}

// paceWatch samples a Client's unsent bytes and queue depth from a goroutine of
// its own, for a test that reads them while the stream runs: the Client goes
// back to its pool when the handler returns, so a test goroutine must not read
// it. The handler calls stop before it returns.
type paceWatch struct {
	c      *sse.Client
	unsent atomic.Int64
	depth  atomic.Int64
	quit   chan struct{}
	done   chan struct{}
}

func paceWatchClient(c *sse.Client) *paceWatch {
	w := &paceWatch{c: c, quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		tk := time.NewTicker(10 * time.Millisecond)
		defer tk.Stop()
		for {
			w.unsent.Store(int64(sse.ClientUnsent(c)))
			w.depth.Store(int64(c.QueueDepth()))
			select {
			case <-w.quit:
				return
			case <-tk.C:
			}
		}
	}()
	return w
}

func (w *paceWatch) stop() {
	close(w.quit)
	<-w.done
}

// paceWaitStuck waits until the producer has stopped making progress (its count
// of events did not move for 300 ms) and ready holds: it is parked in a wait.
func paceWaitStuck(t *testing.T, sent *atomic.Int64, ready func() bool) {
	t.Helper()
	var last int64 = -1
	for dl := time.Now().Add(30 * time.Second); ; {
		if time.Now().After(dl) {
			t.Fatalf("the producer never stopped in Send (sent %d)", sent.Load())
		}
		time.Sleep(300 * time.Millisecond)
		cur := sent.Load()
		if cur == last && ready() {
			return
		}
		last = cur
	}
}

// A blocking-mode Send to a slow client: nothing is cut, every event arrives in
// order, and the engine never holds more than the pacing mark and one event for
// the client. On std the kernel does the waiting and Unsent is 0.
func TestPaceBlockingSendSlowClient(t *testing.T) {
	for _, eng := range append(paceEngines(), celeris.Std) {
		t.Run(eng.String(), func(t *testing.T) {
			n := paceTotal / paceEvent
			res := make(chan paceOut, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
					var o paceOut
					for i := 1; i <= n; i++ {
						if err := c.Send(paceEventOf(i)); err != nil {
							o.err = err
							break
						}
						o.sent++
						o.maxUnsent = max(o.maxUnsent, sse.ClientUnsent(c))
					}
					res <- o
				}}))
			})
			got := paceReadStream(t, addr, 1<<20, paceSlow)
			o := paceWait(t, res, 60*time.Second, "the producer")
			if o.err != nil {
				t.Fatalf("Send failed after %d of %d events: %v", o.sent, n, o.err)
			}
			if got.err != nil {
				t.Fatalf("the client's read failed after %d events: %v", len(got.ids), got.err)
			}
			paceCheckOrder(t, got.ids, true, n)
			bound := sse.PaceHigh() + paceEvent + 4096
			if eng == celeris.Std {
				bound = 0
			}
			if o.maxUnsent > bound {
				t.Errorf("unsent reached %d, want at most %d", o.maxUnsent, bound)
			}
			t.Logf("%d events, max unsent %d KiB", o.sent, o.maxUnsent>>10)
		})
	}
}

// ClientPolicyBlock: the drain waits for the client, the queue fills, and Send
// waits for room instead of dropping or being cut. All events arrive in order.
func TestPaceQueuedBlockSlowClient(t *testing.T) {
	for _, eng := range append(paceEngines(), celeris.Std) {
		t.Run(eng.String(), func(t *testing.T) {
			n := paceTotal / paceEvent
			res := make(chan paceOut, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					MaxQueueDepth:     8,
					OnSlowClient:      func(*sse.Client, sse.Event) sse.ClientPolicy { return sse.ClientPolicyBlock },
					Handler: func(c *sse.Client) {
						var o paceOut
						for i := 1; i <= n; i++ {
							if err := c.Send(paceEventOf(i)); err != nil {
								o.err = err
								break
							}
							o.sent++
							o.maxUnsent = max(o.maxUnsent, sse.ClientUnsent(c))
						}
						o.dropped = c.DroppedEvents()
						res <- o
					},
				}))
			})
			got := paceReadStream(t, addr, 1<<20, paceSlow)
			o := paceWait(t, res, 60*time.Second, "the producer")
			if o.err != nil {
				t.Fatalf("Send failed after %d of %d events: %v", o.sent, n, o.err)
			}
			if o.dropped != 0 {
				t.Errorf("%d events dropped under ClientPolicyBlock", o.dropped)
			}
			if got.err != nil {
				t.Fatalf("the client's read failed after %d events: %v", len(got.ids), got.err)
			}
			paceCheckOrder(t, got.ids, true, n)
			bound := sse.PaceHigh() + paceEvent + 4096
			if eng == celeris.Std {
				bound = 0
			}
			if o.maxUnsent > bound {
				t.Errorf("unsent reached %d, want at most %d", o.maxUnsent, bound)
			}
		})
	}
}

// The other policies keep their meanings: Drop discards what does not fit and
// the stream goes on to its end; Close ends the stream with ErrClientClosed
// (not the engine's refusal); and without OnSlowClient nothing waits, so the
// engine cuts a response that is more than 64 MiB ahead of its client.
func TestPaceQueuedOtherPolicies(t *testing.T) {
	for _, eng := range paceEngines() {
		t.Run(eng.String()+"/drop", func(t *testing.T) {
			n := paceTotal / paceEvent
			res := make(chan paceOut, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					MaxQueueDepth:     8,
					OnSlowClient: func(_ *sse.Client, e sse.Event) sse.ClientPolicy {
						if e.Event == "end" {
							return sse.ClientPolicyBlock // the marker must arrive
						}
						return sse.ClientPolicyDrop
					},
					Handler: func(c *sse.Client) {
						var o paceOut
						for i := 1; i <= n; i++ {
							if err := c.Send(paceEventOf(i)); err != nil {
								o.err = err
								break
							}
							o.sent++
							o.maxUnsent = max(o.maxUnsent, sse.ClientUnsent(c))
						}
						if o.err == nil {
							o.err = c.Send(sse.Event{Event: "end", ID: strconv.Itoa(n + 1), Data: "end"})
						}
						o.dropped = c.DroppedEvents()
						res <- o
					},
				}))
			})
			got := paceReadStream(t, addr, 1<<20, paceSlow)
			o := paceWait(t, res, 60*time.Second, "the producer")
			if o.err != nil {
				t.Fatalf("Send: %v", o.err)
			}
			if got.err != nil || got.last != "end" {
				t.Fatalf("the stream did not reach its end marker: last event %q, err %v, %d events", got.last, got.err, len(got.ids))
			}
			paceCheckOrder(t, got.ids, false, 0)
			if o.dropped == 0 {
				t.Errorf("nothing was dropped for a client at 200 MB/s and a producer without a pause")
			}
			if want := n + 1 - int(o.dropped); len(got.ids) != want {
				t.Errorf("the client got %d events, want %d sent minus %d dropped = %d", len(got.ids), n+1, o.dropped, want)
			}
			if bound := sse.PaceHigh() + paceEvent + 4096; o.maxUnsent > bound {
				t.Errorf("unsent reached %d, want at most %d", o.maxUnsent, bound)
			}
			t.Logf("dropped %d of %d", o.dropped, n)
		})
		t.Run(eng.String()+"/close", func(t *testing.T) {
			n := paceTotal / paceEvent
			res := make(chan paceOut, 1)
			disc := make(chan struct{}, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					MaxQueueDepth:     8,
					OnSlowClient:      func(*sse.Client, sse.Event) sse.ClientPolicy { return sse.ClientPolicyClose },
					OnDisconnect:      func(*celeris.Context, *sse.Client) { disc <- struct{}{} },
					Handler: func(c *sse.Client) {
						var o paceOut
						for i := 1; i <= n; i++ {
							if err := c.Send(paceEventOf(i)); err != nil {
								o.err = err
								break
							}
							o.sent++
							o.maxUnsent = max(o.maxUnsent, sse.ClientUnsent(c))
						}
						res <- o
					},
				}))
			})
			got := paceReadStream(t, addr, 1<<20, paceSlow)
			o := paceWait(t, res, 60*time.Second, "the producer")
			if !errors.Is(o.err, sse.ErrClientClosed) {
				t.Fatalf("Send returned %v after %d events, want ErrClientClosed", o.err, o.sent)
			}
			if errors.Is(o.err, celeris.ErrStreamRefused) {
				t.Fatalf("the engine cut the response: %v", o.err)
			}
			select {
			case <-disc:
			case <-time.After(10 * time.Second):
				t.Error("OnDisconnect did not run")
			}
			paceCheckOrder(t, got.ids, false, 0)
			if bound := sse.PaceHigh() + paceEvent + 4096; o.maxUnsent > bound {
				t.Errorf("unsent reached %d, want at most %d", o.maxUnsent, bound)
			}
		})
		t.Run(eng.String()+"/no-callback", func(t *testing.T) {
			// No OnSlowClient: the drain does not wait, as before. A client that
			// reads nothing is then 64 MiB behind when the engine cuts the response.
			n := paceTotal / paceEvent
			res := make(chan paceOut, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true, WriteTimeout: -1}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					MaxQueueDepth:     64,
					Handler: func(c *sse.Client) {
						var o paceOut
						for i := 1; i <= n; i++ {
							if err := c.Send(paceEventOf(i)); err != nil {
								o.err = err
								break
							}
							o.sent++
							o.maxUnsent = max(o.maxUnsent, sse.ClientUnsent(c))
							time.Sleep(100 * time.Microsecond) // the drain keeps up: nothing is dropped
						}
						res <- o
					},
				}))
			})
			paceRawStuckClient(t, addr)
			o := paceWait(t, res, 60*time.Second, "the producer")
			if o.maxUnsent < 16<<20 {
				t.Errorf("unsent reached only %d KiB: the drain waited without OnSlowClient", o.maxUnsent>>10)
			}
			t.Logf("max unsent %d MiB, Send err %v after %d events", o.maxUnsent>>20, o.err, o.sent)
		})
	}
}

// The ends of a wait. The producer sends 64 KiB events to a client that reads
// nothing until the pacing mark (shrunk to 256 KiB) holds it in Send, and then
// something ends the wait: the client leaving, Client.Close, the server's
// shutdown, the write timeout. Each must free the Send within a bounded time
// with an error, the event not taken.
func TestPaceWaitEnds(t *testing.T) {
	for _, eng := range paceEngines() {
		for _, how := range []string{"peer-closes", "client-close", "shutdown", "write-timeout"} {
			t.Run(eng.String()+"/"+how, func(t *testing.T) {
				sse.SetPace(t, 256<<10, 64<<10)
				cfg := celeris.Config{Engine: eng, AsyncHandlers: true}
				if how == "write-timeout" {
					cfg.WriteTimeout = time.Second
				}
				var sent atomic.Int64
				res := make(chan paceOut, 1)
				cli := make(chan *paceWatch, 1)
				disc := make(chan struct{}, 1)
				addr, _, stop := paceServer(t, cfg, func(s *celeris.Server) {
					s.GET("/events", sse.New(sse.Config{
						HeartbeatInterval: -1,
						OnDisconnect:      func(*celeris.Context, *sse.Client) { disc <- struct{}{} },
						Handler: func(c *sse.Client) {
							w := paceWatchClient(c)
							defer w.stop()
							cli <- w
							var o paceOut
							for i := 1; ; i++ {
								if err := c.Send(sse.Event{ID: strconv.Itoa(i), Data: paceBody}); err != nil {
									o.err = err
									break
								}
								sent.Add(1)
								if i > 4000 {
									break
								}
							}
							o.sent = int(sent.Load())
							res <- o
						},
					}))
				})
				conn := paceRawStuckClient(t, addr)
				w := <-cli
				c := w.c
				// Stuck: more than the mark is unsent and the count of events stopped.
				paceWaitStuck(t, &sent, func() bool { return w.unsent.Load() > 256<<10 })
				began := time.Now()
				switch how {
				case "peer-closes":
					_ = conn.Close()
				case "client-close":
					cl := make(chan error, 1)
					go func() { cl <- c.Close() }()
					select {
					case err := <-cl:
						if err != nil {
							t.Errorf("Close: %v", err)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("Client.Close did not return while a Send waited")
					}
				case "shutdown":
					go stop()
				case "write-timeout":
					// nothing: the engine closes a peer that took nothing for WriteTimeout
				}
				o := paceWait(t, res, 30*time.Second, "the Send that waited")
				if o.err == nil {
					t.Fatal("Send returned nil after the wait should have ended")
				}
				if errors.Is(o.err, celeris.ErrStreamRefused) {
					t.Errorf("the engine cut the response: %v", o.err)
				}
				select {
				case <-disc:
				case <-time.After(15 * time.Second):
					t.Error("OnDisconnect did not run")
				}
				t.Logf("%s: Send returned %v after %v", how, o.err, time.Since(began).Round(time.Millisecond))
			})
		}
	}
}

// WriteTimeout -1 turns the stall check off: a client that stays connected and
// reads nothing holds a blocked Send until the context ends. The documented
// consequence, pinned: Send is still waiting after 2.5 s, and Client.Close ends it.
func TestPaceWriteTimeoutOffHoldsSend(t *testing.T) {
	for _, eng := range paceEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			sse.SetPace(t, 256<<10, 64<<10)
			var sent atomic.Int64
			res := make(chan paceOut, 1)
			cli := make(chan *sse.Client, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true, WriteTimeout: -1}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
					cli <- c
					var o paceOut
					for i := 1; i <= 4000; i++ {
						if err := c.Send(sse.Event{ID: strconv.Itoa(i), Data: paceBody}); err != nil {
							o.err = err
							break
						}
						sent.Add(1)
					}
					res <- o
				}}))
			})
			paceRawStuckClient(t, addr)
			c := <-cli
			time.Sleep(2500 * time.Millisecond)
			select {
			case o := <-res:
				t.Fatalf("Send returned (%v) with WriteTimeout -1 and a client that reads nothing, after %d events", o.err, sent.Load())
			default:
			}
			before := sent.Load()
			time.Sleep(500 * time.Millisecond)
			if sent.Load() != before {
				t.Fatal("the producer was still making progress: it was not held")
			}
			_ = c.Close()
			if o := paceWait(t, res, 10*time.Second, "the Send after Close"); o.err == nil {
				t.Error("Send returned nil after Close")
			}
		})
	}
}

// The teardown of a queued stream whose drain is waiting: the handler returns
// with events still queued, which cancels the Client's context before the queue
// is closed, and the drain writes the rest unpaced instead of dropping it.
func TestPaceQueuedTailFlushedAtReturn(t *testing.T) {
	for _, eng := range paceEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			n := 1200
			res := make(chan paceOut, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					MaxQueueDepth:     64,
					OnSlowClient:      func(*sse.Client, sse.Event) sse.ClientPolicy { return sse.ClientPolicyBlock },
					Handler: func(c *sse.Client) {
						var o paceOut
						for i := 1; i <= n; i++ {
							if err := c.Send(paceEventOf(i)); err != nil {
								o.err = err
								break
							}
							o.sent++
						}
						o.maxUnsent = sse.ClientUnsent(c)
						res <- o // and return: up to 64 events are still queued
					},
				}))
			})
			got := paceReadStream(t, addr, 1<<20, paceSlow)
			o := paceWait(t, res, 60*time.Second, "the producer")
			if o.err != nil {
				t.Fatalf("Send: %v", o.err)
			}
			if got.err != nil {
				t.Fatalf("the client's read failed after %d events: %v", len(got.ids), got.err)
			}
			paceCheckOrder(t, got.ids, true, n)
			t.Logf("unsent when the handler returned: %d KiB", o.maxUnsent>>10)
		})
	}
}

// An event loop thread never waits. A handler the engine runs inline (a route
// that is not Async) calls Send on the Client of a stream that is stuck on a
// client that reads nothing: the Send that waits holds the stream, so the inline
// one gets ErrWaitOnLoop at once and the loop is free; with nothing waiting it
// writes as before, and with a full queue under ClientPolicyBlock it returns
// ErrWaitOnLoop at once.
func TestPaceNeverWaitsOnTheLoop(t *testing.T) {
	type poke struct {
		err     error
		elapsed time.Duration
	}
	for _, eng := range paceEngines() {
		sendPoke := func(c *sse.Client) error { return c.Send(sse.Event{Data: "poke"}) }
		start := func(t *testing.T, cfg sse.Config, pokeFn func(*sse.Client) error) (addr string, cli chan *paceWatch, pokeCh chan poke) {
			sse.SetPace(t, 256<<10, 64<<10)
			cli = make(chan *paceWatch, 1)
			pokeCh = make(chan poke, 1)
			var cl atomic.Pointer[sse.Client]
			// The handler does not return, and so does not release the Client to
			// its pool, until the test has seen the inline handler finish with it.
			pokeDone := make(chan struct{})
			var closeDone sync.Once
			cfg.HeartbeatInterval = -1
			inner := cfg.Handler
			cfg.Handler = func(c *sse.Client) {
				w := paceWatchClient(c)
				defer w.stop()
				cl.Store(c)
				cli <- w
				inner(c)
				<-pokeDone
			}

			addr, _, _ = paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: false, WriteTimeout: 3 * time.Second}, func(s *celeris.Server) {
				s.GET("/events", sse.New(cfg))
				s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "pong") })
				// not Async: runs inline on the event loop of its connection
				s.GET("/poke", func(c *celeris.Context) error {
					began := time.Now()
					err := pokeFn(cl.Load())
					pokeCh <- poke{err, time.Since(began)}
					closeDone.Do(func() { close(pokeDone) })
					return c.String(200, "ok")
				})
			})
			t.Cleanup(func() { closeDone.Do(func() { close(pokeDone) }) }) // a test that failed before the poke
			return addr, cli, pokeCh
		}
		// doPoke calls /poke, which runs the inline handler on the loop of its
		// connection, and then /ping on the same connection (so on the same loop):
		// the loop must answer it.
		doPoke := func(t *testing.T, addr string, ch chan poke) poke {
			t.Helper()
			pinged := make(chan error, 1)
			go func() {
				c := &http.Client{Timeout: 20 * time.Second}
				resp, err := c.Get("http://" + addr + "/poke")
				if err != nil {
					pinged <- err
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				c.Timeout = 3 * time.Second
				reused := false
				req, _ := http.NewRequest("GET", "http://"+addr+"/ping", nil)
				req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
					GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused },
				}))
				resp, err = c.Do(req)
				if err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if !reused {
						err = errors.New("the /ping did not reuse the connection of /poke, so it did not test the same loop")
					}
				}
				pinged <- err
			}()
			var p poke
			select {
			case p = <-ch:
			case <-time.After(20 * time.Second):
				t.Fatal("the inline handler did not finish: the loop is held")
			}
			select {
			case err := <-pinged:
				if err != nil {
					t.Errorf("the loop did not answer after the inline handler: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("no answer to /ping after the inline handler")
			}
			return p
		}
		t.Run(eng.String()+"/send-while-waiting", func(t *testing.T) {
			var sent atomic.Int64
			addr, cli, pokeCh := start(t, sse.Config{Handler: func(c *sse.Client) {
				for i := 1; i <= 4000; i++ {
					if c.Send(sse.Event{Data: paceBody}) != nil {
						return
					}
					sent.Add(1)
				}
			}}, sendPoke)
			paceRawStuckClient(t, addr)
			w := <-cli
			paceWaitStuck(t, &sent, func() bool { return w.unsent.Load() > 256<<10 })
			p := doPoke(t, addr, pokeCh)
			if !errors.Is(p.err, celeris.ErrWaitOnLoop) {
				t.Errorf("the inline Send returned %v, want ErrWaitOnLoop", p.err)
			}
			if p.elapsed > time.Second {
				t.Errorf("the inline Send took %v", p.elapsed)
			}
		})
		t.Run(eng.String()+"/send-nothing-waiting", func(t *testing.T) {
			addr, cli, pokeCh := start(t, sse.Config{Handler: func(c *sse.Client) {
				// one event far over the mark and the kernel's buffers, then nothing
				_ = c.Send(sse.Event{Data: strings.Repeat("y", 16<<20)})
				<-c.Context().Done()
			}}, sendPoke)
			paceRawStuckClient(t, addr)
			w := <-cli
			for dl := time.Now().Add(20 * time.Second); w.unsent.Load() <= 256<<10; {
				if time.Now().After(dl) {
					t.Fatalf("unsent stayed at %d", w.unsent.Load())
				}
				time.Sleep(20 * time.Millisecond)
			}
			p := doPoke(t, addr, pokeCh)
			if p.err != nil {
				t.Errorf("the inline Send returned %v, want nil (it writes without waiting)", p.err)
			}
			if p.elapsed > time.Second {
				t.Errorf("the inline Send took %v", p.elapsed)
			}
		})
		t.Run(eng.String()+"/block-full-queue", func(t *testing.T) {
			var sent atomic.Int64
			addr, cli, pokeCh := start(t, sse.Config{
				MaxQueueDepth: 2,
				OnSlowClient:  func(*sse.Client, sse.Event) sse.ClientPolicy { return sse.ClientPolicyBlock },
				Handler: func(c *sse.Client) {
					for i := 1; i <= 4000; i++ {
						if c.Send(sse.Event{Data: paceBody}) != nil {
							return
						}
						sent.Add(1)
					}
				},
			}, sendPoke)
			paceRawStuckClient(t, addr)
			w := <-cli
			paceWaitStuck(t, &sent, func() bool { return w.depth.Load() == 2 })
			p := doPoke(t, addr, pokeCh)
			if !errors.Is(p.err, celeris.ErrWaitOnLoop) {
				t.Errorf("the inline Send returned %v, want ErrWaitOnLoop", p.err)
			}
			if p.elapsed > time.Second {
				t.Errorf("the inline Send took %v", p.elapsed)
			}
		})
		// Every exported call that takes the Client's write lock is refused or
		// does not wait on a loop thread: WritePreparedEvent (refused, as Send
		// is) and the unsubscribe function of Broker.Subscribe, whose join of
		// the drain goroutine (queued behind the Send that waits) is skipped.
		t.Run(eng.String()+"/writeprepared-while-waiting", func(t *testing.T) {
			var sent atomic.Int64
			pe := sse.NewPreparedEvent(sse.Event{Data: "poke"})
			addr, cli, pokeCh := start(t, sse.Config{Handler: func(c *sse.Client) {
				for i := 1; i <= 4000; i++ {
					if c.Send(sse.Event{Data: paceBody}) != nil {
						return
					}
					sent.Add(1)
				}
			}}, func(c *sse.Client) error { return c.WritePreparedEvent(pe) })
			paceRawStuckClient(t, addr)
			w := <-cli
			paceWaitStuck(t, &sent, func() bool { return w.unsent.Load() > 256<<10 })
			p := doPoke(t, addr, pokeCh)
			if !errors.Is(p.err, celeris.ErrWaitOnLoop) {
				t.Errorf("the inline WritePreparedEvent returned %v, want ErrWaitOnLoop", p.err)
			}
			if p.elapsed > time.Second {
				t.Errorf("the inline WritePreparedEvent took %v", p.elapsed)
			}
		})
		t.Run(eng.String()+"/unsubscribe-while-drain-waits", func(t *testing.T) {
			var sent atomic.Int64
			b := sse.NewBroker(sse.BrokerConfig{})
			t.Cleanup(b.Close)
			var unsub atomic.Pointer[func()]
			addr, cli, pokeCh := start(t, sse.Config{Handler: func(c *sse.Client) {
				u := b.Subscribe(c)
				unsub.Store(&u)
				for i := 1; i <= 4000; i++ {
					if c.Send(sse.Event{Data: paceBody}) != nil {
						break
					}
					sent.Add(1)
				}
				u()
			}}, func(*sse.Client) error {
				(*unsub.Load())()
				return nil
			})
			paceRawStuckClient(t, addr)
			w := <-cli
			paceWaitStuck(t, &sent, func() bool { return w.unsent.Load() > 256<<10 && unsub.Load() != nil })
			// an event for the subscriber: its drain takes it and queues for the
			// Client's lock, which the Send that waits holds
			b.Publish(sse.Event{Data: "queued behind the wait"})
			time.Sleep(300 * time.Millisecond)
			p := doPoke(t, addr, pokeCh)
			if p.elapsed > time.Second {
				t.Errorf("the inline unsubscribe took %v", p.elapsed)
			}
		})

		// Broker.Publish from an inline handler waits for every OnSlowSubscriber
		// callback; the callbacks run on goroutines and a callback that writes to
		// its Client queues behind the Send that waits, which is what fills the
		// subscriber's queue in the first place. On a loop thread Publish must
		// not wait for them.
		type slowCb struct {
			name string
			cb   func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy
		}
		for _, sc := range []slowCb{
			{"send-comment", func(c *sse.Client, _ *sse.PreparedEvent) sse.BrokerPolicy {
				_ = c.SendComment("lagging")
				return sse.BrokerPolicyDrop
			}},
			{"send-event", func(c *sse.Client, _ *sse.PreparedEvent) sse.BrokerPolicy {
				_ = c.Send(sse.Event{Data: "lagging"})
				return sse.BrokerPolicyDrop
			}},
			{"nothing", func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy { return sse.BrokerPolicyDrop }},
			{"remove", func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy { return sse.BrokerPolicyRemove }},
			{"close", func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy { return sse.BrokerPolicyClose }},
		} {
			t.Run(eng.String()+"/publish-slow-subscriber-"+sc.name, func(t *testing.T) {
				var sent atomic.Int64
				var ran atomic.Int64 // callbacks that ran
				b := sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: 1, OnSlowSubscriber: func(c *sse.Client, pe *sse.PreparedEvent) sse.BrokerPolicy {
					ran.Add(1)
					return sc.cb(c, pe)
				}})
				t.Cleanup(b.Close)
				clientCtx := make(chan context.Context, 1)
				var subscribed atomic.Bool
				addr, cli, pokeCh := start(t, sse.Config{Handler: func(c *sse.Client) {
					u := b.Subscribe(c)
					defer u()
					clientCtx <- c.Context()
					subscribed.Store(true)
					for i := 1; i <= 4000; i++ {
						if c.Send(sse.Event{Data: paceBody}) != nil {
							return
						}
						sent.Add(1)
					}
				}}, func(*sse.Client) error {
					for range 4 {
						b.Publish(sse.Event{Data: "p"})
					}
					return nil
				})
				paceRawStuckClient(t, addr)
				w := <-cli
				paceWaitStuck(t, &sent, func() bool { return w.unsent.Load() > 256<<10 && subscribed.Load() })
				p := doPoke(t, addr, pokeCh)
				if p.elapsed > time.Second {
					t.Errorf("4 inline Publishes took %v", p.elapsed)
				}
				// The callback ran, and the work handed to the goroutine finished: a
				// Remove or Close took effect after Publish had returned.
				waitFor := func(what string, ok func() bool) {
					t.Helper()
					for dl := time.Now().Add(10 * time.Second); !ok(); {
						if time.Now().After(dl) {
							t.Fatalf("%s did not happen within 10 s of the inline Publishes", what)
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
				waitFor("a call of the OnSlowSubscriber callback", func() bool { return ran.Load() > 0 })
				switch sc.name {
				case "remove":
					waitFor("the removal of the subscriber", func() bool { return b.SubscriberCount() == 0 })
				case "close":
					waitFor("the removal of the subscriber", func() bool { return b.SubscriberCount() == 0 })
					ctx := <-clientCtx
					waitFor("the cancelling of the client's context", func() bool { return ctx.Err() != nil })
				}
			})
		}
	}
}

// The stream's own goroutine, which runs the Handler, is not on a loop thread:
// a Send that waits there waits (it is the case the tests above rely on), and
// WaitDrain through it is never refused as ErrWaitOnLoop. Checked from the
// handler of a route that is not Async, which the engine runs inline until it
// detaches.
func TestPaceHandlerGoroutineIsNotTheLoop(t *testing.T) {
	sse.SetPace(t, 256<<10, 64<<10)
	for _, eng := range paceEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			res := make(chan paceOut, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: false}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
					var o paceOut
					for i := 1; i <= 64; i++ { // 4 MiB with a mark of 256 KiB: waits
						if err := c.Send(paceEventOf(i)); err != nil {
							o.err = err
							break
						}
						o.sent++
					}
					res <- o
				}}))
			})
			got := paceReadStream(t, addr, 1<<20, paceSlow)
			o := paceWait(t, res, 60*time.Second, "the producer")
			if o.err != nil {
				t.Fatalf("Send: %v", o.err)
			}
			if got.err != nil {
				t.Fatalf("the client: %v", got.err)
			}
			paceCheckOrder(t, got.ids, true, 64)
		})
	}
}

// Adaptive switches engines in the middle of a stream whose Send waits: the
// stream stays on the engine that owns it and every event arrives in order.
func TestPaceAdaptiveSwitchMidStream(t *testing.T) {
	paceSkipUnlessIOUring(t)
	n := paceTotal / paceEvent
	res := make(chan paceOut, 1)
	addr, s, _ := paceServer(t, celeris.Config{Engine: celeris.Adaptive, AsyncHandlers: true}, func(s *celeris.Server) {
		s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
			var o paceOut
			for i := 1; i <= n; i++ {
				if err := c.Send(paceEventOf(i)); err != nil {
					o.err = err
					break
				}
				o.sent++
				o.maxUnsent = max(o.maxUnsent, sse.ClientUnsent(c))
			}
			res <- o
		}}))
	})
	ae, ok := s.EventLoopProvider().(*adaptive.Engine)
	if !ok {
		t.Fatalf("the engine is %T, want *adaptive.Engine", s.EventLoopProvider())
	}
	before := ae.ActiveEngine().Type()
	cdone := make(chan paceRead, 1)
	go func() { cdone <- paceReadStream(t, addr, 256<<10, paceSlow/4) }()
	time.Sleep(700 * time.Millisecond)
	ae.ForceSwitch()
	mid := ae.ActiveEngine().Type()
	if mid == before {
		if os.Getenv("CELERIS_REQUIRE_UPSWITCH") == "1" || os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
			t.Fatalf("the forced switch left %v active", before)
		}
		t.Skipf("the forced switch left %v active (io_uring standby unavailable here)", before)
	}
	time.Sleep(300 * time.Millisecond)
	ae.ForceSwitch() // and back
	got := <-cdone
	o := paceWait(t, res, 60*time.Second, "the producer")
	if o.err != nil {
		t.Fatalf("Send failed after %d events (engine %v then %v): %v", o.sent, before, mid, o.err)
	}
	if got.err != nil {
		t.Fatalf("the client failed after %d events: %v", len(got.ids), got.err)
	}
	paceCheckOrder(t, got.ids, true, n)
	if bound := sse.PaceHigh() + paceEvent + 4096; o.maxUnsent > bound {
		t.Errorf("unsent reached %d across the switch, want at most %d", o.maxUnsent, bound)
	}
	t.Logf("switched %v -> %v -> back, max unsent %d KiB", before, mid, o.maxUnsent>>10)
}

// A Broker is not paced (its drain writes as it takes events, and Publish never
// waits): a subscriber whose client reads nothing is cut by the engine at
// 64 MiB unsent and removed, and no Publish waits for it. The godoc says so.
func TestPaceBrokerSubscriberIsNotPaced(t *testing.T) {
	for _, eng := range paceEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			b := sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: 64})
			t.Cleanup(b.Close)
			subscribed := make(chan struct{}, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true, WriteTimeout: -1}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
					unsub := b.Subscribe(c)
					defer unsub()
					subscribed <- struct{}{}
					<-c.Context().Done()
				}}))
			})
			paceRawStuckClient(t, addr)
			select {
			case <-subscribed:
			case <-time.After(10 * time.Second):
				t.Fatal("no subscriber")
			}
			big := sse.NewPreparedEvent(sse.Event{Data: strings.Repeat("z", 1<<20)})
			var slowest time.Duration
			for i := 0; i < 160 && b.SubscriberCount() == 1; i++ {
				began := time.Now()
				b.PublishPrepared(big)
				slowest = max(slowest, time.Since(began))
				time.Sleep(5 * time.Millisecond) // the drain keeps up with the queue
			}
			if slowest > time.Second {
				t.Errorf("a Publish took %v: it waited for the subscriber", slowest)
			}
			for dl := time.Now().Add(10 * time.Second); b.SubscriberCount() != 0; {
				if time.Now().After(dl) {
					t.Fatal("the subscriber of a client that reads nothing was not removed once 64 MiB were unsent")
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
