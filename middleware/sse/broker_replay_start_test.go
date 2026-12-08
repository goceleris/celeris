package sse

import (
	"strings"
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
