//go:build linux

package celeris

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A handler that is slow on every call keeps paying the dispatch for as long as
// it is slow, and costs the loop what it always cost: the cases below put the
// revert against it, on a real router and a real epoll engine, with the
// router's clock stepped (stubNowNano) and never slept.

// slowRevertRig is a server whose /slow handler sleeps 3 ms on every call and
// records, per call, whether it ran on a dispatch goroutine. step, when it
// returns true for a call number, steps the router's clock past the TTL from
// inside that call (set at construction: the handler reads it).
type slowRevertRig struct {
	t     *testing.T
	s     *Server
	now   *atomic.Int64
	addr  string
	mu    sync.Mutex
	kinds []bool // per call, in order: ran on a dispatch goroutine
	step  func(call int) bool
}

func newSlowRevertRig(t *testing.T, step func(call int) bool) *slowRevertRig {
	t.Helper()
	r := &slowRevertRig{t: t, now: stubNowNano(t), step: step}
	r.now.Store(1_000_000_000_000)
	r.s = New(Config{Engine: Epoll, AsyncHandlers: true, Workers: 2})
	r.s.GET("/slow", func(c *Context) error {
		time.Sleep(3 * time.Millisecond) // > adaptiveBlockingThreshold, every call
		r.mu.Lock()
		r.kinds = append(r.kinds, onEpollDispatchGoroutine())
		call := len(r.kinds)
		r.mu.Unlock()
		if r.step != nil && r.step(call) {
			r.now.Add(int64(adaptivePromoteTTL) + int64(time.Second))
		}
		return c.String(http.StatusOK, "slow")
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- r.s.StartWithListener(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.s.Shutdown(ctx)
	})
	r.addr = waitServerStarted(t, r.s, done, 5*time.Second)
	return r
}

type slowRevertConn struct {
	c  net.Conn
	br *bufio.Reader
}

func (r *slowRevertRig) dial() *slowRevertConn {
	r.t.Helper()
	c, err := net.DialTimeout("tcp", r.addr, 2*time.Second)
	if err != nil {
		r.t.Fatalf("dial: %v", err)
	}
	r.t.Cleanup(func() { _ = c.Close() })
	return &slowRevertConn{c: c, br: bufio.NewReader(c)}
}

// get sends one request and returns the call number it was served as.
func (r *slowRevertRig) get(c *slowRevertConn) int {
	r.t.Helper()
	if err := revertKeepAlive(c.c, c.br, "/slow"); err != nil {
		r.t.Fatalf("GET /slow: %v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.kinds)
}

func (r *slowRevertRig) onGoroutine(call int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.kinds[call-1]
}

// waitNoDispatchGoroutine waits until no epoll dispatch goroutine is alive,
// read from the goroutine dump: serveAsync is on the stack of every one.
func waitNoDispatchGoroutine(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for dl := time.Now().Add(10 * time.Second); ; {
		n := runtime.Stack(buf, true)
		if !strings.Contains(string(buf[:n]), "epoll.(*Loop).serveAsync") {
			return
		}
		if time.Now().After(dl) {
			t.Fatal("the dispatch goroutine did not exit: the conn did not revert")
		}
		time.Sleep(time.Millisecond)
	}
}

// waitDispatchParked waits until an epoll dispatch goroutine is alive and
// parked in the condition variable of its park loop, read from the goroutine
// dump. The response of a request is written before the goroutine reaches its
// park: a clock stepped in that gap is read by the park's revert decision, which
// a test of an idle expiry must not have happen.
func waitDispatchParked(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for dl := time.Now().Add(10 * time.Second); ; {
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(g, "epoll.(*Loop).serveAsync") && strings.Contains(g, "sync.Cond.Wait") {
				return
			}
		}
		if time.Now().After(dl) {
			t.Fatal("no dispatch goroutine parked")
		}
		time.Sleep(time.Millisecond)
	}
}

func (r *slowRevertRig) promotions() uint64 { return r.s.EngineInfo().Metrics.AsyncPromotedConns }

// TestEpollSlowHandlerRevertsAndIsPromotedAgain: the TTL expires while a
// request of a promoted conn is in the handler (a request that began while the
// route was promoted, so it was not timed). The conn reverts at its park; its
// next request runs inline, is over 2 ms, and promotes the route again, as the
// first slow run did; the conn follows on its next request, and a conn that
// comes after follows on its first. This is the whole cost of the revert for a
// handler that is slow on every call: one slow inline run on the loop, once per
// expiry that catches a request in flight.
func TestEpollSlowHandlerRevertsAndIsPromotedAgain(t *testing.T) {
	r := newSlowRevertRig(t, func(call int) bool { return call == 3 }) // expires inside the third call
	a := r.dial()

	if call := r.get(a); r.onGoroutine(call) {
		t.Fatal("the first request must run inline")
	}
	if !r.s.router.isPromoted("/slow") {
		t.Fatal("the first slow run must promote /slow")
	}
	for i := 0; i < 2; i++ { // the second promotes the conn, the third expires the route inside its handler
		if call := r.get(a); !r.onGoroutine(call) {
			t.Fatalf("call %d must run on the dispatch goroutine (positive control)", call)
		}
	}
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want 1", got)
	}
	if r.s.router.isPromoted("/slow") {
		t.Fatal("/slow must read expired after the clock step")
	}

	// The conn has reverted at its park: the next request is inline, slow, and
	// promotes the route again. Wait until the goroutine has gone: it leaves
	// at the revert, and only conn a is promoted.
	waitNoDispatchGoroutine(t)
	call := r.get(a)
	if r.onGoroutine(call) {
		t.Fatal("after the revert the conn's request still ran on the dispatch goroutine")
	}
	if !r.s.router.isPromoted("/slow") {
		t.Fatal("the slow inline run must promote /slow again")
	}
	// Followed by the conn, on its next request (a promotion counted again).
	if call := r.get(a); !r.onGoroutine(call) {
		t.Fatal("the reverted conn did not follow the route's promotion back to its goroutine")
	}
	if got := r.promotions(); got != 2 {
		t.Fatalf("AsyncPromotedConns = %d after the re-promotion, want 2", got)
	}
	// And a conn that comes after follows on its first request.
	b := r.dial()
	if call := r.get(b); !r.onGoroutine(call) {
		t.Fatal("a conn that comes after the re-promotion did not follow it")
	}
	if got := r.promotions(); got != 3 {
		t.Fatalf("AsyncPromotedConns = %d after a new conn, want 3", got)
	}
}

// TestEpollSlowHandlerDoesNotFlapWhenTheTTLExpiresIdle: the TTL expires while a
// promoted conn is idle. The conn's next request runs on its goroutine, which
// times it (the route is learning again, on whichever thread it runs), finds it
// slow, and promotes the route before the park: the goroutine finds the route
// promoted and does not revert. No inline run, no flap: a handler that is slow
// on every call is not charged a slow run on the loop by the expiry.
func TestEpollSlowHandlerDoesNotFlapWhenTheTTLExpiresIdle(t *testing.T) {
	r := newSlowRevertRig(t, nil)
	a := r.dial()
	r.get(a)
	r.get(a) // promotes the conn
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want 1", got)
	}
	waitDispatchParked(t)
	r.now.Add(int64(adaptivePromoteTTL) + int64(time.Second)) // idle: expires between requests
	for i := 0; i < 5; i++ {
		time.Sleep(20 * time.Millisecond)
		call := r.get(a)
		if !r.onGoroutine(call) {
			t.Fatalf("call %d ran inline: the conn reverted although the route was promoted again", call)
		}
		if !r.s.router.isPromoted("/slow") {
			t.Fatalf("call %d: /slow must be promoted again by the goroutine's timed run", call)
		}
	}
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want 1: the conn must not have flapped", got)
	}
}
