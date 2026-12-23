package celeris

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/conn"
)

// celeris#1775: a handler that calls UpgradeWebSocket and returns without
// Detach used to leave the delivery callback (and the rest of the WebSocket
// state) on the connection's H1State. A later request on the same keep-alive
// connection that detached without a WebSocket sink (an SSE handler) had its
// client's bytes delivered to the stale callback instead of getting the close
// verdict. The engine-free rig: conn.ProcessH1 with an in-process H1State, no
// socket (the engine cells are in internal/wsstale1775test); runs on every
// platform.

// rig1775 is one in-process connection.
type rig1775 struct {
	state *conn.H1State
	srv   *Server
	out   []byte

	mu     sync.Mutex
	got    []byte
	calls  int
	errs   int
	closes int
}

func (r *rig1775) deliver(b []byte) {
	r.mu.Lock()
	r.got = append(r.got, b...)
	r.calls++
	r.mu.Unlock()
}

func (r *rig1775) snapshot() (calls int, got []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, append([]byte(nil), r.got...)
}

// install makes all four calls a WebSocket handler can make. The websocket
// middleware makes UpgradeWebSocket and SetWSErrorHandler before Detach and the
// two others after it.
func (r *rig1775) install(c *Context) bool {
	if !c.UpgradeWebSocket(r.deliver) {
		return false
	}
	c.SetWSErrorHandler(func(error) { r.mu.Lock(); r.errs++; r.mu.Unlock() })
	c.SetWSIdleDeadline(time.Now().Add(time.Hour).UnixNano())
	c.SetWSDetachClose(func() { r.mu.Lock(); r.closes++; r.mu.Unlock() })
	return true
}

// newRig1775 registers /sse (an SSE-style handler that detaches); the caller
// registers /ws, the handler under test.
func newRig1775(t *testing.T) *rig1775 {
	t.Helper()
	r := &rig1775{}
	r.srv = New(Config{})
	r.srv.GET("/sse", func(c *Context) error {
		_ = c.Detach()
		return nil
	})
	r.state = conn.NewH1State()
	r.state.OnDetach = func() { r.state.Detached.Store(true) }
	return r
}

func (r *rig1775) feed(data string) error {
	adapter := &routerAdapter{server: r.srv}
	return conn.ProcessH1(context.Background(), []byte(data), r.state, adapter, func(b []byte) { r.out = append(r.out, b...) })
}

// wsFields names every piece of per-request WebSocket state on the H1State
// that is set, from what the four calls installed.
func wsFields1775(s *conn.H1State) []string {
	var set []string
	add := func(name string, on bool) {
		if on {
			set = append(set, name)
		}
	}
	add("WSDataDelivery", s.WSDataDelivery != nil)
	add("OnError", s.OnError != nil)
	add("OnDetachClose", s.OnDetachClose != nil)
	add("WSReady", s.WSReady.Load())
	add("IdleDeadlineNs", s.IdleDeadlineNs.Load() != 0)
	add("RawWriteFn", s.RawWriteFn != nil)
	add("PauseRecv", s.PauseRecv != nil)
	add("ResumeRecv", s.ResumeRecv != nil)
	return set
}

const post1775 = "POSTDETACH-BYTES\r\n\r\n"

// TestStaleWSCallbackRig1775: after the fix the earlier callback is never
// called, every WebSocket field is cleared, and the detached request without a
// WebSocket sink gets the control's outcome: the close verdict from ProcessH1
// and nothing written.
func TestStaleWSCallbackRig1775(t *testing.T) {
	rows := []struct {
		name string
		h    func(r *rig1775) HandlerFunc
	}{
		{"string-200", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				if !r.install(c) {
					return c.String(501, "no WS")
				}
				return c.String(200, "first")
			}
		}},
		{"empty-return", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return nil
			}
		}},
		{"blob", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return c.Blob(200, "text/plain", []byte("blob"))
			}
		}},
		{"nocontent", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return c.NoContent(204)
			}
		}},
		{"respond", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return c.Respond(200, "respond")
			}
		}},
		{"error-return", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return errors.New("error after upgrade")
			}
		}},
		{"panic", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				panic("panic after upgrade")
			}
		}},
		{"upgrade-only", func(r *rig1775) HandlerFunc {
			// Only UpgradeWebSocket, none of the SetWS* calls.
			return func(c *Context) error {
				c.UpgradeWebSocket(r.deliver)
				return c.String(200, "first")
			}
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			r := newRig1775(t)
			r.srv.GET("/ws", row.h(r))
			if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatalf("request 1: %v", err)
			}
			if !strings.HasPrefix(string(r.out), "HTTP/1.1 ") || strings.HasPrefix(string(r.out), "HTTP/1.1 101") {
				t.Errorf("request 1 did not get an ordinary HTTP answer: %q", r.out)
			}
			if set := wsFields1775(r.state); len(set) != 0 {
				t.Errorf("WebSocket state left on the connection after the request ended without Detach: %v", set)
			}
			r.out = nil
			if err := r.feed("GET /sse HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatalf("request 2: %v", err)
			}
			if !r.state.Detached.Load() {
				t.Fatal("request 2 did not detach: the rig is wrong")
			}
			r.out = nil
			err := r.feed(post1775)
			if err == nil || !strings.Contains(err.Error(), "connection close") {
				t.Errorf("the bytes after the detach: ProcessH1 returned %v, want the connection-close verdict", err)
			}
			if calls, got := r.snapshot(); calls != 0 {
				t.Errorf("the stale delivery callback was called %d time(s) with %q, want 0", calls, got)
			}
			if len(r.out) != 0 {
				t.Errorf("the server wrote %q on the detached connection, want nothing", r.out)
			}
		})
	}
}

// The control: request 2 alone on a fresh connection (no request 1). Unchanged
// by the fix.
func TestStaleWSCallbackRigControl1775(t *testing.T) {
	r := newRig1775(t)
	if err := r.feed("GET /sse HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 2: %v", err)
	}
	r.out = nil
	err := r.feed(post1775)
	if err == nil || !strings.Contains(err.Error(), "connection close") {
		t.Errorf("control: ProcessH1 returned %v, want the connection-close verdict", err)
	}
	if calls, _ := r.snapshot(); calls != 0 || len(r.out) != 0 {
		t.Errorf("control: callback calls %d, bytes written %q; want 0 and nothing", calls, r.out)
	}
}

// A request that did not upgrade is unchanged from main: the clear does not
// run for it, so the state a non-WebSocket middleware set on the connection
// stays (the three SetWS calls on a request that never upgraded, then returns).
// The requests are one that keeps the Context plain and one that marks it
// extended (c.Set), so that a clear tied to either is seen. Not a statement that
// this is right: it is a related open case, outside celeris#1775 (a request that
// installs this state and never detaches leaves it on the connection too).
func TestNonUpgradedRequestKeepsConnState1775(t *testing.T) {
	for _, row := range []struct {
		name     string
		extended bool
	}{{"plain", false}, {"extended", true}} {
		t.Run(row.name, func(t *testing.T) {
			r := newRig1775(t)
			r.srv.GET("/ws", func(c *Context) error {
				if row.extended {
					c.Set("k", "v")
				}
				c.SetWSErrorHandler(func(error) {})
				c.SetWSIdleDeadline(time.Now().Add(time.Hour).UnixNano())
				c.SetWSDetachClose(func() {})
				return c.String(200, "plain")
			})
			if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatalf("request 1: %v", err)
			}
			got := strings.Join(wsFields1775(r.state), " ")
			if want := "OnError OnDetachClose WSReady IdleDeadlineNs"; got != want {
				t.Errorf("a request that did not upgrade: fields set after it %q, want %q (unchanged from main: the clear does not run)", got, want)
			}
		})
	}
}

// UpgradeWebSocket(nil) keeps main's behaviour: it sets the delivery to nil and
// touches nothing else, mid-request. It passes on main.
func TestUpgradeWebSocketNilTouchesOnlyDelivery1775(t *testing.T) {
	r := newRig1775(t)
	var inside string
	var ok bool
	r.srv.GET("/ws", func(c *Context) error {
		if !r.install(c) {
			return c.String(501, "no WS")
		}
		ok = c.UpgradeWebSocket(nil)
		inside = strings.Join(wsFields1775(r.state), " ")
		return c.String(200, "first")
	})
	if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	if !ok {
		t.Error("UpgradeWebSocket(nil) returned false, want true")
	}
	if want := "OnError OnDetachClose WSReady IdleDeadlineNs"; inside != want {
		t.Errorf("state right after UpgradeWebSocket(nil): %q, want %q (only the delivery removed)", inside, want)
	}
}

// The clear covers a handler installed by an earlier request on the same
// connection: request 1 sets it without upgrading, request 2 upgrades and does
// not Detach. Fails on main.
func TestUpgradeWithoutDetachClearsEarlierHandler1775(t *testing.T) {
	r := newRig1775(t)
	r.srv.GET("/first", func(c *Context) error {
		c.SetWSErrorHandler(func(error) {})
		return c.String(200, "first")
	})
	r.srv.GET("/up", func(c *Context) error {
		c.UpgradeWebSocket(r.deliver)
		return c.String(200, "up")
	})
	if err := r.feed("GET /first HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	if got := strings.Join(wsFields1775(r.state), " "); got != "OnError" {
		t.Fatalf("state after request 1: %q, want OnError", got)
	}
	if err := r.feed("GET /up HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 2: %v", err)
	}
	if set := wsFields1775(r.state); len(set) != 0 {
		t.Errorf("WebSocket state after the upgraded request that did not Detach: %v, want none", set)
	}
}

// Two requests in a row on one connection upgrade and do not Detach: each one
// is cleared at its end (the Context is reused, so the second must register the
// clear again). Fails on main.
func TestStaleUpgradeTwiceOnOneConn1775(t *testing.T) {
	r := newRig1775(t)
	r.srv.GET("/ws", func(c *Context) error {
		r.install(c)
		return c.String(200, "first")
	})
	for n := 1; n <= 2; n++ {
		if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatalf("request %d: %v", n, err)
		}
		if set := wsFields1775(r.state); len(set) != 0 {
			t.Errorf("after request %d: WebSocket state left: %v", n, set)
		}
	}
}

// A live WebSocket (upgraded and detached) is not touched when its Context is
// released: the state stays, and the bytes reach the sink.
func TestLiveWebSocketNotCleared1775(t *testing.T) {
	released := make(chan struct{})
	var once sync.Once
	r := newRig1775(t)
	r.srv.GET("/ws", func(c *Context) error {
		r.install(c)
		done := c.Detach()
		c.OnRelease(func() { once.Do(func() { close(released) }) })
		go done() // the goroutine of a detached handler ends: the Context is released
		return nil
	})
	if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the detached Context was not released")
	}
	time.Sleep(100 * time.Millisecond) // reset runs the clear, if it were made, after the hooks
	set := strings.Join(wsFields1775(r.state), " ")
	if want := "WSDataDelivery OnError OnDetachClose WSReady IdleDeadlineNs"; set != want {
		t.Errorf("live WebSocket state after its Context was released: %q, want %q", set, want)
	}
	if err := r.feed("\x81\x03abc"); err != nil {
		t.Fatalf("bytes of a live WebSocket: %v", err)
	}
	if calls, got := r.snapshot(); calls != 1 || string(got) != "\x81\x03abc" {
		t.Errorf("the live sink got %d call(s), %q; want 1, the frame", calls, got)
	}
}

// The second, legitimate upgrade after a stale one: request 1 upgrades and
// returns without Detach (callback A, cleared at its end); request 2 on the
// same connection upgrades with callback B AND detaches. B receives the bytes,
// A never does.
func TestSecondUpgradeAfterStaleOneDelivers1775(t *testing.T) {
	r := newRig1775(t)
	var mu sync.Mutex
	var gotA, gotB []byte
	callsA, callsB := 0, 0
	released := make(chan struct{})
	var once sync.Once
	r.srv.GET("/stale", func(c *Context) error {
		if !c.UpgradeWebSocket(func(b []byte) { mu.Lock(); gotA = append(gotA, b...); callsA++; mu.Unlock() }) {
			return c.String(501, "no WS")
		}
		c.SetWSErrorHandler(func(error) {})
		return c.String(200, "first")
	})
	r.srv.GET("/live", func(c *Context) error {
		if !c.UpgradeWebSocket(func(b []byte) { mu.Lock(); gotB = append(gotB, b...); callsB++; mu.Unlock() }) {
			return c.String(501, "no WS")
		}
		c.SetWSErrorHandler(func(error) {})
		c.SetWSIdleDeadline(time.Now().Add(time.Hour).UnixNano())
		c.SetWSDetachClose(func() {})
		done := c.Detach()
		c.OnRelease(func() { once.Do(func() { close(released) }) })
		go done()
		return nil
	})
	if err := r.feed("GET /stale HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	if set := wsFields1775(r.state); len(set) != 0 {
		t.Fatalf("state left after the stale request: %v", set)
	}
	if err := r.feed("GET /live HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 2: %v", err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the detached Context was not released")
	}
	time.Sleep(100 * time.Millisecond)
	if err := r.feed("\x81\x03abc"); err != nil {
		t.Fatalf("bytes of the live WebSocket: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if callsB != 1 || string(gotB) != "\x81\x03abc" {
		t.Errorf("the second upgrade's callback got %d call(s), %q; want 1, the frame", callsB, gotB)
	}
	if callsA != 0 {
		t.Errorf("the stale callback was called %d time(s), want 0", callsA)
	}
	if set := strings.Join(wsFields1775(r.state), " "); set != "WSDataDelivery OnError OnDetachClose WSReady IdleDeadlineNs" {
		t.Errorf("live WebSocket state: %q", set)
	}
}

// Hijack after UpgradeWebSocket, no Detach: the connection is the caller's.
// ProcessH1 returns ErrHijacked (the engine stops reading the socket and drops
// the connection's H1State), so the delivery function never receives data: the
// caller reads the socket itself. The clear does not run for it (c.hijacked):
// the state is still on the dropped H1State. It passes on main.
func TestHijackAfterUpgradeNeverDelivers1775(t *testing.T) {
	r := newRig1775(t)
	cli, srvSide := net.Pipe()
	defer func() { _ = cli.Close() }()
	defer func() { _ = srvSide.Close() }()
	r.state.HijackFn = func() (net.Conn, error) { return srvSide, nil }
	r.srv.GET("/ws", func(c *Context) error {
		if !r.install(c) {
			return c.String(501, "no WS")
		}
		nc, err := c.Hijack()
		if err != nil {
			return err
		}
		_ = nc
		return nil
	})
	err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n")
	if !errors.Is(err, conn.ErrHijacked) {
		t.Fatalf("ProcessH1 returned %v, want ErrHijacked", err)
	}
	if calls, got := r.snapshot(); calls != 0 {
		t.Errorf("the delivery function was called %d time(s) with %q on a hijacked connection", calls, got)
	}
	if len(r.out) != 0 {
		t.Errorf("an HTTP answer was written on a hijacked connection: %q", r.out)
	}
	if got, want := strings.Join(wsFields1775(r.state), " "), "WSDataDelivery OnError OnDetachClose WSReady IdleDeadlineNs"; got != want {
		t.Errorf("state on a hijacked connection: %q, want %q (not cleared)", got, want)
	}
}
