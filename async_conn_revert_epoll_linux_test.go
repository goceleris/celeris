//go:build linux

package celeris

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// onEpollDispatchGoroutine reports whether the calling handler runs on an
// epoll connection's dispatch goroutine (a promoted connection) and not inline
// on the event loop. It reads the handler's own call stack: serveAsync is the
// frame every promoted connection's handler runs under. A test-only
// observation that changes nothing in the engine; the positive control in the
// test (the requests of the promoted phase must read true) fails loudly if the
// frame is ever renamed.
func onEpollDispatchGoroutine() bool {
	pcs := make([]uintptr, 128)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "epoll.(*Loop).serveAsync") {
			return true
		}
		if !more {
			return false
		}
	}
}

// revertKeepAlive sends one keep-alive GET to path on c and reads the whole
// response (the body is read to its Content-Length).
func revertKeepAlive(c net.Conn, br *bufio.Reader, path string) error {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path); err != nil {
		return err
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// TestEpollPromotedConnRevertsToInline is the epoll twin of the io_uring conn
// revert (celeris#364, PR #380): a conn that the route's promotion sent to its
// dispatch goroutine goes back to inline dispatch once that promotion has
// expired, and stops paying the hand-off.
//
// The handler sleeps 3 ms on its first call (a compare-and-swap, so exactly
// once), which is over adaptiveBlockingThreshold: the router promotes /slow at
// once, deterministically, and the conn's next request is handed to its
// dispatch goroutine. The router's own clock is stepped past
// adaptivePromoteTTL (stubNowNano), so the TTL is crossed without a sleep. The
// conn is then driven with a pause between its requests, which is what gives
// its dispatch goroutine an empty queue to revert at.
//
// Two things are asserted. Hand-off: after the expiry the requests end up
// running inline, which the handler tells from its own stack
// (onEpollDispatchGoroutine). AsyncPromotedConns: a reverted conn promotes
// again when the route does (a still-promoted conn never re-runs the inline
// gate, so the count would stay where it was).
//
// A run the runner stretches past adaptiveBlockingThreshold promotes the route
// again, legitimately (celeris#752); the route is then re-armed and the count
// of requests that must run inline starts over, so the test judges the conn,
// not the host. The count is a floor (greater than), never an exact figure.
func TestEpollPromotedConnRevertsToInline(t *testing.T) {
	now := stubNowNano(t)
	now.Store(1_000_000_000_000)

	s := New(Config{Engine: Epoll, AsyncHandlers: true, Workers: 2})
	var (
		slowOnce atomic.Bool // the one 3 ms call that promotes /slow
		slowNext atomic.Bool // the next call is slow again (the second promotion)
		onGo     atomic.Bool // the latest call ran on a dispatch goroutine
	)
	s.GET("/slow", func(c *Context) error {
		if slowOnce.CompareAndSwap(false, true) || slowNext.CompareAndSwap(true, false) {
			time.Sleep(3 * time.Millisecond) // > adaptiveBlockingThreshold
		}
		onGo.Store(onEpollDispatchGoroutine())
		return c.String(http.StatusOK, "ok")
	})
	if !s.router.adaptiveRoutes["/slow"] {
		t.Fatal("/slow must be an adaptive route under AsyncHandlers=true")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.StartWithListener(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	}()
	addr := waitServerStarted(t, s, done, 5*time.Second)

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	get := func(phase string) bool {
		t.Helper()
		if err := revertKeepAlive(c, br, "/slow"); err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		return onGo.Load()
	}
	promoted := func() uint64 { return s.EngineInfo().Metrics.AsyncPromotedConns }

	// The forcing request: runs inline, sleeps 3 ms, promotes the route.
	if get("forcing request") {
		t.Fatal("the first request must run inline, on the event loop")
	}
	if !s.router.isPromoted("/slow") {
		t.Fatal("a single 3 ms inline run must promote /slow at once")
	}
	// The conn is promoted by its next request, which the dispatch goroutine
	// serves, and stays on it while the route is promoted.
	for i := 0; i < 3; i++ {
		if !get("promoted phase") {
			t.Fatalf("promoted-phase request %d did not run on the dispatch goroutine "+
				"(positive control: onEpollDispatchGoroutine must read true here)", i)
		}
	}
	if got := promoted(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d after the promotion, want 1", got)
	}

	// The route's promotion expires: step the router's clock past the TTL,
	// with the conn's goroutine parked (see waitDispatchParked).
	waitDispatchParked(t)
	now.Add(int64(adaptivePromoteTTL) + int64(time.Second))
	if s.router.isPromoted("/slow") {
		t.Fatal("/slow must read un-promoted once the clock is past the TTL")
	}

	// Paced requests: the first gap lets the goroutine park with an empty queue
	// and revert the conn. Judged on a run of consecutive inline requests, so
	// the number of requests that the revert needs does not matter.
	const needInline, maxPaced = 10, 200
	inline, rearmed := 0, 0
	for i := 0; i < maxPaced && inline < needInline; i++ {
		time.Sleep(20 * time.Millisecond)
		if get("after expiry") {
			inline = 0
		} else {
			inline++
		}
		if s.router.isPromoted("/slow") {
			// A run the runner stretched promoted the route again (the only
			// slow call is the forcing one): re-arm it, as
			// TestAdaptiveImmediatePromote_Epoll does, and count again.
			rearmed++
			s.router.promoted.Delete("/slow")
			if v, ok := s.router.slowStreak.Load("/slow"); ok {
				v.(*atomic.Int32).Store(0)
			}
			inline = 0
		}
	}
	if inline < needInline {
		t.Errorf("%d consecutive inline requests not reached in %d paced requests after the route's expiry "+
			"(%d re-armed): the conn was still handed to its dispatch goroutine, want it reverted to inline",
			needInline, maxPaced, rearmed)
	}

	// The route is promoted again by a genuinely slow inline run (the revert
	// made the conn inline, so that run is the conn's own). The conn follows on
	// its next request: a promotion counted again, which a conn that never
	// reverted cannot make.
	base := promoted()
	slowNext.Store(true)
	if get("second slow run") && inline >= needInline {
		t.Error("the slow run after the revert ran on the dispatch goroutine, want inline")
	}
	if !s.router.isPromoted("/slow") {
		t.Fatal("the slow run must promote /slow again")
	}
	get("second promotion")
	if got := promoted(); got <= base {
		t.Errorf("AsyncPromotedConns = %d after the route promoted again, want more than %d (the reverted conn promotes again)", got, base)
	}
}
