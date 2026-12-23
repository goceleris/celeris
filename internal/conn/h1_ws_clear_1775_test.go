package conn

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#1775: the WebSocket state that UpgradeWebSocket, SetWSErrorHandler,
// SetWSDetachClose and SetWSIdleDeadline install on the connection's H1State is
// removed when the request that called UpgradeWebSocket ends without Detach.
// The Context removes it through the stream's four setter hooks with a nil or
// zero value (Context.releaseUpgrade). This is the layer below the Context
// (internal/conn cannot import the root package): the end-to-end cells are the
// root test TestStaleWSCallbackRig1775 and the engine cells of
// internal/wsstale1775test.

// wsRig1775 drives ProcessH1 with a handler that installs every piece of
// WebSocket state through the stream's hooks, as the Context's methods do.
type wsRig1775 struct {
	state    *H1State
	st       *stream.Stream // the connection's stream, seen from the handler
	calls    int
	got      []byte
	errCalls int
	closed   int
	out      []byte
}

func (r *wsRig1775) handler() stream.Handler {
	return stream.HandlerFunc(func(_ context.Context, s *stream.Stream) error {
		r.st = s
		switch s.Path {
		case "/ws":
			s.OnWSUpgrade(func(b []byte) { r.calls++; r.got = append(r.got, b...) })
			s.OnWSSetError(func(error) { r.errCalls++ })
			s.OnWSSetIdleDeadline(time.Now().Add(time.Hour).UnixNano())
			s.OnWSDetachClose(func() { r.closed++ })
		case "/sse":
			s.OnDetach()
		}
		return nil
	})
}

func newWSRig1775() *wsRig1775 {
	r := &wsRig1775{state: NewH1State()}
	r.state.OnDetach = func() { r.state.Detached.Store(true) }
	return r
}

func (r *wsRig1775) feed(t *testing.T, data string) error {
	t.Helper()
	return ProcessH1(context.Background(), []byte(data), r.state, r.handler(), func(b []byte) { r.out = append(r.out, b...) })
}

// clear1775 is what Context.releaseUpgrade does to the hooks, in its order.
func (r *wsRig1775) clear1775() {
	r.st.OnWSSetError(nil)
	r.st.OnWSSetIdleDeadline(0)
	r.st.OnWSDetachClose(nil)
	r.st.OnWSUpgrade(nil)
}

// installed reports every WebSocket field the handler wrote, by name.
func (r *wsRig1775) installed() map[string]bool {
	s := r.state
	return map[string]bool{
		"WSDataDelivery": s.WSDataDelivery != nil,
		"OnError":        s.OnError != nil,
		"OnDetachClose":  s.OnDetachClose != nil,
		"WSReady":        s.WSReady.Load(),
		"IdleDeadlineNs": s.IdleDeadlineNs.Load() != 0,
		// The engine's, set only in OnDetach: never there without a Detach.
		"RawWriteFn": s.RawWriteFn != nil,
		"PauseRecv":  s.PauseRecv != nil,
		"ResumeRecv": s.ResumeRecv != nil,
	}
}

// Each setter, given nil or zero, removes what it set; OnWSDetachClose(nil) also
// takes WSReady down. On main it fails: WSReady stays set.
func TestWSSetterHooksNilClearEveryWebSocketField1775(t *testing.T) {
	r := newWSRig1775()
	if err := r.feed(t, "GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	// The handler installed all of it (the control of the test: the fields
	// below really were set).
	for _, k := range []string{"WSDataDelivery", "OnError", "OnDetachClose", "WSReady", "IdleDeadlineNs"} {
		if !r.installed()[k] {
			t.Fatalf("before the clear: %s is not installed: the rig does not install what the test says it does", k)
		}
	}
	r.clear1775()
	for k, set := range r.installed() {
		if set {
			t.Errorf("after the clear: %s is still set", k)
		}
	}
}

// After the clear, a later request that detaches without a WebSocket sink gets
// the close verdict, and nothing reaches the earlier request's callbacks. A
// guard of the H1State layer only: it passes on main too, whose OnWSUpgrade
// already stores a nil delivery.
func TestStaleWSCallbackClearedConn1775(t *testing.T) {
	r := newWSRig1775()
	if err := r.feed(t, "GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	r.clear1775()
	if err := r.feed(t, "GET /sse HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 2: %v", err)
	}
	if !r.state.Detached.Load() {
		t.Fatal("request 2 did not detach: the rig is wrong")
	}
	err := r.feed(t, "POSTDETACH-BYTES\r\n\r\n")
	if !errors.Is(err, errConnectionClose) {
		t.Errorf("bytes after a detach with no WebSocket sink: ProcessH1 returned %v, want the connection-close verdict", err)
	}
	if r.calls != 0 || len(r.got) != 0 {
		t.Errorf("the earlier request's delivery callback was called %d time(s) with %q", r.calls, r.got)
	}
}

// The H1State layer of a live WebSocket: once detached, the bytes reach the sink
// and the state the hooks set stays. It does not exercise the clear (that a
// detached request is not cleared is the root test
// TestLiveWebSocketNotCleared1775); it passes on main too.
func TestDetachedWebSocketBytesReachSink1775(t *testing.T) {
	r := newWSRig1775()
	if err := r.feed(t, "GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	r.state.Detached.Store(true) // Detach, as the engine's OnDetach does
	const post = "\x81\x03abc"
	if err := r.feed(t, post); err != nil {
		t.Fatalf("bytes of a live WebSocket: %v", err)
	}
	if string(r.got) != post || r.calls != 1 {
		t.Errorf("the live WebSocket's sink got %d call(s), %q; want 1, %q", r.calls, r.got, post)
	}
	for _, k := range []string{"WSDataDelivery", "OnError", "OnDetachClose", "WSReady", "IdleDeadlineNs"} {
		if !r.installed()[k] {
			t.Errorf("a live WebSocket lost %s", k)
		}
	}
}
