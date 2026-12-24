//go:build linux

package sse_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// A Broker subscriber on the native engines: the subscriber's own drain
// goroutine waits for a client that is more than the high mark behind, so the
// subscriber's queue fills and the Broker's slow-subscriber policy runs, where
// the engine took every write at once and held up to 64 MiB for the client.
// Publish never waits. Run them with -race.

// paceBrokerBound is the most the engine may hold for one subscriber's client
// when the drain looks every paceEvery bytes: the high mark, the bytes written
// between two looks, and an event or two (the look comes before the event that
// crossed the count, and the wait ends at the low mark), plus slack.
// paceBrokerCfg is the config of the Brokers of the tests that must pass in both
// forms of the change (the pacing of every Broker, or only of a Broker with
// OnSlowSubscriber set; see paceDefaultPolicy): it sets the callback, whose
// answer is Drop, the default policy's.
func paceBrokerCfg(buffer int) sse.BrokerConfig {
	return sse.BrokerConfig{
		SubscriberBuffer: buffer,
		OnSlowSubscriber: func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy { return sse.BrokerPolicyDrop },
	}
}

func paceBrokerBound(event int) int {
	return sse.PaceHigh() + sse.PaceEvery() + 2*event + 8192
}

// paceParse reads the ids of an SSE body until it ends, until an event whose
// event: field is end, or until it fails.
func paceParse(r io.Reader) paceRead {
	var out paceRead
	br := bufio.NewReaderSize(r, 256<<10)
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
			if out.last == "end" {
				return out
			}
		}
	}
}

func paceWaitRead(t *testing.T, ch <-chan paceRead, d time.Duration, what string) paceRead {
	t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
	return paceRead{}
}

// paceStuckClient is paceRawStuckClient with the kernel's own receive buffer.
func paceStuckClient(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Write([]byte("GET /events HTTP/1.1\r\nHost: " + addr + "\r\nAccept: text/event-stream\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	return c
}

// paceStuckBody is a client that connected and has read nothing, and the way to
// start reading its body later.
type paceStuckBody struct {
	conn net.Conn
}

// countReader counts the bytes a client has read, for a failure message.
type countReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func (s paceStuckBody) read(t *testing.T) *countReader {
	t.Helper()
	_ = s.conn.SetReadDeadline(time.Time{})
	resp, err := http.ReadResponse(bufio.NewReaderSize(s.conn, 256<<10), nil)
	if err != nil {
		t.Fatalf("reading the response of the stuck client: %v", err)
	}
	return &countReader{r: resp.Body}
}

// The default policy (none set) on a client that reads nothing: it is Drop. The
// subscriber's drain stops at the high mark, the queue fills, Publish drops (and
// never waits), the engine holds a few MiB and not 64, the subscriber stays
// registered and the stream is not cut; when the client starts to read it
// receives what was kept, in order with gaps, and then every later event: the
// subscriber resumes.
func TestPaceBrokerDefaultDropStuckThenResume(t *testing.T) {
	for _, eng := range paceEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			if !sse.PaceDefaultPolicy {
				t.Skip("the default policy is not paced in this form of the change")
			}
			sse.SetPace(t, 512<<10, 128<<10)
			sse.SetPaceEvery(t, 128<<10)
			const total = 1600 // 100 MiB offered to the subscriber, more than 64
			b := sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: 16})
			t.Cleanup(b.Close)
			cli := make(chan *paceWatch, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true, WriteTimeout: -1}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
					w := paceWatchClient(c)
					defer w.stop()
					unsub := b.Subscribe(c)
					defer unsub()
					cli <- w
					<-c.Context().Done()
				}}))
			})
			stuck := paceStuckBody{paceStuckClient(t, addr)}
			w := <-cli
			bound := paceBrokerBound(paceEvent)
			var slowest time.Duration
			var maxUnsent int64
			for i := 1; i <= total; i++ {
				began := time.Now()
				b.PublishPrepared(sse.NewPreparedEvent(paceEventOf(i)))
				slowest = max(slowest, time.Since(began))
				maxUnsent = max(maxUnsent, w.unsent.Load())
				if maxUnsent > int64(bound) {
					t.Fatalf("unsent reached %d after %d events, want at most %d: the drain does not wait for the client", maxUnsent, i, bound)
				}
				time.Sleep(200 * time.Microsecond)
			}
			time.Sleep(100 * time.Millisecond)
			maxUnsent = max(maxUnsent, w.unsent.Load())
			if maxUnsent > int64(bound) {
				t.Fatalf("unsent reached %d, want at most %d", maxUnsent, bound)
			}
			if slowest > time.Second {
				t.Errorf("a Publish took %v: it waited for the subscriber", slowest)
			}
			if n := b.SubscriberCount(); n != 1 {
				t.Fatalf("SubscriberCount %d: the default policy must keep a client that cannot keep up registered (Drop)", n)
			}
			if w.unsent.Load() <= int64(sse.PaceHigh()) {
				t.Fatalf("unsent %d: the client was not behind, the test did not exercise the wait", w.unsent.Load())
			}

			// The client starts to read; events keep coming, and the last of them
			// must reach it.
			res := make(chan paceRead, 1)
			body := stuck.read(t)
			go func() { res <- paceParse(body) }()
			for i := total + 1; i <= total+60; i++ {
				b.PublishPrepared(sse.NewPreparedEvent(paceEventOf(i)))
				time.Sleep(5 * time.Millisecond)
			}
			for dl := time.Now().Add(20 * time.Second); ; {
				if time.Now().After(dl) {
					t.Fatalf("the end marker never reached the client (unsent %d, subscribers %d, the client read %d bytes)", w.unsent.Load(), b.SubscriberCount(), body.n.Load())
				}
				b.PublishPrepared(sse.NewPreparedEvent(sse.Event{Event: "end", Data: "end"}))
				select {
				case got := <-res:
					if got.err != nil {
						t.Fatalf("the stream failed after %d events: %v", len(got.ids), got.err)
					}
					paceCheckOrder(t, got.ids, false, 0)
					if len(got.ids) == 0 || got.ids[len(got.ids)-1] != total+60 {
						t.Fatalf("the last event the client got is %v, want %d: the subscriber did not resume", got.ids[max(0, len(got.ids)-1):], total+60)
					}
					if len(got.ids) >= total {
						t.Errorf("the client got %d of %d events: nothing was dropped", len(got.ids), total+60)
					}
					t.Logf("client got %d of %d events, max unsent %d KiB, slowest Publish %v", len(got.ids), total+60, maxUnsent>>10, slowest.Round(time.Microsecond))
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		})
	}
}

// A slow client and a fast one on one Broker, with a queue big enough for the
// whole stream (96 MiB): the slow client's drain waits at the high mark and the
// engine never holds more than a few MiB for it, no event is cut, and every
// event reaches both clients, in order. The fast one is not held up by the slow
// one, and Publish never waits.
func TestPaceBrokerSlowClientAllArrive(t *testing.T) {
	for _, eng := range paceEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			n := paceTotal / paceEvent
			b := sse.NewBroker(paceBrokerCfg(n + 8))
			t.Cleanup(b.Close)
			var subs sync.WaitGroup
			subs.Add(2)
			release := make(chan struct{})
			var maxUnsent atomic.Int64
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
					w := paceWatchClient(c)
					unsub := b.Subscribe(c)
					subs.Done()
					go func() {
						for {
							select {
							case <-w.done:
								return
							case <-time.After(5 * time.Millisecond):
								maxUnsent.Store(max(maxUnsent.Load(), w.unsent.Load()))
							}
						}
					}()
					<-release
					unsub() // writes what is queued, at the client's pace, then returns
					w.stop()
				}}))
			})
			slow := make(chan paceRead, 1)
			fast := make(chan paceRead, 1)
			go func() { slow <- paceReadStream(t, addr, 1<<20, paceSlow) }()
			go func() { fast <- paceReadStream(t, addr, 1<<30, 0) }()
			subs.Wait()
			var slowest time.Duration
			for i := 1; i <= n; i++ {
				began := time.Now()
				b.PublishPrepared(sse.NewPreparedEvent(paceEventOf(i)))
				slowest = max(slowest, time.Since(began))
			}
			if slowest > time.Second {
				t.Errorf("a Publish took %v: it waited for a subscriber", slowest)
			}
			close(release)
			for name, ch := range map[string]chan paceRead{"slow": slow, "fast": fast} {
				got := paceWaitRead(t, ch, 90*time.Second, name+" client")
				if got.err != nil {
					t.Fatalf("the %s client's read failed after %d events: %v", name, len(got.ids), got.err)
				}
				paceCheckOrder(t, got.ids, true, n)
			}
			if bound := paceBrokerBound(paceEvent); maxUnsent.Load() > int64(bound) {
				t.Errorf("unsent reached %d, want at most %d", maxUnsent.Load(), bound)
			}
			t.Logf("%d events to two subscribers, max unsent %d KiB, slowest Publish %v", n, maxUnsent.Load()>>10, slowest.Round(time.Microsecond))
		})
	}
}

// The ends of a wait of a Broker subscriber's drain. A client that reads nothing
// parks the drain at the high mark; then the client leaves, Client.Close, the
// server shuts down or the write timeout closes the peer. Each must free the
// drain within a bounded time (the handler's unsubscribe joins it), and
// Client.Close must not wait behind the wait.
func TestPaceBrokerWaitEnds(t *testing.T) {
	for _, eng := range paceEngines() {
		for _, how := range []string{"peer-closes", "client-close", "shutdown", "write-timeout"} {
			t.Run(eng.String()+"/"+how, func(t *testing.T) {
				sse.SetPace(t, 256<<10, 64<<10)
				sse.SetPaceEvery(t, 64<<10)
				cfg := celeris.Config{Engine: eng, AsyncHandlers: true}
				if how == "write-timeout" {
					cfg.WriteTimeout = time.Second
				}
				b := sse.NewBroker(paceBrokerCfg(8))
				t.Cleanup(b.Close)
				cli := make(chan *paceWatch, 1)
				joined := make(chan time.Time, 1)
				addr, _, stop := paceServer(t, cfg, func(s *celeris.Server) {
					s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
						w := paceWatchClient(c)
						defer w.stop()
						unsub := b.Subscribe(c)
						cli <- w
						<-c.Context().Done()
						unsub()
						joined <- time.Now()
					}}))
				})
				conn := paceRawStuckClient(t, addr)
				w := <-cli
				for i := 1; i <= 200 && w.unsent.Load() <= 256<<10; i++ {
					b.PublishPrepared(sse.NewPreparedEvent(paceEventOf(i)))
					time.Sleep(10 * time.Millisecond)
				}
				time.Sleep(300 * time.Millisecond)
				if w.unsent.Load() <= 256<<10 {
					t.Fatalf("unsent %d: the drain was never held at the mark", w.unsent.Load())
				}
				began := time.Now()
				switch how {
				case "peer-closes":
					_ = conn.Close()
				case "client-close":
					cl := make(chan error, 1)
					go func() { cl <- w.c.Close() }()
					select {
					case err := <-cl:
						if err != nil {
							t.Errorf("Close: %v", err)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("Client.Close did not return while the drain waited")
					}
				case "shutdown":
					go stop()
				case "write-timeout":
					// nothing: the engine closes a peer that took nothing for WriteTimeout
				}
				select {
				case at := <-joined:
					t.Logf("%s: the drain ended after %v", how, at.Sub(began).Round(time.Millisecond))
				case <-time.After(30 * time.Second):
					t.Fatalf("%s: the drain was not freed", how)
				}
			})
		}
	}
}

// Broker.Close, and the policies Remove and Close of a subscriber, close the
// queue and do not end a wait: the drain writes out what is queued at the
// client's pace (as on std, where the write itself blocks), and a client that
// starts to read receives the whole tail in order. Pinned here so the godoc's
// sentence is true; WriteTimeout (a stalled peer) is what ends a wait for a
// client that never reads (see TestPaceBrokerWaitEnds).
func TestPaceBrokerCloseWritesTailAtClientPace(t *testing.T) {
	for _, eng := range paceEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			sse.SetPace(t, 512<<10, 128<<10)
			sse.SetPaceEvery(t, 128<<10)
			b := sse.NewBroker(paceBrokerCfg(4096))
			t.Cleanup(b.Close)
			cli := make(chan *paceWatch, 1)
			joined := make(chan struct{}, 1)
			release := make(chan struct{})
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true, WriteTimeout: -1}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
					w := paceWatchClient(c)
					defer w.stop()
					unsub := b.Subscribe(c)
					cli <- w
					<-release
					unsub() // joins the drain: returns once the tail is written
					joined <- struct{}{}
				}}))
			})
			stuck := paceStuckBody{paceStuckClient(t, addr)}
			w := <-cli
			const n = 400 // 25 MiB: far more than the engine takes while the client reads nothing
			for i := 1; i <= n; i++ {
				b.PublishPrepared(sse.NewPreparedEvent(paceEventOf(i)))
			}
			b.PublishPrepared(sse.NewPreparedEvent(sse.Event{Event: "end", Data: "end"}))
			b.Close()
			close(release)
			time.Sleep(500 * time.Millisecond)
			select {
			case <-joined:
				t.Fatal("the drain ended with the tail unwritten: it did not wait for the client")
			default:
			}
			if bound := paceBrokerBound(paceEvent); w.unsent.Load() > int64(bound) {
				t.Errorf("unsent %d, want at most %d", w.unsent.Load(), bound)
			}
			res := make(chan paceRead, 1)
			body := stuck.read(t)
			go func() { res <- paceParse(body) }()
			got := paceWaitRead(t, res, 30*time.Second, "the client")
			if got.err != nil {
				t.Fatalf("the stream failed after %d events: %v", len(got.ids), got.err)
			}
			paceCheckOrder(t, got.ids, true, n)
			select {
			case <-joined:
			case <-time.After(10 * time.Second):
				t.Fatal("the drain did not finish after the client read the tail")
			}
		})
	}
}

// Broker.Subscribe called from Config.OnConnect (a place the documentation
// suggests for work keyed by the request): the subscriber's drain goroutine
// starts while the request goroutine is still setting the stream up, and reads
// whether the stream is paced. That must be ordered (-race), and the drain must
// be paced: with a client that reads nothing, what the engine holds for it stays
// bounded, and the events are delivered to a client that reads.
func TestPaceBrokerSubscribeInOnConnect(t *testing.T) {
	for _, eng := range paceEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			sse.SetPace(t, 256<<10, 64<<10)
			sse.SetPaceEvery(t, 64<<10)
			b := sse.NewBroker(paceBrokerCfg(16))
			t.Cleanup(b.Close)
			var mu sync.Mutex
			unsubs := map[*sse.Client]func(){}
			cli := make(chan *paceWatch, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true, WriteTimeout: -1}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnConnect: func(_ *celeris.Context, c *sse.Client) error {
						u := b.Subscribe(c)
						mu.Lock()
						unsubs[c] = u
						mu.Unlock()
						return nil
					},
					OnDisconnect: func(_ *celeris.Context, c *sse.Client) {
						mu.Lock()
						u := unsubs[c]
						delete(unsubs, c)
						mu.Unlock()
						if u != nil {
							u()
						}
					},
					Handler: func(c *sse.Client) {
						w := paceWatchClient(c)
						defer w.stop()
						cli <- w
						<-c.Context().Done()
					},
				}))
			})
			stuck := paceStuckBody{paceStuckClient(t, addr)}
			w := <-cli
			bound := paceBrokerBound(paceEvent)
			const total = 400
			for i := 1; i <= total; i++ {
				b.PublishPrepared(sse.NewPreparedEvent(paceEventOf(i)))
				if u := w.unsent.Load(); u > int64(bound) {
					t.Fatalf("unsent reached %d after %d events, want at most %d: the drain subscribed in OnConnect is not paced", u, i, bound)
				}
				time.Sleep(500 * time.Microsecond)
			}
			time.Sleep(100 * time.Millisecond)
			if u := w.unsent.Load(); u > int64(bound) {
				t.Fatalf("unsent %d, want at most %d", u, bound)
			}
			if n := b.SubscriberCount(); n != 1 {
				t.Fatalf("SubscriberCount %d, want 1", n)
			}
			res := make(chan paceRead, 1)
			body := stuck.read(t)
			go func() { res <- paceParse(body) }()
			for dl := time.Now().Add(20 * time.Second); ; {
				if time.Now().After(dl) {
					t.Fatal("the end marker never reached the client")
				}
				b.PublishPrepared(sse.NewPreparedEvent(sse.Event{Event: "end", Data: "end"}))
				select {
				case got := <-res:
					if got.err != nil {
						t.Fatalf("the stream failed after %d events: %v", len(got.ids), got.err)
					}
					paceCheckOrder(t, got.ids, false, 0)
					if len(got.ids) == 0 {
						t.Fatal("no event reached the client")
					}
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		})
	}
}

// Broker.DroppedEvents on a real stream: a client that reads nothing, a subscriber
// whose drain is held (parked in the wait on the native engines, blocked in the
// kernel's write on std) and whose queue is full: each further event is refused
// and counted, by exactly that many. The default policy (no callback) is paced
// only in the full form of the change, so it runs on the native engines only
// then; std is unaffected by the form. A Drop callback counts the same.
func TestPaceBrokerDroppedEventsCounter(t *testing.T) {
	for _, eng := range append(paceEngines(), celeris.Std) {
		for _, withCallback := range []bool{false, true} {
			name := eng.String() + "/default-policy"
			if withCallback {
				name = eng.String() + "/drop-callback"
			}
			t.Run(name, func(t *testing.T) {
				if !withCallback && eng != celeris.Std && !sse.PaceDefaultPolicy {
					t.Skip("the default policy is not paced in this form of the change")
				}
				sse.SetPace(t, 256<<10, 64<<10)
				sse.SetPaceEvery(t, 64<<10)
				cfg := sse.BrokerConfig{SubscriberBuffer: 8}
				if withCallback {
					cfg.OnSlowSubscriber = func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy { return sse.BrokerPolicyDrop }
				}
				b := sse.NewBroker(cfg)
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
				<-subscribed
				if got := b.DroppedEvents(); got != 0 {
					t.Fatalf("DroppedEvents %d before anything was published", got)
				}
				// Until the first refusal: the drain is then held and the queue is full.
				i := 0
				for i < 6000 && b.DroppedEvents() == 0 {
					i++
					b.PublishPrepared(sse.NewPreparedEvent(paceEventOf(i)))
					time.Sleep(200 * time.Microsecond)
				}
				if b.DroppedEvents() == 0 {
					t.Fatalf("no event was refused after %d events of %d KiB", i, paceEvent>>10)
				}
				time.Sleep(300 * time.Millisecond)
				before := b.DroppedEvents()
				const extra = 50
				for j := 0; j < extra; j++ {
					b.PublishPrepared(sse.NewPreparedEvent(paceEventOf(i + 1 + j)))
				}
				if got := b.DroppedEvents() - before; got != extra {
					t.Fatalf("DroppedEvents rose by %d for %d events published to a held subscriber with a full queue", got, extra)
				}
				if b.SubscriberCount() != 1 || b.RemovedSubscribers() != 0 || b.ClosedSubscribers() != 0 {
					t.Fatalf("subscribers %d removed %d closed %d: Drop must keep the subscriber", b.SubscriberCount(), b.RemovedSubscribers(), b.ClosedSubscribers())
				}
			})
		}
	}
}

// A subscriber that keeps up is unaffected by the new drain loop on every
// engine (std is the control): every event reaches it, in order, whatever the
// engine. The queue is big enough that no policy can interfere.
func TestPaceBrokerKeepsUpUnaffected(t *testing.T) {
	for _, eng := range append(paceEngines(), celeris.Std) {
		t.Run(eng.String(), func(t *testing.T) {
			sse.SetPace(t, 512<<10, 128<<10)
			sse.SetPaceEvery(t, 128<<10)
			const n = 3000
			b := sse.NewBroker(paceBrokerCfg(n + 8))
			t.Cleanup(b.Close)
			subscribed := make(chan struct{}, 1)
			release := make(chan struct{})
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
					unsub := b.Subscribe(c)
					subscribed <- struct{}{}
					<-release
					unsub()
				}}))
			})
			res := make(chan paceRead, 1)
			go func() { res <- paceReadStream(t, addr, 1<<30, 0) }()
			<-subscribed
			for i := 1; i <= n; i++ {
				b.PublishPrepared(sse.NewPreparedEvent(sse.Event{ID: strconv.Itoa(i), Data: paceBody[:1024]}))
			}
			close(release)
			got := paceWaitRead(t, res, 30*time.Second, "the client")
			if got.err != nil {
				t.Fatalf("the stream failed after %d events: %v", len(got.ids), got.err)
			}
			paceCheckOrder(t, got.ids, true, n)
		})
	}
}

// paceBehindBound is how long the many-subscriber test publishes, at most, to get
// its clients behind before it fails.
const paceBehindBound = 60 * time.Second

// paceRegistry holds the Clients of a many-subscriber test, so that a sampler
// can read their unsent bytes without touching one that was released:
// a handler leaves the registry (under the write lock) before it returns.
type paceRegistry struct {
	mu      sync.RWMutex
	clients map[*sse.Client]int // the group of the subscriber
}

func (r *paceRegistry) add(c *sse.Client, group int) {
	r.mu.Lock()
	r.clients[c] = group
	r.mu.Unlock()
}

func (r *paceRegistry) remove(c *sse.Client) {
	r.mu.Lock()
	delete(r.clients, c)
	r.mu.Unlock()
}

// sample returns the sum and the maximum of the clients' unsent bytes and how
// many clients are registered.
func (r *paceRegistry) sample() (sum, maxOne, n int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for c := range r.clients {
		u := sse.ClientUnsent(c)
		sum += u
		maxOne = max(maxOne, u)
		n++
	}
	return
}

// groupKiB is the sum of the clients' unsent KiB by the group of the subscriber.
func (r *paceRegistry) groupKiB(groups int) []int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]int, groups)
	for c, g := range r.clients {
		out[g] += sse.ClientUnsent(c)
	}
	for g := range out {
		out[g] >>= 10
	}
	return out
}

func paceRSSKiB() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return -1
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "VmRSS:") {
			f := strings.Fields(l)
			if len(f) >= 2 {
				v, _ := strconv.ParseInt(f[1], 10, 64)
				return v
			}
		}
	}
	return -1
}

// Hundreds of slow subscribers at once, none of whose clients reads: what the
// engine holds is bounded by about subscribers times the high mark, not 64 MiB
// each, and the slow-subscriber policy runs for each of Drop, Remove and Close,
// with the default policy (no callback) keeping its subscribers registered. A
// group of four equal brokers, one per policy: default (no callback), Drop,
// Remove, Close. The test stops publishing at the first breach of the bound, so
// the code before this change fails it after a few MiB per client and not at
// tens of GiB.
func TestPaceBrokerManySlowSubscribers(t *testing.T) {
	type row struct {
		name             string
		subs             int
		high, low, every int
		event            int
		buffer           int
	}
	rows := []row{
		{name: "shrunk-marks", subs: 240, high: 256 << 10, low: 64 << 10, every: 64 << 10, event: 32 << 10, buffer: 8},
		{name: "default-marks", subs: 96, high: 4 << 20, low: 1 << 20, every: 1 << 20, event: 256 << 10, buffer: 8},
	}
	for _, eng := range paceEngines() {
		for _, rw := range rows {
			t.Run(eng.String()+"/"+rw.name, func(t *testing.T) {
				if rw.name == "shrunk-marks" {
					sse.SetPace(t, rw.high, rw.low)
					sse.SetPaceEvery(t, rw.every)
				}
				var dropCalls, removeCalls, closeCalls atomic.Int64
				policyFor := func(p sse.BrokerPolicy, ctr *atomic.Int64) func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy {
					return func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy {
						ctr.Add(1)
						return p
					}
				}
				// groups[off] is Drop, then Remove, then Close; with off 1, groups[0] is
				// the default policy (no callback), which is paced only in the full form.
				groups := []*sse.Broker{
					sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: rw.buffer, OnSlowSubscriber: policyFor(sse.BrokerPolicyDrop, &dropCalls)}),
					sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: rw.buffer, OnSlowSubscriber: policyFor(sse.BrokerPolicyRemove, &removeCalls)}),
					sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: rw.buffer, OnSlowSubscriber: policyFor(sse.BrokerPolicyClose, &closeCalls)}),
				}
				off := 0
				if sse.PaceDefaultPolicy {
					off = 1
					groups = append([]*sse.Broker{sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: rw.buffer})}, groups...)
				}
				for _, g := range groups {
					t.Cleanup(g.Close)
				}
				reg := &paceRegistry{clients: map[*sse.Client]int{}}
				var next, closedCtx atomic.Int64
				ready := make(chan struct{}, rw.subs)
				addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true, WriteTimeout: -1}, func(s *celeris.Server) {
					s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
						g := int(next.Add(1)-1) % len(groups)
						reg.add(c, g)
						unsub := groups[g].Subscribe(c)
						ready <- struct{}{}
						<-c.Context().Done()
						reg.remove(c)
						if g == len(groups)-1 {
							closedCtx.Add(1)
						}
						unsub()
					}}))
				})
				for range rw.subs {
					paceRawStuckClient(t, addr)
				}
				for i := 0; i < rw.subs; i++ {
					select {
					case <-ready:
					case <-time.After(30 * time.Second):
						t.Fatalf("only %d of %d subscribers connected", i, rw.subs)
					}
				}

				bound := paceBrokerBound(rw.event)
				rssBefore := paceRSSKiB()
				var ms0 runtime.MemStats
				runtime.ReadMemStats(&ms0)
				var sumMax, oneMax, rssMax int64
				var lastSum, lastLive int
				sampleOnce := func() bool {
					sum, one, live := reg.sample()
					lastSum, lastLive = sum, live
					sumMax, oneMax = max(sumMax, int64(sum)), max(oneMax, int64(one))
					rssMax = max(rssMax, paceRSSKiB())
					return one <= bound
				}
				// behind is the condition of the guard at the end of the test: the
				// live clients hold on average half the high mark or more.
				behind := func() bool {
					return lastLive > 0 && int64(lastSum) >= int64(lastLive)*int64(rw.high)/2
				}
				perGroup := rw.subs / len(groups)
				var slowest time.Duration
				rounds := 0
				emptiedRound, emptiedKiB := 0, 0 // when Remove and Close had first emptied
				for i, deadline := 1, time.Now().Add(paceBehindBound); ; i++ {
					began := time.Now()
					pe := sse.NewPreparedEvent(sse.Event{ID: strconv.Itoa(i), Data: strings.Repeat("x", rw.event)})
					for _, g := range groups {
						g.PublishPrepared(pe)
					}
					slowest = max(slowest, time.Since(began))
					rounds = i
					if !sampleOnce() {
						t.Fatalf("a client's unsent bytes reached %d after %d events (%d KiB offered to each subscriber), want at most %d: the drain does not wait for the client", oneMax, i, i*rw.event>>10, bound)
					}
					time.Sleep(time.Millisecond)
					// Until every Remove subscriber has been removed, every Close
					// subscriber closed and the clients are behind. The first two
					// do not imply the third: on a busy runner a queue also fills
					// because its drain, or the engine's loop, runs more slowly
					// than this loop publishes, long before the kernel's buffers
					// for the connection are full, so the publishing goes on
					// until the clients are behind (celeris#1665).
					if groups[off+1].SubscriberCount() == 0 && closedCtx.Load() == int64(perGroup) {
						if emptiedRound == 0 {
							emptiedRound, emptiedKiB = i, lastSum>>10
						}
						if behind() {
							// And still behind once the engine has had time to
							// hand the kernel what it will take.
							time.Sleep(300 * time.Millisecond)
							if !sampleOnce() {
								t.Fatalf("a client's unsent bytes reached %d, want at most %d", oneMax, bound)
							}
							if behind() {
								break
							}
						}
					}
					if time.Now().After(deadline) {
						t.Fatalf("after %v and %d events the clients are not where the test needs them: Remove has %d subscribers left, Close closed %d of %d, %d registered clients hold %d KiB unsent (want at least %d), by group %v KiB",
							paceBehindBound, i, groups[off+1].SubscriberCount(), closedCtx.Load(), perGroup, lastLive, lastSum>>10, lastLive*rw.high/2>>10, reg.groupKiB(len(groups)))
					}
				}
				dropped := make([]uint64, len(groups))
				for g := range groups {
					dropped[g] = groups[g].DroppedEvents()
				}
				t.Logf("PACE1665 remove_close_done_round=%d remove_close_done_kib=%d behind_round=%d behind_kib=%d threshold_kib=%d group_kib=%v group_dropped=%v",
					emptiedRound, emptiedKiB, rounds, lastSum>>10, lastLive*rw.high/2>>10, reg.groupKiB(len(groups)), dropped)
				// Offer more to the subscribers that are still registered, so that
				// the default and the Drop groups see their queues full for a while.
				for i := 0; i < 60; i++ {
					rounds++
					pe := sse.NewPreparedEvent(sse.Event{Data: strings.Repeat("y", rw.event)})
					for _, g := range groups {
						g.PublishPrepared(pe)
					}
					if !sampleOnce() {
						t.Fatalf("a client's unsent bytes reached %d, want at most %d", oneMax, bound)
					}
					time.Sleep(time.Millisecond)
				}
				time.Sleep(300 * time.Millisecond)
				sampleOnce()

				var ms1 runtime.MemStats
				runtime.ReadMemStats(&ms1)
				sum, _, live := reg.sample()
				if dropCalls.Load() == 0 || removeCalls.Load() == 0 || closeCalls.Load() == 0 {
					t.Errorf("policy callbacks: drop %d, remove %d, close %d: each must have run", dropCalls.Load(), removeCalls.Load(), closeCalls.Load())
				}
				if off == 1 {
					if n := groups[0].SubscriberCount(); n != perGroup {
						t.Errorf("default policy: %d subscribers registered, want %d (Drop keeps them)", n, perGroup)
					}
				}
				if n := groups[off].SubscriberCount(); n != perGroup {
					t.Errorf("Drop: %d subscribers registered, want %d", n, perGroup)
				}
				if n := groups[off+1].SubscriberCount(); n != 0 {
					t.Errorf("Remove: %d subscribers still registered, want 0", n)
				}
				if n := groups[off+2].SubscriberCount(); n != 0 {
					t.Errorf("Close: %d subscribers still registered, want 0", n)
				}
				if got := closedCtx.Load(); got != int64(perGroup) {
					t.Errorf("Close: %d clients were closed, want %d", got, perGroup)
				}
				if live == 0 || int64(sum) < int64(live)*int64(rw.high)/2 {
					t.Errorf("%d clients registered hold %d KiB unsent in all: they were not behind, the test did not exercise the wait", live, sum>>10)
				}
				if bound := int64(rw.subs) * int64(bound); sumMax > bound {
					t.Errorf("the engine held %d KiB in all, want at most %d KiB", sumMax>>10, bound>>10)
				}
				t.Logf("%d subscribers, %d rounds of %d KiB, max unsent per client %d KiB (bound %d), peak sum %d KiB (64 MiB each would be %d MiB), live now %d (sum %d KiB), RSS %d -> %d MiB, Go heap in use %d -> %d MiB, slowest Publish %v; policy calls: drop %d, remove %d, close %d",
					rw.subs, rounds, rw.event>>10, oneMax>>10, bound>>10, sumMax>>10, rw.subs*64, live, sum>>10, rssBefore>>10, rssMax>>10, ms0.HeapInuse>>20, ms1.HeapInuse>>20, slowest.Round(time.Microsecond),
					dropCalls.Load(), removeCalls.Load(), closeCalls.Load())
			})
		}
	}
}
