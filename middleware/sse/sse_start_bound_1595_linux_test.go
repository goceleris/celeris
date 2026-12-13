//go:build linux

package sse_test

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1595, round 2: what a Client keeps before its stream has started is
// bounded. The Client is the slowest client its policy allows for: the bound,
// the policy, its counters and its callback are those of a client that reads
// nothing, and nothing waits before the start (the start cannot come while
// OnConnect runs), so a waiting policy fails with celeris.ErrWaitBeforeDetach.
// Each test holds OnConnect, or writes from it, while the writes pile up, and
// reads what the client gets once the stream starts.

// startCollect reads the stream until the server ends it or nothing comes for
// quiet, and returns what it saw (as startReadUntil, without a target).
func startCollect(t *testing.T, conn net.Conn, br *bufio.Reader, quiet time.Duration) startRead {
	t.Helper()
	var r startRead
	inHead, headDone := false, false
	for {
		_ = conn.SetReadDeadline(time.Now().Add(quiet))
		line, err := br.ReadString('\n')
		if err != nil {
			if !headDone {
				t.Fatalf("stream ended before its headers: %v; so far %+v", err, r)
			}
			return r
		}
		if r.first == "" {
			r.first = line
		}
		if !headDone && !inHead && strings.HasPrefix(line, "HTTP/1.1 ") {
			inHead = true
			continue
		}
		l := strings.TrimRight(line, "\r\n")
		if inHead {
			if l == "" {
				inHead, headDone = false, true
				continue
			}
			if k, v, ok := strings.Cut(l, ":"); ok && strings.EqualFold(k, "content-type") {
				r.ctype = strings.TrimSpace(v)
			}
			continue
		}
		if !strings.HasPrefix(l, "id: ") && !strings.HasPrefix(l, "data: ") && !strings.HasPrefix(l, ": ") {
			continue
		}
		if !headDone {
			r.before = append(r.before, l)
		} else {
			r.body = append(r.body, l)
		}
	}
}

// startInOrder fails t unless got is a strictly increasing run of the events
// "eNN" (so none twice and none out of order), and returns their numbers.
func startInOrder(t *testing.T, got []string) []int {
	t.Helper()
	var nums []int
	for _, v := range got {
		var n int
		if _, err := fmt.Sscanf(v, "e%d", &n); err != nil {
			t.Errorf("unexpected event %q", v)
			continue
		}
		if len(nums) > 0 && n <= nums[len(nums)-1] {
			t.Errorf("events out of order or twice: %q", got)
		}
		nums = append(nums, n)
	}
	return nums
}

func startEvent(i int) sse.Event { return sse.Event{Data: fmt.Sprintf("e%02d", i)} }

// TestStartBrokerStormBound1595: a Client subscribed in OnConnect while
// OnConnect is held; 50 events are published, then OnConnect is released. The
// drain waits for the start, so the subscriber's queue (4) fills and each
// policy does what it does for a client that reads nothing: the client gets at
// most the queue plus the event the drain holds, in order and none twice, and
// the rest are refused, through the Broker's counters and callback.
func TestStartBrokerStormBound1595(t *testing.T) {
	const buffer, n = 4, 50
	for _, policy := range []string{"default", "drop", "remove", "close"} {
		for _, row := range startRows() {
			t.Run(policy+"/"+row.name, func(t *testing.T) {
				var calls atomic.Int32
				cfg := sse.BrokerConfig{SubscriberBuffer: buffer}
				if policy != "default" {
					cfg.OnSlowSubscriber = func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy {
						calls.Add(1)
						switch policy {
						case "remove":
							return sse.BrokerPolicyRemove
						case "close":
							return sse.BrokerPolicyClose
						}
						return sse.BrokerPolicyDrop
					}
				}
				b := sse.NewBroker(cfg)
				t.Cleanup(b.Close)
				inOC := make(chan struct{}, 1)
				release := make(chan struct{})
				var handlerRuns atomic.Int32
				addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
					s.GET("/events", sse.New(sse.Config{
						HeartbeatInterval: -1,
						OnConnect: func(_ *celeris.Context, c *sse.Client) error {
							b.Subscribe(c)
							inOC <- struct{}{}
							select { // a stuck OnConnect, released by the test
							case <-release:
							case <-time.After(10 * time.Second):
							}
							return nil
						},
						Handler: func(c *sse.Client) {
							// The Close policy cancels the Client at once and closes
							// it on a goroutine of its own, which can come after the
							// start: a Handler that runs then sees a done context.
							if c.Context().Err() == nil {
								handlerRuns.Add(1)
							}
							<-c.Context().Done()
						},
					}))
				})
				conn, br := startDial(t, addr, "GET", "")
				select {
				case <-inOC:
				case <-time.After(5 * time.Second):
					t.Fatal("OnConnect did not run")
				}
				for i := 1; i <= n; i++ {
					b.Publish(startEvent(i))
				}
				close(release)
				r := startCollect(t, conn, br, 500*time.Millisecond)
				r.check(t)
				got := startInOrder(t, r.data("e"))
				refused := n - len(got)
				switch policy {
				case "default", "drop":
					if len(got) < buffer || len(got) > buffer+1 {
						t.Errorf("%d events arrived, want the queue (%d) or the queue and the drain's one: %v", len(got), buffer, got)
					}
					if d := b.DroppedEvents(); d != uint64(refused) {
						t.Errorf("Broker.DroppedEvents = %d, want the %d refused", d, refused)
					}
					if policy == "drop" && int(calls.Load()) != refused {
						t.Errorf("OnSlowSubscriber ran %d times, want once per refused event (%d)", calls.Load(), refused)
					}
				case "remove":
					if len(got) < 1 || len(got) > buffer+1 {
						t.Errorf("%d events arrived, want what the queue held (1 to %d): %v", len(got), buffer+1, got)
					}
					if calls.Load() != 1 || b.RemovedSubscribers() != 1 {
						t.Errorf("OnSlowSubscriber ran %d times and RemovedSubscribers = %d, want 1 and 1", calls.Load(), b.RemovedSubscribers())
					}
				case "close":
					if len(got) != 0 || handlerRuns.Load() != 0 {
						t.Errorf("closed before the start: %d events arrived and the Handler ran %d times with a live context, want 0 and 0", len(got), handlerRuns.Load())
					}
					if calls.Load() != 1 || b.ClosedSubscribers() != 1 {
						t.Errorf("OnSlowSubscriber ran %d times and ClosedSubscribers = %d, want 1 and 1", calls.Load(), b.ClosedSubscribers())
					}
				}
			})
		}
	}
}

// TestStartQueuedSendBound1595: Send in queued mode (MaxQueueDepth 4) from
// OnConnect, 20 events, under each OnSlowClient policy. The queue is drained
// only from the start, so it holds 4 and the policy refuses the rest, with
// Client.DroppedEvents and the callback; ClientPolicyBlock does not wait, it
// returns celeris.ErrWaitBeforeDetach at once (the test finishing is the proof
// that OnConnect was not held).
func TestStartQueuedSendBound1595(t *testing.T) {
	const depth, n = 4, 20
	for _, policy := range []string{"default", "drop", "close", "block"} {
		for _, row := range startRows() {
			t.Run(policy+"/"+row.name, func(t *testing.T) {
				var calls atomic.Int32
				cfg := sse.Config{HeartbeatInterval: -1, MaxQueueDepth: depth}
				if policy != "default" {
					cfg.OnSlowClient = func(*sse.Client, sse.Event) sse.ClientPolicy {
						calls.Add(1)
						switch policy {
						case "close":
							return sse.ClientPolicyClose
						case "block":
							return sse.ClientPolicyBlock
						}
						return sse.ClientPolicyDrop
					}
				}
				errs := make(chan []error, 1)
				dropped := make(chan uint64, 1)
				cfg.OnConnect = func(_ *celeris.Context, c *sse.Client) error {
					var es []error
					for i := 1; i <= n; i++ {
						es = append(es, c.Send(startEvent(i)))
					}
					errs <- es
					dropped <- c.DroppedEvents()
					return nil
				}
				cfg.Handler = func(c *sse.Client) { <-c.Context().Done() }
				addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
					s.GET("/events", sse.New(cfg))
				})
				conn, br := startDial(t, addr, "GET", "")
				var es []error
				select {
				case es = <-errs:
				case <-time.After(5 * time.Second):
					t.Fatal("OnConnect's Sends did not return: a Send waited before the start")
				}
				d := <-dropped
				for i, err := range es[:depth] {
					if err != nil {
						t.Errorf("Send %d (the queue has room): %v, want nil", i+1, err)
					}
				}
				r := startCollect(t, conn, br, 500*time.Millisecond)
				r.check(t)
				got := startInOrder(t, r.data("e"))
				switch policy {
				case "default", "drop":
					for i, err := range es[depth:] {
						if err != nil {
							t.Errorf("Send %d: %v, want nil (dropped and counted)", depth+i+1, err)
						}
					}
					if d != n-depth {
						t.Errorf("Client.DroppedEvents = %d, want %d", d, n-depth)
					}
					if policy == "drop" && calls.Load() != n-depth {
						t.Errorf("OnSlowClient ran %d times, want %d", calls.Load(), n-depth)
					}
					startWant(t, "events", r.data("e"), "e01", "e02", "e03", "e04")
				case "block":
					for i, err := range es[depth:] {
						if !errors.Is(err, celeris.ErrWaitBeforeDetach) {
							t.Errorf("Send %d under Block before the start: %v, want celeris.ErrWaitBeforeDetach", depth+i+1, err)
						}
					}
					if d != 0 {
						t.Errorf("Client.DroppedEvents = %d, want 0 (a refused wait is not a drop)", d)
					}
					startWant(t, "events", r.data("e"), "e01", "e02", "e03", "e04")
				case "close":
					if !errors.Is(es[depth], sse.ErrClientClosed) {
						t.Errorf("Send %d under Close: %v, want ErrClientClosed", depth+1, es[depth])
					}
					for i, err := range es[depth+1:] {
						if err == nil {
							t.Errorf("Send %d after the Close policy: nil, want an error", depth+i+2)
						}
					}
					if d != 1 || calls.Load() != 1 {
						t.Errorf("Client.DroppedEvents = %d and OnSlowClient ran %d times, want 1 and 1", d, calls.Load())
					}
					if len(got) > depth || (len(got) > 0 && got[len(got)-1] > depth) {
						t.Errorf("events after the Close policy: %v, want at most the queued e01 to e04", got)
					}
				}
			})
		}
	}
}

// TestStartBlockingSendBound1595: Send in blocking mode from OnConnect. The
// Client holds events up to the mark at which a blocking Send waits for its
// client (lowered here to 4 KiB with SetPace); past it Send would wait, which
// nothing may do before the start, so it returns celeris.ErrWaitBeforeDetach
// and the event is not taken. What was held arrives, in order, and no more.
func TestStartBlockingSendBound1595(t *testing.T) {
	sse.SetPace(t, 4<<10, 1<<10)
	body := strings.Repeat("x", 500)
	for _, row := range startRows() {
		t.Run(row.name, func(t *testing.T) {
			type result struct {
				errs       []error
				held, size int
			}
			res := make(chan result, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnConnect: func(_ *celeris.Context, c *sse.Client) error {
						var r result
						for i := 1; i <= 40; i++ {
							r.errs = append(r.errs, c.Send(sse.Event{Data: fmt.Sprintf("e%02d %s", i, body)}))
						}
						r.held, r.size = sse.HeldWrites(c)
						res <- r
						return nil
					},
					Handler: func(c *sse.Client) { <-c.Context().Done() },
				}))
			})
			conn, br := startDial(t, addr, "GET", "")
			var r result
			select {
			case r = <-res:
			case <-time.After(5 * time.Second):
				t.Fatal("OnConnect's Sends did not return: a Send waited before the start")
			}
			ok := 0
			for ok < len(r.errs) && r.errs[ok] == nil {
				ok++
			}
			for i, err := range r.errs[ok:] {
				if !errors.Is(err, celeris.ErrWaitBeforeDetach) {
					t.Errorf("Send %d past the mark: %v, want celeris.ErrWaitBeforeDetach", ok+i+1, err)
				}
			}
			if ok == 0 || ok == len(r.errs) || r.held != ok || r.size > 4<<10+600 {
				t.Errorf("%d Sends taken, %d held (%d bytes); want some, not all, every taken one held, at most the 4 KiB mark and one event", ok, r.held, r.size)
			}
			col := startCollect(t, conn, br, 500*time.Millisecond)
			col.check(t)
			var got []string
			for _, v := range col.data("e") {
				got = append(got, v[:3])
			}
			nums := startInOrder(t, got)
			if len(nums) != ok || (ok > 0 && nums[ok-1] != ok) {
				t.Errorf("arrived %v, want e01 to e%02d (what was held)", nums, ok)
			}
		})
	}
}

// TestStartUnboundedWritesCut1595: SendComment and WritePreparedEvent never
// wait for the client, so before the start they have no bound of their own:
// they are held up to the engines' unsent limit (64 MiB; 8 KiB here with
// SetHoldLimit), and the write that would pass it returns
// celeris.ErrStreamRefused and ends the stream, as the engines' write does. The
// client gets the headers and the end of the response, no event, and the
// Handler does not run.
func TestStartUnboundedWritesCut1595(t *testing.T) {
	sse.SetHoldLimit(t, 8<<10)
	pe := sse.NewPreparedEvent(sse.Event{Data: strings.Repeat("y", 1000)})
	for _, row := range startRows() {
		t.Run(row.name, func(t *testing.T) {
			errs := make(chan []error, 1)
			var handlerRuns atomic.Int32
			addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnConnect: func(_ *celeris.Context, c *sse.Client) error {
						var es []error
						for i := 0; i < 12; i++ {
							if i%2 == 0 {
								es = append(es, c.WritePreparedEvent(pe))
							} else {
								es = append(es, c.SendComment(strings.Repeat("z", 1000)))
							}
						}
						errs <- es
						return nil
					},
					Handler: func(c *sse.Client) {
						handlerRuns.Add(1)
						<-c.Context().Done()
					},
				}))
			})
			conn, br := startDial(t, addr, "GET", "")
			es := <-errs
			ok := 0
			for ok < len(es) && es[ok] == nil {
				ok++
			}
			if ok == 0 || ok == len(es) || !errors.Is(es[ok], celeris.ErrStreamRefused) {
				t.Fatalf("writes: %v; want some taken, then celeris.ErrStreamRefused", es)
			}
			for i, err := range es[ok+1:] {
				if err == nil {
					t.Errorf("write %d after the cut: nil, want an error", ok+i+2)
				}
			}
			r := startCollect(t, conn, br, 500*time.Millisecond)
			r.check(t)
			if len(r.body) != 0 || handlerRuns.Load() != 0 {
				t.Errorf("after the cut: %d body lines, Handler ran %d times; want 0 and 0", len(r.body), handlerRuns.Load())
			}
		})
	}
}

// TestStartWaitingPolicyNoDeadlock1595: OnConnect fills the queue of a Client
// under ClientPolicyBlock, then publishes to a Broker the Client joined, whose
// OnSlowSubscriber callback Sends to the Client. Off an event loop Publish
// waits for that callback, and OnConnect waits for it here in any case. The
// callback's Send and OnConnect's second Send would wait for room that only the
// start can make: both return celeris.ErrWaitBeforeDetach at once, and the
// stream starts with what was taken.
func TestStartWaitingPolicyNoDeadlock1595(t *testing.T) {
	for _, row := range startRows() {
		t.Run(row.name, func(t *testing.T) {
			cbErr := make(chan error, 1)
			var calls atomic.Int32
			b := sse.NewBroker(sse.BrokerConfig{
				SubscriberBuffer: 1,
				OnSlowSubscriber: func(c *sse.Client, _ *sse.PreparedEvent) sse.BrokerPolicy {
					// Only the first callback Sends: OnConnect waits for it, so it
					// runs before the start. A second one (the drain may not have
					// taken p1 yet) can run, on a loop's settle goroutine, after the
					// stream has ended, and a Send then is the misuse Send's
					// documentation forbids (the race detector reports it).
					if calls.Add(1) == 1 {
						cbErr <- c.Send(sse.Event{Data: "from-callback"})
					}
					return sse.BrokerPolicyDrop
				},
			})
			t.Cleanup(b.Close)
			type result struct{ first, second, callback error }
			res := make(chan result, 1)
			var once sync.Once
			addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					MaxQueueDepth:     1,
					OnSlowClient:      func(*sse.Client, sse.Event) sse.ClientPolicy { return sse.ClientPolicyBlock },
					OnConnect: func(_ *celeris.Context, c *sse.Client) error {
						var r result
						r.first = c.Send(sse.Event{Data: "e01"})
						r.second = c.Send(sse.Event{Data: "e02"})
						b.Subscribe(c)
						for i := 1; i <= 3; i++ {
							b.Publish(sse.Event{Data: fmt.Sprintf("p%d", i)})
						}
						select {
						case r.callback = <-cbErr:
						case <-time.After(5 * time.Second):
							r.callback = errors.New("the callback did not run")
						}
						once.Do(func() { res <- r })
						return nil
					},
					Handler: func(c *sse.Client) { <-c.Context().Done() },
				}))
			})
			conn, br := startDial(t, addr, "GET", "")
			var r result
			select {
			case r = <-res:
			case <-time.After(10 * time.Second):
				t.Fatal("OnConnect did not return: a wait before the start")
			}
			if r.first != nil {
				t.Errorf("first Send: %v, want nil (queued)", r.first)
			}
			if !errors.Is(r.second, celeris.ErrWaitBeforeDetach) {
				t.Errorf("Send to a full queue under Block in OnConnect: %v, want celeris.ErrWaitBeforeDetach", r.second)
			}
			if !errors.Is(r.callback, celeris.ErrWaitBeforeDetach) {
				t.Errorf("the callback's Send under Block before the start: %v, want celeris.ErrWaitBeforeDetach", r.callback)
			}
			got := startReadUntil(t, conn, br, "e01", "p1")
			got.check(t)
			if n := len(got.data("e02")) + len(got.data("from-callback")); n != 0 {
				t.Errorf("a refused Send arrived: %q", got.body)
			}
		})
	}
}

// TestStartUnsubscribeInOnConnect1595: OnConnect subscribes, two events are
// published, and OnConnect unsubscribes (as a handler that subscribes, then
// finds the request must be refused, does) and waits for the unsubscribe to
// return. Before the start the drain waits for the start, which cannot come
// while OnConnect waits, so the unsubscribe must not join the drain then: it
// returns once the subscriber is removed. OnConnect then rejects the request
// (the 403 is first, no event) or accepts it (the stream starts and what the
// drain had is written after the headers, in order).
func TestStartUnsubscribeInOnConnect1595(t *testing.T) {
	for _, mode := range []string{"reject", "accept"} {
		for _, row := range startRows() {
			t.Run(mode+"/"+row.name, func(t *testing.T) {
				b := sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: 8})
				t.Cleanup(b.Close)
				unsubbed := make(chan bool, 1)
				addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
					s.GET("/events", sse.New(sse.Config{
						HeartbeatInterval: -1,
						OnConnect: func(_ *celeris.Context, c *sse.Client) error {
							u := b.Subscribe(c)
							b.Publish(startEvent(1))
							b.Publish(startEvent(2))
							time.Sleep(20 * time.Millisecond) // the drain takes e01
							done := make(chan struct{})
							go func() { u(); close(done) }()
							select {
							case <-done:
								unsubbed <- true
							case <-time.After(3 * time.Second):
								unsubbed <- false // the unsubscribe waited for the start
							}
							if mode == "reject" {
								return celeris.NewHTTPError(403, "no")
							}
							return nil
						},
						Handler: func(c *sse.Client) { <-c.Context().Done() },
					}))
				})
				conn, br := startDial(t, addr, "GET", "")
				if !<-unsubbed {
					t.Fatal("the unsubscribe called before the start did not return within 3 s: it waited for a start that cannot come while OnConnect waits")
				}
				if mode == "reject" {
					_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
					first, err := br.ReadString('\n')
					if err != nil || !strings.HasPrefix(first, "HTTP/1.1 403") {
						t.Fatalf("rejected: first line %q (%v), want the 403", first, err)
					}
					return
				}
				r := startCollect(t, conn, br, 500*time.Millisecond)
				r.check(t)
				if got := startInOrder(t, r.data("e")); len(got) > 2 {
					t.Errorf("events after an unsubscribe in OnConnect: %v, want at most the two published before it", got)
				}
			})
		}
	}
}
