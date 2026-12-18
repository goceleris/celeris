//go:build linux

package sse_test

import (
	"bufio"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1595: nothing a Client is given reaches the connection before the
// stream's status line and headers, on every engine, whoever gives it and from
// wherever the Client was subscribed. Before the fix, on epoll, io_uring and
// adaptive, an event given to the Client before its stream had written its
// headers (a Send from OnConnect, or a Broker the Client joined in OnConnect)
// was the first thing on the wire (`17\r\n`, the event's chunk, not
// `HTTP/1.1 200 OK`), and the race detector reported the Broker's drain writing
// against the loop's Detach and the stream's WriteHeader. On std the event came
// after net/http's own implicit status line, with `content-type: text/plain`, and
// the middleware's headers were dropped as a superfluous WriteHeader. The tests
// run under -race in CI (the package's race step), with no skip.

// startRows are the engines and modes of the start tests: the three native
// engines, each with an inline and an async handler, and std, the control.
func startRows() []struct {
	name  string
	eng   celeris.EngineType
	async bool
} {
	var rows []struct {
		name  string
		eng   celeris.EngineType
		async bool
	}
	for _, eng := range paceEngines() {
		rows = append(rows,
			struct {
				name  string
				eng   celeris.EngineType
				async bool
			}{eng.String() + "/inline", eng, false},
			struct {
				name  string
				eng   celeris.EngineType
				async bool
			}{eng.String() + "/async", eng, true})
	}
	return append(rows, struct {
		name  string
		eng   celeris.EngineType
		async bool
	}{"std", celeris.Std, false})
}

// startRead is what a raw client read of a stream's start: the lines up to the
// end of the headers, and the id and data lines and comments after them.
type startRead struct {
	first  string   // the first line on the wire
	ctype  string   // the content-type header's value
	before []string // body lines that came before the end of the headers (must be none)
	body   []string // "id: x", "data: x" and ": comment" lines, in order
}

// startDial sends a GET for /events (with a Last-Event-ID when lastID is set)
// on a raw connection.
func startDial(t *testing.T, addr, method, lastID string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	req := method + " /events HTTP/1.1\r\nHost: x\r\nAccept: text/event-stream\r\n"
	if lastID != "" {
		req += "Last-Event-ID: " + lastID + "\r\n"
	}
	if _, err := conn.Write([]byte(req + "\r\n")); err != nil {
		t.Fatal(err)
	}
	return conn, bufio.NewReader(conn)
}

// startReadUntil reads the stream until it has seen a data line for each value
// of done, and returns what it saw. It fails the test if that does not come
// within 5 s. A status line that comes after body lines (the defect) still
// starts the headers, so the read goes on and check reports it.
func startReadUntil(t *testing.T, conn net.Conn, br *bufio.Reader, done ...string) startRead {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	want := map[string]bool{}
	for _, d := range done {
		want["data: "+d] = true
	}
	var r startRead
	inHead := false
	headDone := false
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("stream read: %v; still waiting for %v; so far %+v", err, want, r)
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
			continue // a chunk size line or the blank line after an event
		}
		if !headDone {
			r.before = append(r.before, l)
		} else {
			r.body = append(r.body, l)
		}
		delete(want, l)
		if len(want) == 0 {
			return r
		}
	}
}

// check fails t unless the status line came first, with the event-stream
// content-type, and nothing of the body before the end of the headers.
func (r startRead) check(t *testing.T) {
	t.Helper()
	if !strings.HasPrefix(r.first, "HTTP/1.1 200") {
		t.Errorf("first line on the wire %q, want the status line HTTP/1.1 200", r.first)
	}
	if !strings.HasPrefix(r.ctype, "text/event-stream") {
		t.Errorf("content-type %q, want text/event-stream", r.ctype)
	}
	if len(r.before) > 0 {
		t.Errorf("body lines before the end of the headers: %q", r.before)
	}
}

// data returns the data lines' values whose value has the prefix p, in order.
func (r startRead) data(p string) []string {
	var out []string
	for _, l := range r.body {
		if v, ok := strings.CutPrefix(l, "data: "); ok && strings.HasPrefix(v, p) {
			out = append(out, v)
		}
	}
	return out
}

func startWant(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s: got %q, want %q (each once, in this order)", what, got, want)
	}
}

func startPublish(b *sse.Broker, prefix string, n int) {
	for i := 1; i <= n; i++ {
		b.Publish(sse.Event{Data: prefix + string(rune('0'+i))})
	}
}

// TestStartBrokerSubscribedInOnConnect1595: a Client subscribed to a Broker
// from OnConnect, with events published before the stream has written its
// headers, from OnConnect itself ("inside") and from another goroutine while
// OnConnect runs ("goroutine"). The status line and the event-stream headers
// come first; the early events follow them, all of them and in publish order,
// and then the event the Handler publishes.
func TestStartBrokerSubscribedInOnConnect1595(t *testing.T) {
	for _, mode := range []string{"inside", "goroutine"} {
		for _, row := range startRows() {
			t.Run(mode+"/"+row.name, func(t *testing.T) {
				// Room for every event, so that no slow-subscriber policy can
				// drop one: a missing event is the start's.
				b := sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: 256})
				t.Cleanup(b.Close)
				inOC := make(chan struct{}, 1)
				published := make(chan struct{})
				addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
					s.GET("/events", sse.New(sse.Config{
						HeartbeatInterval: -1,
						OnConnect: func(_ *celeris.Context, c *sse.Client) error {
							b.Subscribe(c) // ends with the stream (the drain's AfterFunc)
							if mode == "inside" {
								startPublish(b, "early", 5)
							} else {
								inOC <- struct{}{}
								select {
								case <-published:
								case <-time.After(5 * time.Second):
								}
							}
							// Give the drain time to take the events before
							// the headers can be written.
							time.Sleep(20 * time.Millisecond)
							return nil
						},
						Handler: func(c *sse.Client) {
							b.Publish(sse.Event{Data: "late"})
							<-c.Context().Done()
						},
					}))
				})
				conn, br := startDial(t, addr, "GET", "")
				if mode == "goroutine" {
					select {
					case <-inOC:
					case <-time.After(5 * time.Second):
						t.Fatal("OnConnect did not run")
					}
					startPublish(b, "early", 5)
					close(published)
				}
				r := startReadUntil(t, conn, br, "late")
				r.check(t)
				startWant(t, "events", r.data(""), "early1", "early2", "early3", "early4", "early5", "late")
			})
		}
	}
}

// TestStartBrokerSubscribedFirstInHandler1595: the documented pattern, the
// Handler's first statement subscribes the Client (the docs' Broker example),
// and a goroutine publishes from before the request until the client has read
// an event, so that a Publish lands as Subscribe returns. The headers are
// written before the Handler runs, so the status line comes first; this test
// keeps it so. Ten connections per row.
func TestStartBrokerSubscribedFirstInHandler1595(t *testing.T) {
	for _, row := range startRows() {
		t.Run(row.name, func(t *testing.T) {
			b := sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: 256})
			t.Cleanup(b.Close)
			addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					Handler: func(c *sse.Client) {
						unsub := b.Subscribe(c)
						defer unsub()
						<-c.Context().Done()
					},
				}))
			})
			for range 10 {
				var stop atomic.Bool
				storm := make(chan struct{})
				go func() {
					defer close(storm)
					for !stop.Load() {
						b.Publish(sse.Event{Data: "storm"})
						time.Sleep(20 * time.Microsecond)
					}
				}()
				conn, br := startDial(t, addr, "GET", "")
				r := startReadUntil(t, conn, br, "storm")
				stop.Store(true)
				<-storm
				_ = conn.Close()
				r.check(t)
			}
		})
	}
}

// TestStartSendFromOnConnect1595: Send and SendComment from OnConnect, no
// Broker, in blocking mode and in queued mode (MaxQueueDepth). The Send returns
// nil (the event is held, or queued), and the events follow the headers in
// order, before the Handler's own.
func TestStartSendFromOnConnect1595(t *testing.T) {
	for _, queued := range []bool{false, true} {
		for _, row := range startRows() {
			name := "blocking/" + row.name
			depth := 0
			if queued {
				name, depth = "queued/"+row.name, 8
			}
			t.Run(name, func(t *testing.T) {
				sendErr := make(chan error, 4)
				addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
					s.GET("/events", sse.New(sse.Config{
						HeartbeatInterval: -1,
						MaxQueueDepth:     depth,
						OnConnect: func(_ *celeris.Context, c *sse.Client) error {
							sendErr <- c.Send(sse.Event{Data: "early1"})
							sendErr <- c.SendComment("early comment")
							sendErr <- c.Send(sse.Event{Data: "early2"})
							return nil
						},
						Handler: func(c *sse.Client) {
							sendErr <- c.Send(sse.Event{Data: "late"})
							<-c.Context().Done()
						},
					}))
				})
				conn, br := startDial(t, addr, "GET", "")
				r := startReadUntil(t, conn, br, "late")
				r.check(t)
				for range 4 {
					if err := <-sendErr; err != nil {
						t.Errorf("Send: %v, want nil", err)
					}
				}
				startWant(t, "events", r.data(""), "early1", "early2", "late")
				comment := -1
				for i, l := range r.body {
					if l == ": early comment" {
						comment = i
					}
				}
				// Blocking mode holds the Sends and the comment in one list, in the
				// order given; queued mode queues the Sends, and the queue is
				// written after what direct writes held, so the comment comes first.
				switch {
				case comment < 0:
					t.Errorf("the comment did not arrive: %q", r.body)
				case !queued && (comment == 0 || comment > len(r.body)-2 || r.body[comment-1] != "data: early1"):
					t.Errorf("blocking mode: the comment is not between early1 and early2: %q", r.body)
				case queued && comment != 0:
					t.Errorf("queued mode: the comment is not first (held writes before the queue): %q", r.body)
				}
			})
		}
	}
}

// TestStartReplayOrder1595: a Client subscribed from OnConnect to a Broker with
// a ReplayStore, with a Last-Event-ID, is caught up after the stream's headers,
// never before (celeris#1595; the replay is the Broker's since Config.ReplayStore
// left the API). The store holds events 1 to 3 and the client last saw 1: the
// subscriber's drain waits for the start, so the wire has the status line and
// the headers first, then the Send made from OnConnect (held, written right
// after the headers), then the replay, 2 and 3, and the event published from
// OnConnect while the subscriber was catching up, which the store numbered 4:
// each once and in order. The Handler's Send, which carries no id, comes after
// the held one.
func TestStartReplayOrder1595(t *testing.T) {
	for _, row := range startRows() {
		t.Run(row.name, func(t *testing.T) {
			b := sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: 256, ReplayStore: sse.NewRingBuffer(64)})
			t.Cleanup(b.Close)
			startPublish(b, "old", 3) // ids 1 to 3, before anyone is subscribed
			addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnConnect: func(_ *celeris.Context, c *sse.Client) error {
						if err := c.Send(sse.Event{Data: "early"}); err != nil {
							t.Errorf("Send from OnConnect: %v", err)
						}
						b.Subscribe(c) // ends with the stream (the drain's AfterFunc)
						b.Publish(sse.Event{Data: "broker"})
						// Give the drain time to write the replay before the
						// headers, which it must not do.
						time.Sleep(20 * time.Millisecond)
						return nil
					},
					Handler: func(c *sse.Client) {
						if err := c.Send(sse.Event{Data: "late"}); err != nil {
							t.Errorf("Send from Handler: %v", err)
						}
						<-c.Context().Done()
					},
				}))
			})
			conn, br := startDial(t, addr, "GET", "1")
			r := startReadUntil(t, conn, br, "late", "broker", "old3")
			r.check(t)
			var ids []string
			for _, l := range r.body {
				if v, ok := strings.CutPrefix(l, "id: "); ok {
					ids = append(ids, v)
				}
			}
			startWant(t, "ids", ids, "2", "3", "4")
			startWant(t, "replayed events", r.data("old"), "old2", "old3")
			startWant(t, "sent events", append(r.data("early"), r.data("late")...), "early", "late")
			startWant(t, "broker event", r.data("broker"), "broker")
			idx := func(v string) int {
				for i, l := range r.body {
					if l == "data: "+v {
						return i
					}
				}
				return -1
			}
			if idx("early") > idx("old2") || idx("old3") > idx("broker") {
				t.Errorf("order: %q; want early (held) first, then the replay (old2, old3), then broker", r.body)
			}
		})
	}
}

// TestStartOnSlowSubscriberSend1595: an OnSlowSubscriber callback that Sends to
// a Client subscribed in OnConnect, before the stream has started. Its Send
// reads the Client's queue, which the stream set up after OnConnect before the
// fix (a race the detector reports); it is now set before OnConnect. OnConnect holds the Client's lock for a moment
// (HoldClientLock), so the subscriber's drain stops at its first event and the
// third Publish finds the queue of one full: the callback runs.
func TestStartOnSlowSubscriberSend1595(t *testing.T) {
	for _, row := range startRows() {
		t.Run(row.name, func(t *testing.T) {
			var callbacks atomic.Int32
			b := sse.NewBroker(sse.BrokerConfig{
				SubscriberBuffer: 1,
				OnSlowSubscriber: func(c *sse.Client, _ *sse.PreparedEvent) sse.BrokerPolicy {
					if callbacks.Add(1) == 1 {
						if err := c.Send(sse.Event{Data: "slow"}); err != nil {
							t.Errorf("Send from OnSlowSubscriber: %v", err)
						}
					}
					return sse.BrokerPolicyDrop
				},
			})
			t.Cleanup(b.Close)
			inOC := make(chan struct{}, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					MaxQueueDepth:     8,
					OnConnect: func(_ *celeris.Context, c *sse.Client) error {
						b.Subscribe(c)
						release := sse.HoldClientLock(c)
						inOC <- struct{}{}
						time.Sleep(100 * time.Millisecond)
						release()
						return nil
					},
					Handler: func(c *sse.Client) {
						if err := c.Send(sse.Event{Data: "late"}); err != nil {
							t.Errorf("Send from Handler: %v", err)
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
			startPublish(b, "pub", 3) // returns once the callback has run
			if callbacks.Load() == 0 {
				t.Fatal("the OnSlowSubscriber callback did not run")
			}
			r := startReadUntil(t, conn, br, "late", "slow", "pub1")
			r.check(t)
			startWant(t, "callback's Send", r.data("slow"), "slow")
			startWant(t, "Handler's Send", r.data("late"), "late")
			if p := r.data("pub"); len(p) == 0 || p[0] != "pub1" {
				t.Errorf("published events %q: want pub1 first (the drain's), then what the queue held", p)
			}
		})
	}
}

// TestStartHeadAndRejectWithBroker1595: a HEAD request whose OnConnect
// subscribes and publishes gets the headers and no body; a GET whose OnConnect
// subscribes, publishes and then rejects gets the rejection's status first and
// no event; a GET whose OnConnect closes the Client gets the headers and the end
// of an empty stream, and the Handler does not run. None of them hangs.
func TestStartHeadAndRejectWithBroker1595(t *testing.T) {
	for _, row := range startRows() {
		t.Run(row.name, func(t *testing.T) {
			b := sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: 256})
			t.Cleanup(b.Close)
			var handlerRuns atomic.Int32
			addr, _, _ := paceServer(t, celeris.Config{Engine: row.eng, AsyncHandlers: row.async}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnConnect: func(cc *celeris.Context, c *sse.Client) error {
						b.Subscribe(c)
						startPublish(b, "early", 2)
						_ = c.Send(sse.Event{Data: "sent"})
						time.Sleep(20 * time.Millisecond)
						switch cc.Query("do") {
						case "reject":
							return celeris.NewHTTPError(403, "no")
						case "close":
							_ = c.Close()
						}
						return nil
					},
					Handler: func(c *sse.Client) {
						// None of the three requests runs it: HEAD and a
						// rejection never do, and a Client closed in OnConnect
						// gets the headers and the end of the response only.
						handlerRuns.Add(1)
						<-c.Context().Done()
					},
				}))
			})
			raw := func(req string) string {
				conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				if _, err := conn.Write([]byte(req)); err != nil {
					t.Fatal(err)
				}
				_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
				var sb strings.Builder
				buf := make([]byte, 4096)
				for {
					n, err := conn.Read(buf)
					sb.Write(buf[:n])
					if err != nil {
						return sb.String()
					}
				}
			}

			head := raw("HEAD /events HTTP/1.1\r\nHost: x\r\n\r\n")
			if !strings.HasPrefix(head, "HTTP/1.1 200") || !strings.Contains(strings.ToLower(head), "content-type: text/event-stream") {
				t.Errorf("HEAD: %q, want a 200 with the event-stream headers first", head)
			}
			if _, body, _ := strings.Cut(head, "\r\n\r\n"); body != "" {
				t.Errorf("HEAD: body %q after the headers, want none", body)
			}

			rej := raw("GET /events?do=reject HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
			if !strings.HasPrefix(rej, "HTTP/1.1 403") || strings.Contains(rej, "early") || strings.Contains(rej, "sent") {
				t.Errorf("rejected GET: %q, want the 403 first and no event", rej)
			}

			closed := raw("GET /events?do=close HTTP/1.1\r\nHost: x\r\n\r\n")
			if !strings.HasPrefix(closed, "HTTP/1.1 200") || !strings.Contains(strings.ToLower(closed), "content-type: text/event-stream") ||
				strings.Contains(closed, "early") || strings.Contains(closed, "sent") {
				t.Errorf("GET closed in OnConnect: %q, want the event-stream headers and no event", closed)
			}
			if n := handlerRuns.Load(); n != 0 {
				t.Errorf("Handler ran %d times for HEAD, a rejection and a Client closed in OnConnect, want 0", n)
			}
		})
	}
}
