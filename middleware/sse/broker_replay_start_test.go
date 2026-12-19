package sse

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/internal/testhooks"
)

// TestBrokerReplayWaitsForTheStart: a replay never reaches the connection before
// the stream's status line and headers (celeris#1595 for the Broker's replay). A
// Client that reconnects with a Last-Event-ID is subscribed, from OnConnect, to a
// Broker whose store holds events 1 to 3: Subscribe reads 2 and 3 from the store
// and the subscriber's drain, on its own goroutine, is ready to write them while
// OnConnect still runs, which then waits until something was written or 200 ms
// have passed. The drain must wait for the start: the first call the stream makes
// is the headers, then what OnConnect's Send held, then the replay, in one chunk.
// A replay written as before the start gate (under the lock, past a test of the
// closed state only) is the first call on the stream, and this test fails.
func TestBrokerReplayWaitsForTheStart(t *testing.T) {
	waitFor := func(d time.Duration, cond func() bool) bool {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if cond() {
				return true
			}
		}
		return cond()
	}
	for _, tc := range []struct {
		name string
		send bool   // OnConnect Sends an event before it subscribes
		want string // the stream's calls, in order
	}{
		{"replay only", false, "header|id: 2\ndata: old2\n\nid: 3\ndata: old3|close"},
		{"held Send then replay", true, "header|data: held|id: 2\ndata: old2\n\nid: 3\ndata: old3|close"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(64)})
			defer b.Close()
			for _, d := range []string{"old1", "old2", "old3"} {
				b.Publish(Event{Data: d}) // ids 1 to 3, before anyone is subscribed
			}
			ctx, _ := celeristest.NewContextT(t, "GET", "/events", celeristest.WithHeader("last-event-id", "1"))
			ss := &seqStreamer{}
			testhooks.Stream(ctx).ResponseWriter = ss
			h := New(Config{
				HeartbeatInterval: -1,
				OnConnect: func(_ *celeris.Context, c *Client) error {
					if tc.send {
						if err := c.Send(Event{Data: "held"}); err != nil {
							t.Errorf("Send from OnConnect: %v, want nil (held)", err)
						}
					}
					b.Subscribe(c) // ends with the stream (the drain's AfterFunc)
					// The drain has its replay (Subscribe read it): give it every
					// chance to write it before the headers.
					waitFor(200*time.Millisecond, func() bool { return ss.calls() != "" })
					if got := ss.calls(); got != "" {
						t.Errorf("before the start the stream was written to: %q", got)
					}
					return nil
				},
				Handler: func(*Client) {
					if !waitFor(5*time.Second, func() bool { return strings.Contains(ss.calls(), "data: old3") }) {
						t.Errorf("the replay never reached the stream: %q", ss.calls())
					}
				},
			})
			if err := h(ctx); err != nil {
				t.Fatalf("GET: %v", err)
			}
			if got := ss.calls(); got != tc.want {
				t.Fatalf("calls %q, want %q", got, tc.want)
			}
		})
	}
}

// publishInSinceStore is a store without the paged read whose first Since
// publishes one event to its Broker before it answers empty (so the subscriber's
// catch-up finds that something was recorded during its first read and reads on
// up to the fence), and whose later Since calls fail.
type publishInSinceStore struct {
	ReplayStore
	b     *Broker
	calls atomic.Int32
}

func (s *publishInSinceStore) Since(ctx context.Context, lastID string) ([]Event, error) {
	if s.calls.Add(1) == 1 {
		s.b.Publish(Event{Data: "during the first read"})
		return nil, nil
	}
	return nil, errors.New("store down")
}

// TestBrokerReplayFailedReadBeforeTheStart: a read of the store that fails
// after the first one ends the stream (it is counted, and the client reconnects
// from the last id it received). When that read runs in the subscriber's drain
// before the stream has started (a Client subscribed from OnConnect), the stream
// is the headers and its end, with nothing written before or between them, and
// the Handler does not run.
func TestBrokerReplayFailedReadBeforeTheStart(t *testing.T) {
	st := &publishInSinceStore{ReplayStore: NewRingBuffer(64)}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	st.b = b
	defer b.Close()
	b.Publish(Event{Data: "old1"}) // id 1, the client's Last-Event-ID
	ctx, _ := celeristest.NewContextT(t, "GET", "/events", celeristest.WithHeader("last-event-id", "1"))
	ss := &seqStreamer{}
	testhooks.Stream(ctx).ResponseWriter = ss
	h := New(Config{
		HeartbeatInterval: -1,
		OnConnect: func(_ *celeris.Context, c *Client) error {
			b.Subscribe(c)
			// The catch-up's read up to the fence runs in the drain now, before
			// the start, and fails. The drain counts the error, then cancels the
			// Client's context, then closes it (catchUpFailed), with nothing held
			// across the three: neither the counter nor the ended context says that
			// the Client is closed, and the stream start decides on the closed state
			// only (a Client still starting runs the Handler). Wait for the closed
			// state itself.
			closed := func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.state == clientClosed }
			for end := time.Now().Add(5 * time.Second); (b.ReplayErrors() == 0 || !closed()) && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
			if n := b.ReplayErrors(); n != 1 {
				t.Errorf("ReplayErrors %d before the start, want 1 (the failed read up to the fence)", n)
			}
			return nil
		},
		Handler: func(*Client) { t.Error("Handler ran for a stream whose replay read failed before the start") },
	})
	if err := h(ctx); err != nil {
		t.Fatalf("GET: %v", err)
	}
	if got, want := ss.calls(), "header|close"; got != want {
		t.Fatalf("calls %q, want %q", got, want)
	}
	if n := st.calls.Load(); n != 2 {
		t.Errorf("Since calls %d, want 2 (the first read, then the read up to the fence)", n)
	}
}

// TestBrokerReplayBeforeTheStartIsNotHeld: a replay that is due before the
// stream has started waits for the start; it is not taken into the Client's hold
// (celeris#1595), whose bound (64 MiB; lowered here) would end the stream with
// ErrStreamRefused for a replay larger than it. 200 events of about 100 bytes are
// replayed, against a hold limit of 4 KiB: every one arrives after the headers,
// once and in order, and the Handler runs.
func TestBrokerReplayBeforeTheStartIsNotHeld(t *testing.T) {
	SetHoldLimit(t, 4<<10)
	const n = 200
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(2 * n)})
	defer b.Close()
	pad := strings.Repeat("x", 90)
	for i := 1; i <= n; i++ {
		b.Publish(Event{Data: pad + strconv.Itoa(i)})
	}
	ctx, _ := celeristest.NewContextT(t, "GET", "/events", celeristest.WithHeader("last-event-id", "0"))
	ss := &seqStreamer{}
	testhooks.Stream(ctx).ResponseWriter = ss
	last := "data: " + pad + strconv.Itoa(n)
	var handlerRan atomic.Bool
	h := New(Config{
		HeartbeatInterval: -1,
		OnConnect: func(_ *celeris.Context, c *Client) error {
			b.Subscribe(c)
			time.Sleep(50 * time.Millisecond) // the drain is ready to write the replay
			return nil
		},
		Handler: func(*Client) {
			handlerRan.Store(true)
			for end := time.Now().Add(5 * time.Second); !strings.Contains(ss.calls(), last) && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
		},
	})
	if err := h(ctx); err != nil {
		t.Fatalf("GET: %v", err)
	}
	got := ss.calls()
	if !handlerRan.Load() {
		t.Fatalf("the Handler did not run: the stream ended at its start (calls %.200q)", got)
	}
	if !strings.HasPrefix(got, "header|") {
		t.Fatalf("calls %.200q, want the headers first", got)
	}
	ids := 0
	for _, l := range strings.Split(strings.ReplaceAll(got, "|", "\n"), "\n") {
		if v, ok := strings.CutPrefix(l, "id: "); ok {
			ids++
			if v != strconv.Itoa(ids) {
				t.Fatalf("replayed id %s at position %d, want %d", v, ids, ids)
			}
		}
	}
	if ids != n {
		t.Fatalf("%d events replayed, want %d", ids, n)
	}
}

// TestBrokerReplayFailedFirstReadEndsTheStream: when the store cannot say what
// the client missed (its Since fails with an error other than ErrLastIDUnknown),
// the stream is the headers, the retry line and its end, with nothing more
// written, whether the Client was subscribed from OnConnect (before the start)
// or from the Handler (after it): a fresh start would send it the live events
// past the range it missed, and its reconnect, from the last of them, would skip
// that range for good. The reconnect, from the same Last-Event-ID with the store
// healthy again, gets the missed range and what was published meanwhile, once
// and in order.
func TestBrokerReplayFailedFirstReadEndsTheStream(t *testing.T) {
	for _, where := range []string{"OnConnect", "Handler"} {
		t.Run(where, func(t *testing.T) {
			var down atomic.Bool
			st := &spyStore{ReplayStore: NewRingBuffer(64)}
			st.sinceHook = func(string) ([]Event, error, bool) {
				if down.Load() {
					return nil, errors.New("store down"), true
				}
				return nil, nil, false
			}
			b := NewBroker(BrokerConfig{ReplayStore: st})
			defer b.Close()
			for _, d := range []string{"old1", "old2", "old3"} {
				b.Publish(Event{Data: d}) // ids 1 to 3
			}
			// run serves one GET with Last-Event-ID 1, subscribed where the row
			// says; the Handler waits for until (if set) or for the end of the
			// stream, and lets a Publish land meanwhile.
			run := func(until string) string {
				t.Helper()
				ctx, _ := celeristest.NewContextT(t, "GET", "/events", celeristest.WithHeader("last-event-id", "1"))
				ss := &seqStreamer{}
				testhooks.Stream(ctx).ResponseWriter = ss
				cfg := Config{HeartbeatInterval: -1, RetryInterval: 1000}
				if where == "OnConnect" {
					cfg.OnConnect = func(_ *celeris.Context, c *Client) error {
						b.Subscribe(c) // ends with the stream (the drain's AfterFunc)
						return nil
					}
				}
				cfg.Handler = func(c *Client) {
					if where == "Handler" {
						defer b.Subscribe(c)()
					}
					for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
						if until != "" && strings.Contains(ss.calls(), until) {
							return
						}
						if until == "" && c.Context().Err() != nil {
							return
						}
					}
					t.Errorf("the Handler waited 5 s (for %q, or for the end of the stream): calls %q", until, ss.calls())
				}
				if err := New(cfg)(ctx); err != nil {
					t.Fatalf("GET: %v", err)
				}
				return ss.calls()
			}

			down.Store(true)
			if got, want := run(""), "header|retry: 1000|close"; got != want {
				t.Fatalf("calls %q, want %q: nothing after the retry line when the store fails", got, want)
			}
			if n := b.ReplayErrors(); n != 1 {
				t.Fatalf("ReplayErrors %d, want 1", n)
			}
			if n := b.SubscriberCount(); n != 0 {
				t.Fatalf("%d subscribers after the failed read, want 0", n)
			}
			b.Publish(Event{Data: "live"}) // id 4, while the client is away

			down.Store(false)
			want := "header|retry: 1000|id: 2\ndata: old2\n\nid: 3\ndata: old3\n\nid: 4\ndata: live|close"
			if got := run("data: live"); got != want {
				t.Fatalf("the reconnect: calls %q, want %q (the missed range, then what was published meanwhile)", got, want)
			}
		})
	}
}
