//go:build linux

package sse_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1759: a Close answer ends an SSE stream over h2c.
//
// Over HTTP/2 the drain goroutine (or a blocking Send, or a Broker's drain) is
// parked in the engine's wait for the peer's flow-control window, and the wait
// listened to the stream's context only: ClientPolicyClose, BrokerPolicyClose and
// Client.Close cancelled the Client's own context, which the wait never saw, so
// the stream and its goroutine lived until the stall judge's verdict (a minimum
// rate over WriteTimeout) and, at WriteTimeout -1, for ever. The fix resets the
// stream with RST_STREAM(CANCEL) from Client.Close's contended branch and from
// ClientPolicyClose, and, on std, cuts the write the response is parked in.
//
// The client of these cells is a raw h2c client that grants no window (an
// INITIAL_WINDOW_SIZE of 0, no WINDOW_UPDATE of the stream), so the first DATA
// of the response parks the write, and that keeps reading frames, so that it
// sees the RST_STREAM and its code. Every cell is run on epoll, io_uring (when
// the runner has it), adaptive and std, at WriteTimeout 30 s and -1 (and 1 s for
// the close shapes, where the code tells the Close's reset, CANCEL, from the
// stall judge's, INTERNAL_ERROR, which comes WriteTimeout after the stall).
//
// The tests have a bound on how long after the Close the stream ends:
// closeBound1759. A Close that races a write that is not parked can end the
// stream with RST_STREAM(CANCEL) instead of END_STREAM (accepted, see
// Client.Close); no cell here has that race: the stream is parked when the
// Close answer comes.
const closeBound1759 = 2 * time.Second

var payload1759 = strings.Repeat("x", 100)

// closeAfterPark1759 is how long after the handler's blocking Send began (it
// parks at once: the client's window is 0) the external Close is made. Short,
// so that at WriteTimeout 1 s the Close is far ahead of the stall judge's
// verdict (about 1 s after the wait began, 850 ms later) even on a loaded -race
// runner; it is still long enough for the Send to be parked (a few ms).
const closeAfterPark1759 = 150 * time.Millisecond

// h2c1759 is a raw h2c client of one stream (id 1) that records what the server
// does with it.
type h2c1759 struct {
	tb   testing.TB
	conn net.Conn
	fr   *http2.Framer
	wmu  sync.Mutex

	mu         sync.Mutex
	gotHeaders chan struct{}
	ended      chan struct{} // closed at the first end of stream 1 (or of the connection)
	readerDone chan struct{}
	end        endEvent1759
	rsts       int
	dataBytes  int
	dataAfter  int // DATA frames after the end
	headersAt  time.Time
}

type endEvent1759 struct {
	kind string // "end_stream", "rst", or "conn"
	code http2.ErrCode
	at   time.Time
	err  error
}

func (e endEvent1759) String() string {
	switch e.kind {
	case "rst":
		return "RST_STREAM(" + e.code.String() + ")"
	case "conn":
		return fmt.Sprintf("connection ended: %v", e.err)
	}
	return e.kind
}

// dialH2c1759 speaks h2c by hand to addr (the preface, SETTINGS with
// INITIAL_WINDOW_SIZE window, one GET /events with END_STREAM), waits for the
// response HEADERS of stream 1, and goes on reading frames in the background:
// it acknowledges SETTINGS and PING, credits the connection window for the DATA
// it receives, and never credits the stream's: grant does.
func dialH2c1759(tb testing.TB, addr string, window uint32) *h2c1759 {
	tb.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		tb.Fatalf("dial: %v", err)
	}
	c := &h2c1759{
		tb: tb, conn: conn, fr: http2.NewFramer(conn, conn),
		gotHeaders: make(chan struct{}), ended: make(chan struct{}), readerDone: make(chan struct{}),
	}
	tb.Cleanup(c.close)
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
		tb.Fatalf("preface: %v", err)
	}
	if err := c.fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: window}); err != nil {
		tb.Fatalf("settings: %v", err)
	}
	var hb bytes.Buffer
	enc := hpack.NewEncoder(&hb)
	for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", addr}, {":path", "/events"}, {"accept", "text/event-stream"}} {
		if err := enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}); err != nil {
			tb.Fatal(err)
		}
	}
	if err := c.fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
		tb.Fatalf("headers: %v", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})
	go c.read()
	select {
	case <-c.gotHeaders:
	case <-c.ended:
		// Both channels can be closed by the time this select runs (a stream
		// that ends at once, as a Close before the start does): headers first.
		c.mu.Lock()
		seen := !c.headersAt.IsZero()
		c.mu.Unlock()
		if !seen {
			tb.Fatalf("the stream ended before its response headers: %v", c.endEvent())
		}
	case <-time.After(10 * time.Second):
		tb.Fatal("no response headers within 10 s")
	}
	return c
}

func (c *h2c1759) close() {
	_ = c.conn.Close()
	<-c.readerDone
}

func (c *h2c1759) markEnd(e endEvent1759) {
	// c.mu is held.
	if c.end.kind != "" {
		return
	}
	e.at = time.Now()
	c.end = e
	close(c.ended)
}

func (c *h2c1759) read() {
	defer close(c.readerDone)
	for {
		f, err := c.fr.ReadFrame()
		if err != nil {
			c.mu.Lock()
			c.markEnd(endEvent1759{kind: "conn", err: err})
			c.mu.Unlock()
			return
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				c.wmu.Lock()
				_ = c.fr.WriteSettingsAck()
				c.wmu.Unlock()
			}
		case *http2.PingFrame:
			if !f.IsAck() {
				c.wmu.Lock()
				_ = c.fr.WritePing(true, f.Data)
				c.wmu.Unlock()
			}
		case *http2.GoAwayFrame:
			c.mu.Lock()
			c.markEnd(endEvent1759{kind: "conn", err: fmt.Errorf("GOAWAY %v", f.ErrCode)})
			c.mu.Unlock()
		case *http2.HeadersFrame:
			if f.StreamID != 1 {
				continue
			}
			c.mu.Lock()
			if c.headersAt.IsZero() {
				c.headersAt = time.Now()
				close(c.gotHeaders)
			}
			if f.StreamEnded() {
				c.markEnd(endEvent1759{kind: "end_stream"})
			}
			c.mu.Unlock()
		case *http2.DataFrame:
			if f.StreamID != 1 {
				continue
			}
			if n := len(f.Data()); n > 0 {
				c.wmu.Lock()
				_ = c.fr.WriteWindowUpdate(0, uint32(n))
				c.wmu.Unlock()
			}
			c.mu.Lock()
			if c.end.kind != "" {
				c.dataAfter++
			}
			c.dataBytes += len(f.Data())
			if f.StreamEnded() {
				c.markEnd(endEvent1759{kind: "end_stream"})
			}
			c.mu.Unlock()
		case *http2.RSTStreamFrame:
			if f.StreamID != 1 {
				continue
			}
			c.mu.Lock()
			c.rsts++
			c.markEnd(endEvent1759{kind: "rst", code: f.ErrCode})
			c.mu.Unlock()
		}
	}
}

// reset sends RST_STREAM(CANCEL) for stream 1, as a client that gives up does.
func (c *h2c1759) reset() {
	c.wmu.Lock()
	_ = c.fr.WriteRSTStream(1, http2.ErrCodeCancel)
	c.wmu.Unlock()
}

// grant gives stream 1 n bytes of window.
func (c *h2c1759) grant(n uint32) {
	c.wmu.Lock()
	_ = c.fr.WriteWindowUpdate(1, n)
	c.wmu.Unlock()
}

func (c *h2c1759) endEvent() endEvent1759 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.end
}

// await waits up to d for the stream to end and returns how.
func (c *h2c1759) await(d time.Duration) (endEvent1759, bool) {
	select {
	case <-c.ended:
		return c.endEvent(), true
	case <-time.After(d):
		return endEvent1759{}, false
	}
}

// counts returns the RST_STREAM frames of stream 1, the DATA bytes and the DATA
// frames that arrived after its end.
func (c *h2c1759) counts() (rsts, dataBytes, dataAfter int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rsts, c.dataBytes, c.dataAfter
}

// cell1759 is one engine of the matrix; the route is async (the h2 stream runs
// on the worker pool, as the SSE package requires on the native engines).
type cell1759 struct {
	name   string
	engine celeris.EngineType
}

func cells1759(t *testing.T) []cell1759 {
	t.Helper()
	var cells []cell1759
	for _, c := range nonReadCells888(t) {
		if strings.HasSuffix(c.name, "/sync") {
			continue
		}
		cells = append(cells, cell1759{strings.TrimSuffix(c.name, "/async"), c.engine})
	}
	return cells
}

func (c cell1759) native() bool { return c.engine != celeris.Std }

// rec1759 is what a server of these cells records.
type rec1759 struct {
	disconnected chan time.Time // OnDisconnect ran (one value)
	closeAt      atomic.Int64   // unix nanos: when the Close answer was given (or Close called)
	slow         atomic.Int32   // OnSlowClient / OnSlowSubscriber calls
	dropped      atomic.Int32   // of them, the ones that answered Drop
	closeRet     chan error     // Client.Close's return, for the external-Close shape
	sendRet      chan error     // the parked Send's return, for the external-Close shape
	sendAt       atomic.Int64   // unix nanos: when that Send returned
	handlerDone  chan time.Time // the handler returned (one value)
	subscribed   chan struct{}
}

func newRec1759() *rec1759 {
	return &rec1759{
		disconnected: make(chan time.Time, 1),
		closeRet:     make(chan error, 1),
		sendRet:      make(chan error, 1),
		handlerDone:  make(chan time.Time, 1),
		subscribed:   make(chan struct{}, 1),
	}
}

func (r *rec1759) markClose() { r.closeAt.CompareAndSwap(0, time.Now().UnixNano()) }

func (r *rec1759) closedAt() time.Time { return time.Unix(0, r.closeAt.Load()) }

func (r *rec1759) onDisconnect(*celeris.Context, *sse.Client) {
	select {
	case r.disconnected <- time.Now():
	default:
	}
}

func wtName1759(wt time.Duration) string {
	if wt < 0 {
		return "wt-1"
	}
	return "wt" + wt.String()
}

func serve1759(tb testing.TB, cell cell1759, wt time.Duration, h celeris.HandlerFunc) (addr string, shutdown func()) {
	tb.Helper()
	return startSSEServerCfg(tb, celeris.Config{
		Engine:          cell.engine,
		AsyncHandlers:   true,
		WriteTimeout:    wt,
		ShutdownTimeout: 2 * time.Second,
	}, true, h)
}

// sseGoroutines1759 counts the goroutines that the SSE package or the h2 send
// window's wait still holds (their stacks name them). The test's own goroutines
// are in package sse_test, which "middleware/sse." does not match.
func sseGoroutines1759() (int, string) {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var left []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "celeris/middleware/sse.") || strings.Contains(g, "AwaitSendWindowRate") {
			left = append(left, g)
		}
	}
	return len(left), strings.Join(left, "\n\n")
}

// noGoroutineLeft1759 waits up to 5 s for the goroutines the stream held to be
// gone: none of the SSE package's and none parked in the send window's wait (the
// drain, the handler, a Broker's drain, the heartbeat, a Close). That count is
// the assertion. The process's total (runtime.NumGoroutine) is logged against
// what it was before the connection, not asserted: the engines and the h2 worker
// pool may keep goroutines they started for the first stream, which says nothing
// about this one.
func noGoroutineLeft1759(t *testing.T, before int) {
	t.Helper()
	var n int
	var stacks string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		n, stacks = sseGoroutines1759()
		if n == 0 {
			t.Logf("goroutines: %d before the connection, %d now, none of the SSE package or the send-window wait", before, runtime.NumGoroutine())
			return
		}
		if time.Now().After(deadline) {
			break
		}
	}
	t.Errorf("goroutines left after the stream ended: %d of the SSE package or the send-window wait (%d in all, %d before the connection):\n%s", n, runtime.NumGoroutine(), before, stacks)
}

// wantClosed1759 is the common read of a stream whose Close answer was given
// (closeAt) while its write was parked: it ended within closeBound1759 of the
// answer, by RST_STREAM(CANCEL) on the native engines (an end of any kind on
// std, whose server resets with INTERNAL_ERROR) and, at WriteTimeout 1 s, never
// by the stall judge's INTERNAL_ERROR on the native engines; no END_STREAM, one
// RST_STREAM for the stream, and nothing after it.
func wantClosed1759(t *testing.T, cell cell1759, c *h2c1759, r *rec1759) {
	t.Helper()
	ev, ok := c.await(closeBound1759 + 3*time.Second)
	if !ok {
		t.Fatalf("the stream did not end within %v of the Close answer: a Close answer does not end an h2c stream (celeris#1759)", closeBound1759+3*time.Second)
	}
	took := ev.at.Sub(r.closedAt())
	t.Logf("%s: the stream ended %v after the Close answer: %s", cell.name, took.Round(time.Millisecond), ev)
	if took > closeBound1759 {
		t.Errorf("the stream ended %v after the Close answer, want within %v", took, closeBound1759)
	}
	if cell.native() {
		if ev.kind != "rst" || ev.code != http2.ErrCodeCancel {
			t.Errorf("the stream ended with %s, want RST_STREAM(CANCEL) from a Close answer", ev)
		}
	} else if ev.kind == "conn" {
		t.Errorf("std ended the whole connection (%s), want the stream only", ev)
	}
	select {
	case at := <-r.disconnected:
		t.Logf("OnDisconnect ran %v after the end", at.Sub(ev.at).Round(time.Millisecond))
	case <-time.After(5 * time.Second):
		t.Errorf("OnDisconnect did not run within 5 s of the end of the stream")
	}
	time.Sleep(300 * time.Millisecond) // a second reset, or data after the first, would be here
	rsts, _, after := c.counts()
	if ev.kind == "rst" && rsts != 1 {
		t.Errorf("%d RST_STREAM frames for the stream, want exactly 1", rsts)
	}
	if after != 0 {
		t.Errorf("%d DATA frames after the end of the stream", after)
	}
}

// close1759 is a shape that answers Close, run against every cell.
type close1759 struct {
	name string
	// run sets up the server, parks its write and has the Close answer given;
	// it returns when the answer has been given.
	run func(t *testing.T, cell cell1759, wt time.Duration) (c *h2c1759, r *rec1759, before int)
}

// slowClientServer1759 serves a queued SSE stream whose OnSlowClient answers
// policy: the handler sends an event every 2 ms until its Send fails or its
// context ends. The first event parks the drain in the window wait (the client
// grants none), the next 4 fill the queue, and the one after is the slow client.
func slowClientServer1759(tb testing.TB, cell cell1759, wt time.Duration, policy sse.ClientPolicy) (string, *rec1759, func()) {
	r := newRec1759()
	h := sse.New(sse.Config{
		HeartbeatInterval: -1,
		MaxQueueDepth:     4,
		OnSlowClient: func(*sse.Client, sse.Event) sse.ClientPolicy {
			r.slow.Add(1)
			if policy == sse.ClientPolicyClose {
				r.markClose()
			} else {
				r.dropped.Add(1)
			}
			return policy
		},
		OnDisconnect: r.onDisconnect,
		Handler: func(client *sse.Client) {
			defer func() {
				select {
				case r.handlerDone <- time.Now():
				default:
				}
			}()
			ctx := client.Context()
			for {
				if err := client.Send(sse.Event{Data: payload1759}); err != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Millisecond):
				}
			}
		},
	})
	addr, shutdown := serve1759(tb, cell, wt, h)
	return addr, r, shutdown
}

// TestH2CCloseAnswerEndsStream1759 is the finding: every shape that answers
// Close while the write is parked for the client's window ends the stream
// promptly, on every engine and at every WriteTimeout.
//
// The std cells at WriteTimeout 1 s (named ".../control-passes-on-main") are
// controls, not detectors: std's own write watchdog cuts the parked write at
// about 1 s, inside the bound, with or without the fix. The native cells at all
// three timeouts and std at 30 s and -1 fail on main.
func TestH2CCloseAnswerEndsStream1759(t *testing.T) {
	shapes := []close1759{
		{"slowclient-close", func(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int) {
			addr, r, shutdown := slowClientServer1759(t, cell, wt, sse.ClientPolicyClose)
			t.Cleanup(shutdown)
			before := runtime.NumGoroutine()
			c := dialH2c1759(t, addr, 0)
			deadline := time.Now().Add(5 * time.Second)
			for r.slow.Load() == 0 {
				if time.Now().After(deadline) {
					t.Fatal("OnSlowClient never ran")
				}
				time.Sleep(5 * time.Millisecond)
			}
			return c, r, before
		}},
		{"external-close", func(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int) {
			// A blocking Send parks in the window wait, holding the Client's lock;
			// another goroutine's Close is the answer.
			r := newRec1759()
			h := sse.New(sse.Config{
				HeartbeatInterval: -1,
				OnDisconnect:      r.onDisconnect,
				Handler: func(client *sse.Client) {
					defer func() {
						select {
						case r.handlerDone <- time.Now():
						default:
						}
					}()
					go func() {
						time.Sleep(closeAfterPark1759) // the Send below is parked by now
						r.markClose()
						r.closeRet <- client.Close()
					}()
					err := client.Send(sse.Event{Data: payload1759})
					r.sendAt.Store(time.Now().UnixNano())
					r.sendRet <- err
				},
			})
			addr, shutdown := serve1759(t, cell, wt, h)
			t.Cleanup(shutdown)
			before := runtime.NumGoroutine()
			c := dialH2c1759(t, addr, 0)
			return c, r, before
		}},
		{"broker-close", func(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int) {
			return brokerCase1759(t, cell, wt, sse.BrokerPolicyClose, false)
		}},
		{"broker-default-close-with-store", func(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int) {
			return brokerCase1759(t, cell, wt, sse.BrokerPolicyClose, true)
		}},
	}
	for _, cell := range cells1759(t) {
		for _, sh := range shapes {
			for _, wt := range []time.Duration{30 * time.Second, -1, time.Second} {
				name := cell.name + "/" + sh.name + "/" + wtName1759(wt)
				if !cell.native() && wt == time.Second {
					// std at WriteTimeout 1 s: its own write watchdog cuts the parked
					// write at about 1 s, inside the 2 s bound, so these pass on main.
					name += "/control-passes-on-main"
				}
				t.Run(name, func(t *testing.T) {
					c, r, before := sh.run(t, cell, wt)
					wantClosed1759(t, cell, c, r)
					if sh.name == "external-close" {
						select {
						case err := <-r.closeRet:
							if err != nil {
								t.Errorf("Client.Close returned %v after the reset, want nil", err)
							}
						case <-time.After(2 * time.Second):
							t.Error("Client.Close did not return")
						}
						select {
						case err := <-r.sendRet:
							// On std over h2c detachedWriter.flush drops the Flush error and
							// returns nil, so after the cut the Send can return nil: there the
							// assertion is that the Send RETURNED (below, it did not stay
							// parked) after the Close; the native engines return the reset's
							// error.
							if err == nil && cell.native() {
								t.Error("the parked Send returned nil, want its error")
							}
							if at := time.Unix(0, r.sendAt.Load()); at.Before(r.closedAt()) {
								t.Errorf("the Send returned %v before the Close: the client's window was not zero", r.closedAt().Sub(at))
							}
						case <-time.After(2 * time.Second):
							t.Error("the parked Send did not return")
						}
					}
					c.close()
					noGoroutineLeft1759(t, before)
				})
			}
		}
	}
}

// brokerCase1759 serves a Broker subscriber with a buffer of 2 whose drain parks
// on the client's window, publishes until the subscriber's queue overflows, and
// returns once the policy has answered. withStore is the default policy of a
// Broker with a ReplayStore (a slow subscriber is closed): no callback is set.
func brokerCase1759(t *testing.T, cell cell1759, wt time.Duration, policy sse.BrokerPolicy, withStore bool) (*h2c1759, *rec1759, int) {
	t.Helper()
	r := newRec1759()
	cfg := sse.BrokerConfig{SubscriberBuffer: 2}
	if withStore {
		cfg.ReplayStore = sse.NewRingBuffer(100)
	} else {
		cfg.OnSlowSubscriber = func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy {
			r.slow.Add(1)
			if policy == sse.BrokerPolicyClose {
				r.markClose()
			} else {
				r.dropped.Add(1)
			}
			return policy
		}
	}
	b := sse.NewBroker(cfg)
	t.Cleanup(b.Close)
	h := sse.New(sse.Config{
		HeartbeatInterval: -1,
		OnDisconnect:      r.onDisconnect,
		Handler: func(client *sse.Client) {
			defer func() {
				select {
				case r.handlerDone <- time.Now():
				default:
				}
			}()
			unsub := b.Subscribe(client)
			defer unsub()
			r.subscribed <- struct{}{}
			<-client.Context().Done()
		},
	})
	addr, shutdown := serve1759(t, cell, wt, h)
	t.Cleanup(shutdown)
	before := runtime.NumGoroutine()
	c := dialH2c1759(t, addr, 0)
	select {
	case <-r.subscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("the subscriber never subscribed")
	}
	// The first event parks the subscriber's drain in the window wait, the next
	// two fill its buffer, the one after overflows it.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			select {
			case <-stop:
				return
			default:
			}
			b.Publish(sse.Event{Data: payload1759})
			time.Sleep(3 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { close(stop); wg.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for b.ClosedSubscribers() == 0 && b.DroppedEvents() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the Broker never applied its slow-subscriber policy")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if withStore {
		// The default policy has no callback to stamp its answer: the answer is
		// taken to be given when the Broker's counter shows it (up to a few
		// milliseconds late, which the bound's 2 s absorbs).
		r.markClose()
	}
	return c, r, before
}

// TestH2CDropAnswerKeepsStream1759 is the control of the cells above: the same
// shapes with Drop as the answer. The policy ran and its answer applied (the
// callback was seen, the events were counted dropped), and the stream, with a
// client that grants nothing, is NOT ended by it: at WriteTimeout 30 s and -1
// nothing resets it within 1.5 s, and once the client grants a window the stream
// carries data again and ends only with the client's connection.
func TestH2CDropAnswerKeepsStream1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, shape := range []string{"slowclient-drop", "broker-drop"} {
			for _, wt := range []time.Duration{30 * time.Second, -1} {
				t.Run(cell.name+"/"+shape+"/"+wtName1759(wt), func(t *testing.T) {
					var c *h2c1759
					var r *rec1759
					var before int
					var dropped func() uint64
					if shape == "slowclient-drop" {
						addr, rr, shutdown := slowClientServer1759(t, cell, wt, sse.ClientPolicyDrop)
						t.Cleanup(shutdown)
						r = rr
						before = runtime.NumGoroutine()
						c = dialH2c1759(t, addr, 0)
						deadline := time.Now().Add(5 * time.Second)
						for r.slow.Load() < 3 {
							if time.Now().After(deadline) {
								t.Fatal("OnSlowClient never ran")
							}
							time.Sleep(5 * time.Millisecond)
						}
						dropped = func() uint64 { return uint64(r.dropped.Load()) }
					} else {
						var b *sse.Broker
						c, r, before, b = brokerDropCase1759(t, cell, wt)
						dropped = b.DroppedEvents
					}
					if ev, ended := c.await(1500 * time.Millisecond); ended {
						t.Fatalf("a Drop answer ended the stream: %s", ev)
					}
					if dropped() == 0 {
						t.Error("no event was counted dropped: the policy's answer was not applied")
					}
					// The stream is alive: a window now brings the data that was held.
					c.grant(1 << 20)
					deadline := time.Now().Add(5 * time.Second)
					for {
						if _, n, _ := c.counts(); n > 0 {
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("no DATA after the client granted a window: the stream was lost")
						}
						time.Sleep(5 * time.Millisecond)
					}
					select {
					case <-r.disconnected:
						t.Fatal("OnDisconnect ran while the stream was alive")
					default:
					}
					c.close()
					select {
					case <-r.disconnected:
					case <-time.After(5 * time.Second):
						t.Fatal("OnDisconnect did not run after the client left")
					}
					noGoroutineLeft1759(t, before)
				})
			}
		}
	}
}

func brokerDropCase1759(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int, *sse.Broker) {
	t.Helper()
	r := newRec1759()
	b := sse.NewBroker(sse.BrokerConfig{
		SubscriberBuffer: 2,
		OnSlowSubscriber: func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy {
			r.slow.Add(1)
			r.dropped.Add(1)
			return sse.BrokerPolicyDrop
		},
	})
	t.Cleanup(b.Close)
	h := sse.New(sse.Config{
		HeartbeatInterval: -1,
		OnDisconnect:      r.onDisconnect,
		Handler: func(client *sse.Client) {
			unsub := b.Subscribe(client)
			defer unsub()
			r.subscribed <- struct{}{}
			<-client.Context().Done()
		},
	})
	addr, shutdown := serve1759(t, cell, wt, h)
	t.Cleanup(shutdown)
	before := runtime.NumGoroutine()
	c := dialH2c1759(t, addr, 0)
	select {
	case <-r.subscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("the subscriber never subscribed")
	}
	for i := 0; i < 8; i++ {
		b.Publish(sse.Event{Data: payload1759})
		time.Sleep(3 * time.Millisecond)
	}
	deadline := time.Now().Add(5 * time.Second)
	for r.slow.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("OnSlowSubscriber never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return c, r, before, b
}

// TestH2CControls1759: what must NOT change.
//
//   - teardown: a client that reads slowly (it IS reading: it grants window in
//     small steps) keeps its stream when the handler returns with events still
//     queued: every event arrives and the stream ends with END_STREAM, no reset;
//   - Close with no stall: a Close that finds no write in progress ends the
//     stream with END_STREAM after what was sent;
//   - Close before start: a Close in OnConnect answers with the headers and the
//     end of the response, no body, no reset; a ClientPolicyClose answered
//     before the start (OnConnect fills the queue) is not a reset either.
func TestH2CControls1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, wt := range []time.Duration{30 * time.Second, -1} {
			name := cell.name + "/" + wtName1759(wt)
			t.Run(name+"/teardown-flushes-a-slow-reader", func(t *testing.T) {
				r := newRec1759()
				const events = 8
				h := sse.New(sse.Config{
					HeartbeatInterval: -1,
					MaxQueueDepth:     16,
					OnDisconnect:      r.onDisconnect,
					Handler: func(client *sse.Client) {
						for i := 0; i < events; i++ {
							if err := client.Send(sse.Event{Data: payload1759}); err != nil {
								return
							}
						}
						// The drain is parked on the client's window; the handler returns, and
						// the teardown flushes the queue as the client grants.
						time.Sleep(200 * time.Millisecond)
					},
				})
				addr, shutdown := serve1759(t, cell, wt, h)
				t.Cleanup(shutdown)
				c := dialH2c1759(t, addr, 0)
				time.Sleep(500 * time.Millisecond) // the handler has returned, the drain waits
				if ev, ended := c.await(100 * time.Millisecond); ended {
					t.Fatalf("the stream ended before the client read: %s", ev)
				}
				stop := make(chan struct{})
				go func() {
					tk := time.NewTicker(20 * time.Millisecond)
					defer tk.Stop()
					for {
						select {
						case <-stop:
							return
						case <-tk.C:
							c.grant(64)
						}
					}
				}()
				defer close(stop)
				ev, ok := c.await(15 * time.Second)
				if !ok {
					t.Fatal("the stream did not end: a slow reader's stream was lost")
				}
				_, n, _ := c.counts()
				t.Logf("ended: %s after %d DATA bytes", ev, n)
				if ev.kind != "end_stream" {
					t.Errorf("the stream ended with %s, want END_STREAM after the flush", ev)
				}
				// Each event is "data: " + payload + "\n\n".
				if want := events * (len("data: ") + len(payload1759) + 2); n != want {
					t.Errorf("%d DATA bytes before END_STREAM, want %d: every queued event is flushed", n, want)
				}
				if rsts, _, _ := c.counts(); rsts != 0 {
					t.Errorf("%d RST_STREAM frames, want none", rsts)
				}
			})
			t.Run(name+"/close-without-a-stall-ends-gracefully", func(t *testing.T) {
				r := newRec1759()
				h := sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnDisconnect:      r.onDisconnect,
					Handler: func(client *sse.Client) {
						for i := 0; i < 3; i++ {
							if err := client.Send(sse.Event{Data: payload1759}); err != nil {
								return
							}
						}
						r.closeRet <- client.Close()
					},
				})
				addr, shutdown := serve1759(t, cell, wt, h)
				t.Cleanup(shutdown)
				c := dialH2c1759(t, addr, 65535)
				ev, ok := c.await(5 * time.Second)
				if !ok {
					t.Fatal("the stream did not end after Close")
				}
				if ev.kind != "end_stream" {
					t.Errorf("the stream ended with %s, want END_STREAM", ev)
				}
				if _, n, _ := c.counts(); n != 3*(len("data: ")+len(payload1759)+2) {
					t.Errorf("%d DATA bytes, want the 3 events", n)
				}
				if err := <-r.closeRet; err != nil {
					t.Errorf("Close returned %v", err)
				}
			})
			for _, how := range []string{"close-in-onconnect", "policy-close-before-start"} {
				t.Run(name+"/"+how+"-ends-gracefully", func(t *testing.T) {
					r := newRec1759()
					cfg := sse.Config{HeartbeatInterval: -1, OnDisconnect: r.onDisconnect, Handler: func(*sse.Client) {}}
					if how == "close-in-onconnect" {
						cfg.OnConnect = func(_ *celeris.Context, client *sse.Client) error { return client.Close() }
					} else {
						cfg.MaxQueueDepth = 1
						cfg.OnSlowClient = func(*sse.Client, sse.Event) sse.ClientPolicy { return sse.ClientPolicyClose }
						cfg.OnConnect = func(_ *celeris.Context, client *sse.Client) error {
							// Nothing drains the queue before the start: the second event is the
							// slow client, and the answer is Close.
							for i := 0; i < 3; i++ {
								_ = client.Send(sse.Event{Data: payload1759})
							}
							return nil
						}
					}
					addr, shutdown := serve1759(t, cell, wt, sse.New(cfg))
					t.Cleanup(shutdown)
					c := dialH2c1759(t, addr, 65535)
					ev, ok := c.await(5 * time.Second)
					if !ok {
						t.Fatal("the stream did not end")
					}
					if ev.kind != "end_stream" {
						t.Errorf("the stream ended with %s, want END_STREAM (headers and end, nothing reset)", ev)
					}
					if rsts, _, _ := c.counts(); rsts != 0 {
						t.Errorf("%d RST_STREAM frames, want none: a Close before the start is graceful", rsts)
					}
					if how == "close-in-onconnect" {
						if _, n, _ := c.counts(); n != 0 {
							t.Errorf("%d DATA bytes, want none", n)
						}
					}
				})
			}
		}
	}
}

// TestH2CCloseRacesTheJudgeAndThePeer1759: a Close that lands when the stall
// judge (WriteTimeout 1 s) or the client's own RST_STREAM ends the same stream
// sends no second reset and leaves nothing behind. The external-Close shape: a
// blocking Send parks in the window wait, and another goroutine's Close comes
// when the arm says.
//
//   - judge: the Close comes at 1 s, when the judge's verdict is due (the judge
//     waits WriteTimeout from the moment the write began to wait): whichever is
//     first, the stream gets one RST_STREAM, CANCEL if the Close was first and
//     INTERNAL_ERROR if the judge was (the test logs which), the parked Send
//     returns an error, and Close returns nil or, when the judge's reset came
//     first and the Close then found the lock free, the reset's error, as it did
//     before;
//   - peer: the client sends RST_STREAM(CANCEL) the moment it sees the Close
//     start; the server sends at most one RST_STREAM of its own.
func TestH2CCloseRacesTheJudgeAndThePeer1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, arm := range []string{"judge", "peer"} {
			// Both arms pass on main (the judge's own reset, the peer's own reset ends
			// the parked Send there too): they are regression guards for the
			// one-reset rule, not detectors of #1759, and are named so.
			t.Run(cell.name+"/"+arm+"-control-passes-on-main", func(t *testing.T) {
				r := newRec1759()
				closeAfter, wt := 1000*time.Millisecond, time.Second
				if arm == "peer" {
					closeAfter, wt = 500*time.Millisecond, 30*time.Second
				}
				h := sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnDisconnect:      r.onDisconnect,
					Handler: func(client *sse.Client) {
						go func() {
							time.Sleep(closeAfter)
							r.markClose()
							r.closeRet <- client.Close()
						}()
						r.sendRet <- client.Send(sse.Event{Data: payload1759})
					},
				})
				addr, shutdown := serve1759(t, cell, wt, h)
				t.Cleanup(shutdown)
				before := runtime.NumGoroutine()
				c := dialH2c1759(t, addr, 0)
				if arm == "peer" {
					for r.closeAt.Load() == 0 {
						time.Sleep(200 * time.Microsecond)
					}
					c.reset()
				}
				if arm == "judge" {
					ev, ok := c.await(closeAfter + closeBound1759 + 3*time.Second)
					if !ok {
						t.Fatal("the stream did not end")
					}
					t.Logf("the stream ended %v after the Close started: %s", ev.at.Sub(r.closedAt()).Round(time.Millisecond), ev)
				}
				// In the peer arm the client ended the stream itself: the server may send
				// no reset at all (the peer's came first), and what is asserted is below.
				select {
				case err := <-r.closeRet:
					t.Logf("Client.Close returned %v", err)
					// Peer arm: if the peer's reset wakes the Send before the Close's
					// TryLock, the Close finds the lock free and returns the reset's
					// error (context.Canceled), as on main. Where the abort is the cause
					// (every cell of TestH2CCloseAnswerEndsStream1759) nil is strict.
					if err != nil && arm == "peer" && !errors.Is(err, context.Canceled) {
						t.Errorf("Client.Close returned %v, want nil or context.Canceled", err)
					}
				case <-time.After(3 * time.Second):
					t.Error("Client.Close did not return")
				}
				select {
				case err := <-r.sendRet:
					// std: the Flush error is dropped (detachedWriter.flush), so the Send
					// may return nil after the cut; it returned, which is the assertion.
					if err == nil && cell.native() {
						t.Error("the parked Send returned nil, want its error")
					}
				case <-time.After(3 * time.Second):
					t.Error("the parked Send did not return")
				}
				select {
				case <-r.disconnected:
				case <-time.After(5 * time.Second):
					t.Error("OnDisconnect did not run")
				}
				time.Sleep(500 * time.Millisecond) // a second reset would be here
				rsts, _, after := c.counts()
				if rsts > 1 {
					t.Errorf("%d RST_STREAM frames from the server for the stream, want at most 1 (one for the stream)", rsts)
				}
				if arm == "judge" && cell.native() && rsts != 1 {
					t.Errorf("%d RST_STREAM frames, want exactly 1 on the native engines", rsts)
				}
				if after != 0 {
					t.Errorf("%d DATA frames after the end of the stream", after)
				}
				c.close()
				noGoroutineLeft1759(t, before)
			})
		}
	}
}

// TestH2CTeardownKeepsAHeartbeatsEnd1759 (HARD 6): the handler's teardown is not
// a Close answer. A default-like config with a short heartbeat, a client that
// grants no window at first: the heartbeat's write parks for the window holding
// the Client's lock; the handler returns; the teardown's close meets that held
// lock. It must wait for the write (the client then reads, granting a little
// at a time) and the stream must end with END_STREAM after the heartbeat bytes,
// never with RST_STREAM(CANCEL).
//
// Why it fails on a version that aborts in the teardown (reasoned from the
// code, not run): there the teardown's Close takes the contended branch (the
// heartbeat holds c.mu, parked in the window wait: sse.go heartbeat goroutine),
// calls abortWrite, and the stream is reset with CANCEL before the client has
// granted anything, so the client sees RST_STREAM and no END_STREAM.
func TestH2CTeardownKeepsAHeartbeatsEnd1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, wt := range []time.Duration{30 * time.Second, -1} {
			t.Run(cell.name+"/"+wtName1759(wt), func(t *testing.T) {
				r := newRec1759()
				h := sse.New(sse.Config{
					HeartbeatInterval: 50 * time.Millisecond,
					OnDisconnect:      r.onDisconnect,
					Handler: func(client *sse.Client) {
						// Several heartbeats are due; the first parks for the window and
						// holds the lock. The handler returns then.
						time.Sleep(400 * time.Millisecond)
					},
				})
				addr, shutdown := serve1759(t, cell, wt, h)
				t.Cleanup(shutdown)
				before := runtime.NumGoroutine()
				c := dialH2c1759(t, addr, 0)
				time.Sleep(700 * time.Millisecond) // the handler has returned, the heartbeat write is parked
				if ev, ended := c.await(100 * time.Millisecond); ended {
					t.Fatalf("the stream ended before the client read: %s (the teardown aborted a write that a slow reader was about to flush?)", ev)
				}
				stop := make(chan struct{})
				go func() {
					tk := time.NewTicker(20 * time.Millisecond)
					defer tk.Stop()
					for {
						select {
						case <-stop:
							return
						case <-tk.C:
							c.grant(64)
						}
					}
				}()
				defer close(stop)
				ev, ok := c.await(15 * time.Second)
				if !ok {
					t.Fatal("the stream did not end")
				}
				_, n, _ := c.counts()
				t.Logf("ended: %s after %d DATA bytes", ev, n)
				if ev.kind != "end_stream" {
					t.Errorf("the stream ended with %s, want END_STREAM after the flush: the handler's teardown must not abort a write", ev)
				}
				if n == 0 {
					t.Error("no heartbeat bytes arrived before the end")
				}
				if rsts, _, _ := c.counts(); rsts != 0 {
					t.Errorf("%d RST_STREAM frames, want none", rsts)
				}
				select {
				case <-r.disconnected:
				case <-time.After(5 * time.Second):
					t.Error("OnDisconnect did not run")
				}
				c.close()
				noGoroutineLeft1759(t, before)
			})
		}
	}
}
