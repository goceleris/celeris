package celeris

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#886: the adaptive learner times a handler's run to find handlers that
// block. An HTTP/2 stream on the worker pool because its connection is over the
// outbound budget blocks in its response write until the peer grants window
// (celeris#893), and that wait is the client's pace, not the handler's: a
// client that reads late must not move a route to async dispatch.
//
// These tests drive the real router adapter through the in-memory HTTP/2
// engine (conn.ProcessH2), so they run on every platform.

// served886 tells when the router adapter has returned from a request, which is
// after the learner has classified the run.
type served886 struct {
	*routerAdapter
	served chan uint32
}

func (h *served886) HandleStream(ctx context.Context, s *stream.Stream) error {
	id := s.ID
	err := h.routerAdapter.HandleStream(ctx, s)
	h.served <- id
	return err
}

// run886 is what the handler under test saw of its own run.
type run886 struct {
	onPool bool
	wrote  time.Duration // how long its response write took
	err    error
}

const (
	hold886 = 50 * time.Millisecond // how long the client waits before it grants window, resets or closes
	body886 = 100_000
)

// ending886 is how the handler's wait for window ends. In all but the first the
// client never sends a WINDOW_UPDATE, for the stream or for the connection.
type ending886 int

const (
	granted886     ending886 = iota // the client grants the window after hold886
	timedOut886                     // the client does nothing: the server's WriteTimeout resets the stream
	clientReset886                  // the client sends RST_STREAM after hold886
	connClosed886                   // the connection closes after hold886
)

// windowRun886 opens a connection whose client sets its stream window to 0
// (SETTINGS_INITIAL_WINDOW_SIZE), fills the connection's outbound budget with
// one response, then asks for path, whose handler sleeps own and writes body886
// bytes: through Context.Blob, or, with streamed, through a StreamWriter. The
// write waits for window until end. It returns once the run has been
// classified, having checked that the run went as end says.
func windowRun886(t *testing.T, path string, streamed bool, own, writeTimeout time.Duration, end ending886) (*router, run886) {
	t.Helper()
	entered := make(chan struct{}, 1)
	ran := make(chan run886, 1)
	payload := make([]byte, body886)
	handler := func(c *Context) error {
		r := run886{onPool: c.stream.RunsOnPool()}
		time.Sleep(own)
		entered <- struct{}{}
		start := time.Now()
		if streamed {
			sw := c.StreamWriter()
			if r.err = sw.WriteHeader(200, [][2]string{{"content-type", "application/octet-stream"}}); r.err == nil {
				_, r.err = sw.Write(payload)
			}
			if r.err == nil {
				r.err = sw.Close()
			}
		} else {
			r.err = c.Blob(200, "application/octet-stream", payload)
		}
		r.wrote = time.Since(start)
		ran <- r
		return nil
	}
	s := New(Config{AsyncHandlers: true})
	s.GET("/fill", func(c *Context) error {
		return c.Blob(200, "application/octet-stream", make([]byte, stream.OutboundBudget))
	}).Sync()
	s.GET("/dl", handler) // inherits the async default: adaptive
	s.NotFound(handler)   // so the unmatched chain is adaptive too

	ra := &routerAdapter{server: s}
	ra.buildUnmatchedChains()
	h := &served886{routerAdapter: ra, served: make(chan uint32, 4)}
	var mu sync.Mutex
	var wire bytes.Buffer // what the server sent
	write := func(b []byte) { mu.Lock(); wire.Write(b); mu.Unlock() }
	st := conn.NewH2State(h, conn.H2Config{WriteTimeout: writeTimeout}, write, nil)
	t.Cleanup(func() { conn.CloseH2(st) })
	send := func(in []byte) {
		t.Helper()
		if err := conn.ProcessH2(context.Background(), in, st, h, write, conn.H2Config{}); err != nil {
			t.Fatal(err)
		}
		st.DrainWriteQueue(write)
	}
	get := func(id uint32, p string) {
		t.Helper()
		send(lateFrames(t, func(fr *http2.Framer, enc *hpack.Encoder, hb *bytes.Buffer) {
			for _, hf := range []hpack.HeaderField{{Name: ":method", Value: "GET"}, {Name: ":scheme", Value: "http"}, {Name: ":authority", Value: "x"}, {Name: ":path", Value: p}} {
				_ = enc.WriteField(hf)
			}
			_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
		}))
	}
	served := func(id uint32) {
		t.Helper()
		select {
		case got := <-h.served:
			if got != id {
				t.Fatalf("stream %d was served, want stream %d", got, id)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("stream %d was not served", id)
		}
	}

	send(append([]byte(http2.ClientPreface), lateFrames(t, func(fr *http2.Framer, _ *hpack.Encoder, _ *bytes.Buffer) {
		_ = fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 0})
	})...))
	get(1, "/fill") // runs inline; all of its body waits for window: the budget is full
	served(1)
	get(3, path) // within the budget no longer: runs on the worker pool
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler under test did not start")
	}
	if end != timedOut886 {
		time.Sleep(hold886)
	}
	switch end {
	case granted886:
		send(lateFrames(t, func(fr *http2.Framer, _ *hpack.Encoder, _ *bytes.Buffer) {
			_ = fr.WriteWindowUpdate(3, 2*body886)
			_ = fr.WriteWindowUpdate(0, 2*body886)
		}))
	case clientReset886:
		send(lateFrames(t, func(fr *http2.Framer, _ *hpack.Encoder, _ *bytes.Buffer) {
			_ = fr.WriteRSTStream(3, http2.ErrCodeCancel)
		}))
	case connClosed886:
		conn.CloseH2(st)
	}
	var r run886
	select {
	case r = <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler under test did not return: its write is still waiting")
	}
	served(3)
	st.DrainWriteQueue(write)
	if !r.onPool {
		t.Fatal("the handler ran on the event loop, not on the worker pool: the test did not set up a write that waits")
	}
	if r.wrote < hold886/2 {
		t.Fatalf("the write took %v: it did not wait for the window", r.wrote)
	}
	mu.Lock()
	sent := append([]byte(nil), wire.Bytes()...)
	mu.Unlock()
	data, reset := 0, false
	for _, f := range lateParse(t, sent) {
		if f.stream != 3 {
			continue
		}
		data += len(f.data)
		reset = reset || f.typ == http2.FrameRSTStream
	}
	switch end {
	case granted886:
		if r.err != nil || data != body886 {
			t.Fatalf("the write returned %v and %d of %d body bytes were sent, want all of them", r.err, data, body886)
		}
		return s.router, r
	case timedOut886:
		if !errors.Is(r.err, os.ErrDeadlineExceeded) || !reset {
			t.Fatalf("the write returned %v, RST_STREAM sent %v; want the WriteTimeout reset", r.err, reset)
		}
	default:
		// A whole response whose stream the client gave up returns nil, a
		// StreamWriter's Write the stream's context error.
		if streamed && r.err == nil {
			t.Fatal("the StreamWriter's write returned nil on a stream that is gone")
		}
	}
	if data != 0 {
		t.Fatalf("%d body bytes were sent to a client that granted no window", data)
	}
	return s.router, r
}

// TestWindowWaitDoesNotPromote886: a handler that does no blocking work of its
// own and whose response write waits 50 ms for the client's window is not
// promoted: not an adaptive route, not the unmatched chain, whether it writes
// the response whole or through a StreamWriter, with a WriteTimeout and
// without one.
func TestWindowWaitDoesNotPromote886(t *testing.T) {
	for _, tc := range []struct {
		name         string
		path, key    string
		streamed     bool
		writeTimeout time.Duration
	}{
		{"route/whole", "/dl", "/dl", false, 5 * time.Second},
		{"route/streamwriter", "/dl", "/dl", true, 5 * time.Second},
		{"route/whole/no-write-timeout", "/dl", "/dl", false, 0},
		{"route/streamwriter/no-write-timeout", "/dl", "/dl", true, 0},
		{"unmatched/whole", "/nope", unmatchedAdaptiveKey, false, 5 * time.Second},
		{"unmatched/streamwriter", "/nope", unmatchedAdaptiveKey, true, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The handler's own time is held against 2 ms, which a loaded runner
			// can spend on scheduling alone: only a promotion on every attempt
			// fails.
			for attempt := 1; ; attempt++ {
				rt, r := windowRun886(t, tc.path, tc.streamed, 0, tc.writeTimeout, granted886)
				if !rt.isPromoted(tc.key) {
					if rt.routeAsync("GET", tc.path) {
						t.Errorf("routeAsync(GET %s) = true, want false", tc.path)
					}
					return
				}
				if attempt == 5 {
					t.Fatalf("promoted on each of %d attempts: the %v the write waited for the client's window counted as the handler's own time", attempt, r.wrote)
				}
				t.Logf("attempt %d: promoted (write waited %v); retrying", attempt, r.wrote)
			}
		})
	}
}

// TestNeverGrantingClientDoesNotPromote886: a client can withhold window on
// purpose. It sets its stream window to 0 and never sends a WINDOW_UPDATE, so
// the write ends only when the server's WriteTimeout resets the stream, or when
// the client resets it or its connection closes, which is all that ends it
// without a WriteTimeout. None of these promotes the route, or the unmatched
// chain.
func TestNeverGrantingClientDoesNotPromote886(t *testing.T) {
	const short, long = 300 * time.Millisecond, 5 * time.Second
	for _, tc := range []struct {
		name         string
		path, key    string
		streamed     bool
		writeTimeout time.Duration
		end          ending886
	}{
		{"write-timeout/route/whole", "/dl", "/dl", false, short, timedOut886},
		{"write-timeout/route/streamwriter", "/dl", "/dl", true, short, timedOut886},
		{"write-timeout/unmatched/whole", "/nope", unmatchedAdaptiveKey, false, short, timedOut886},
		{"client-reset/route/whole", "/dl", "/dl", false, long, clientReset886},
		{"client-reset/route/streamwriter", "/dl", "/dl", true, long, clientReset886},
		{"client-reset/unmatched/whole", "/nope", unmatchedAdaptiveKey, false, long, clientReset886},
		{"client-reset/route/whole/no-write-timeout", "/dl", "/dl", false, 0, clientReset886},
		{"client-reset/route/streamwriter/no-write-timeout", "/dl", "/dl", true, 0, clientReset886},
		{"conn-close/route/whole/no-write-timeout", "/dl", "/dl", false, 0, connClosed886},
		{"conn-close/route/streamwriter/no-write-timeout", "/dl", "/dl", true, 0, connClosed886},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Retried as in TestWindowWaitDoesNotPromote886.
			for attempt := 1; ; attempt++ {
				rt, r := windowRun886(t, tc.path, tc.streamed, 0, tc.writeTimeout, tc.end)
				if !rt.isPromoted(tc.key) {
					if rt.routeAsync("GET", tc.path) {
						t.Errorf("routeAsync(GET %s) = true, want false", tc.path)
					}
					return
				}
				if attempt == 5 {
					t.Fatalf("promoted on each of %d attempts: the %v the write waited for window that never came counted as the handler's own time", attempt, r.wrote)
				}
				t.Logf("attempt %d: promoted (write waited %v); retrying", attempt, r.wrote)
			}
		})
	}
}

// TestOwnBlockingStillPromotesWithWindowWait886: only the wait for window is
// left out. A handler that blocks 20 ms on its own, and then waits for window,
// is promoted on that run (20 ms: over unmatchedImmediateThreshold too).
func TestOwnBlockingStillPromotesWithWindowWait886(t *testing.T) {
	for _, tc := range []struct {
		name      string
		path, key string
		streamed  bool
	}{
		{"route/whole", "/dl", "/dl", false},
		{"route/streamwriter", "/dl", "/dl", true},
		{"unmatched/whole", "/nope", unmatchedAdaptiveKey, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, _ := windowRun886(t, tc.path, tc.streamed, 20*time.Millisecond, 5*time.Second, granted886)
			if !rt.isPromoted(tc.key) {
				t.Error("not promoted after a run that blocked 20 ms on its own")
			}
		})
	}
}
