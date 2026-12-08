package sse

import (
	"strings"
	"sync"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/testhooks"
)

// seqStreamer records the calls a stream makes, in order, so a test sees
// whether anything was written before the headers (celeris#1595).
type seqStreamer struct {
	mu  sync.Mutex
	seq []string
}

func (s *seqStreamer) add(v string) {
	s.mu.Lock()
	s.seq = append(s.seq, v)
	s.mu.Unlock()
}

func (s *seqStreamer) WriteResponse(_ *stream.Stream, status int, _ [][2]string, _ []byte) error {
	s.add("response")
	return nil
}

func (s *seqStreamer) WriteHeader(_ *stream.Stream, status int, headers [][2]string) error {
	s.add("header")
	return nil
}

func (s *seqStreamer) Write(_ *stream.Stream, data []byte) error {
	s.add(strings.TrimRight(string(data), "\n"))
	return nil
}

func (s *seqStreamer) Flush(_ *stream.Stream) error { return nil }

func (s *seqStreamer) Close(_ *stream.Stream) error {
	s.add("close")
	return nil
}

func (s *seqStreamer) calls() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.seq, "|")
}

// TestStartHoldsWritesBeforeHeaders1595: what OnConnect gives the Client (a
// Send, a SendComment, a WritePreparedEvent) is written after the headers, in
// that order, and before the Handler's own; a Client closed in OnConnect gets
// the headers and the end of the response, and its Handler does not run; a
// HEAD request gets the headers and no body. The engine-level rows are in
// sse_start_1595_linux_test.go.
func TestStartHoldsWritesBeforeHeaders1595(t *testing.T) {
	run := func(t *testing.T, method string, onConnect func(*Client) error, handler func(*Client)) string {
		t.Helper()
		ctx, _ := celeristest.NewContextT(t, method, "/events")
		ss := &seqStreamer{}
		testhooks.Stream(ctx).ResponseWriter = ss
		h := New(Config{
			HeartbeatInterval: -1,
			OnConnect:         func(_ *celeris.Context, c *Client) error { return onConnect(c) },
			Handler:           handler,
		})
		if err := h(ctx); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return ss.calls()
	}
	early := func(c *Client) error {
		for _, err := range []error{
			c.Send(Event{Data: "a"}),
			c.SendComment("b"),
			c.WritePreparedEvent(NewPreparedEvent(Event{Data: "c"})),
		} {
			if err != nil {
				t.Errorf("a write from OnConnect: %v, want nil (held)", err)
			}
		}
		return nil
	}

	t.Run("GET", func(t *testing.T) {
		got := run(t, "GET", early, func(c *Client) { _ = c.Send(Event{Data: "d"}) })
		// What was held goes out in one write, in the order given (the hold is
		// one buffer); the Handler's Send is its own.
		if want := "header|data: a\n\n: b\n\ndata: c|data: d|close"; got != want {
			t.Fatalf("calls %q, want %q", got, want)
		}
	})
	t.Run("closed in OnConnect", func(t *testing.T) {
		got := run(t, "GET", func(c *Client) error { _ = early(c); return c.Close() },
			func(*Client) { t.Error("Handler ran for a Client closed in OnConnect") })
		if want := "header|close"; got != want {
			t.Fatalf("calls %q, want %q", got, want)
		}
	})
	t.Run("HEAD", func(t *testing.T) {
		got := run(t, "HEAD", early, func(*Client) { t.Error("Handler ran for HEAD") })
		if want := "header|close"; got != want {
			t.Fatalf("calls %q, want %q", got, want)
		}
	})
}
