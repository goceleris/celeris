//go:build linux

package epoll

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// The rig of the conn revert tests (celeris#364 on epoll): a real epoll engine
// with AsyncHandlers on, a handler whose async classification the test flips
// (the router's promotion and its TTL expiry, without a router and without a
// clock), and the loop's test hooks counted. The tests themselves are in
// async_revert_linux_test.go; none runs in parallel, because the hooks are
// package variables, and each clears the ones it set.

// revertBigLen is the size of the /r/big response: larger than the socket
// buffers of a client that reads nothing, so the flush is partial and the
// conn parks on EPOLLOUT.
const revertBigLen = 16 << 20

// revertHandler is the stream handler and AsyncRouteResolver of the rig. Every
// path is async while async is set, except that when only is set, it is the
// one async path (and always: it stands for an explicit .Async() route when
// alwaysOnly is set). Paths and bodies: /r/big answers revertBigLen bytes of
// revertByte, /r/hold blocks until holdRelease is closed, /r/det detaches,
// /r/hj hijacks, and any other path answers its own text, which is how a test
// tells which response it holds.
type revertHandler struct {
	async      atomic.Bool
	only       atomic.Pointer[string]
	alwaysOnly atomic.Bool

	served      atomic.Int64 // requests answered
	holdEntered chan struct{}
	holdRelease atomic.Pointer[chan struct{}]
	detached    atomic.Int64
	hijacked    atomic.Int64
	beforeHJ    atomic.Pointer[func()]
}

func newRevertHandler() *revertHandler {
	return &revertHandler{holdEntered: make(chan struct{}, 16)}
}

func revertByte(i int) byte { return byte(i*31 + i>>8) }

func (h *revertHandler) RouteAsync(_, path string) bool {
	if only := h.only.Load(); only != nil {
		if path == *only && h.alwaysOnly.Load() {
			return true
		}
		return path == *only && h.async.Load()
	}
	return h.async.Load()
}
func (h *revertHandler) HasAsyncRoutes() bool { return true }

func (h *revertHandler) HandleStream(_ context.Context, s *stream.Stream) error {
	if s.ResponseWriter == nil {
		return nil
	}
	respond := func(body []byte) error {
		return s.ResponseWriter.WriteResponse(s, 200,
			[][2]string{{"content-type", "text/plain"}, {"content-length", fmt.Sprint(len(body))}}, body)
	}
	defer h.served.Add(1)
	switch s.Path {
	case "/r/big":
		body := make([]byte, revertBigLen)
		for i := range body {
			body[i] = revertByte(i)
		}
		return respond(body)
	case "/r/hold":
		h.holdEntered <- struct{}{}
		if rel := h.holdRelease.Load(); rel != nil {
			select {
			case <-*rel:
			case <-time.After(10 * time.Second):
			}
		}
		return respond([]byte("held"))
	case "/r/det":
		if s.OnDetach == nil {
			return fmt.Errorf("revert rig: no OnDetach on the stream")
		}
		s.OnDetach()
		h.detached.Add(1)
		return respond([]byte("det"))
	case "/r/hj":
		if f := h.beforeHJ.Load(); f != nil {
			(*f)()
		}
		hj, ok := s.ResponseWriter.(stream.Hijacker)
		if !ok {
			return fmt.Errorf("response writer %T cannot hijack", s.ResponseWriter)
		}
		c, err := hj.Hijack(s)
		if err != nil {
			return err
		}
		h.hijacked.Add(1)
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nhj")
		return c.Close()
	}
	return respond([]byte(s.Path))
}

// revertRig is one engine and the hook counters of the tests that run on it.
type revertRig struct {
	t    *testing.T
	e    *Engine
	addr string
	h    *revertHandler
	stop func() bool

	handoffs    atomic.Int64              // testHookAsyncHandoff: reads handed to a goroutine
	last        atomic.Pointer[connState] // the conn of the latest hand-off
	claimed     []*connState              // conns promote has matched to their clients (test goroutine only)
	perConn     sync.Map                  // *connState -> *atomic.Int64: its hand-offs
	reverts     atomic.Int64              // testHookReverted
	onReverted  atomic.Pointer[func(*connState)]
	revertedCh  chan *connState
	disconnects atomic.Int64

	mu  sync.Mutex
	css []*connState // every conn that was ever handed a read, in order
}

// newRevertRig starts the engine and installs the counting hooks (cleared at
// the test's end, after the engine has stopped). mod edits the engine config.
func newRevertRig(t *testing.T, workers int, mod func(*resource.Config)) *revertRig {
	t.Helper()
	r := &revertRig{t: t, h: newRevertHandler(), revertedCh: make(chan *connState, 4096)}

	handoff := func(_ int, cs *connState) {
		r.last.Store(cs)
		n, _ := r.perConn.LoadOrStore(cs, new(atomic.Int64))
		n.(*atomic.Int64).Add(1)
		r.handoffs.Add(1)
		r.mu.Lock()
		if len(r.css) == 0 || r.css[len(r.css)-1] != cs {
			seen := false
			for _, c := range r.css {
				if c == cs {
					seen = true
					break
				}
			}
			if !seen {
				r.css = append(r.css, cs)
			}
		}
		r.mu.Unlock()
	}
	reverted := func(cs *connState) {
		r.reverts.Add(1)
		if f := r.onReverted.Load(); f != nil {
			(*f)(cs)
		}
		select {
		case r.revertedCh <- cs:
		default:
		}
	}
	testHookAsyncHandoff.Store(&handoff)
	testHookReverted.Store(&reverted)
	t.Cleanup(func() {
		testHookAsyncHandoff.Store(nil)
		testHookReverted.Store(nil)
		testHookRevertWindow.Store(nil)
		testHookFeedGate.Store(nil)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	cfg := resource.Config{
		Addr:          addr,
		Protocol:      engine.HTTP1,
		Resources:     resource.Resources{Workers: workers},
		AsyncHandlers: true,
		OnDisconnect:  func(string) { r.disconnects.Add(1) },
	}
	if mod != nil {
		mod(&cfg)
	}
	e, err := New(cfg, r.h)
	if err != nil {
		t.Fatalf("epoll engine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- e.Listen(ctx) }()
	var once sync.Once
	var stopped bool
	stop := func() bool {
		once.Do(func() {
			cancel()
			select {
			case <-errCh:
				stopped = true
			case <-time.After(10 * time.Second):
			}
		})
		return stopped
	}
	t.Cleanup(func() { stop() })
	for dl := time.Now().Add(10 * time.Second); e.Addr() == nil && time.Now().Before(dl); {
		time.Sleep(10 * time.Millisecond)
	}
	if e.Addr() == nil {
		t.Fatal("engine did not bind")
	}
	r.e, r.addr, r.stop = e, addr, stop
	return r
}

// promotions is the engine's cumulative count of conns handed to a goroutine.
func (r *revertRig) promotions() uint64 { return r.e.Metrics().AsyncPromotedConns }

// waitReverted waits for the next revert and returns its conn.
func (r *revertRig) waitReverted() *connState {
	r.t.Helper()
	select {
	case cs := <-r.revertedCh:
		return cs
	case <-time.After(5 * time.Second):
		r.t.Fatal("no revert within 5 s")
		return nil
	}
}

// noRevertFor reports that no revert happens for d.
func (r *revertRig) noRevertFor(d time.Duration, what string) {
	r.t.Helper()
	select {
	case <-r.revertedCh:
		r.t.Errorf("%s: the conn reverted", what)
	case <-time.After(d):
	}
}

// lastConn returns the conn most recently handed a read. The loop makes the
// hand-off hook's call after it has woken the goroutine, so the response can
// reach the test first: it waits for the first.
func (r *revertRig) lastConn() *connState {
	r.t.Helper()
	waitFor(r.t, "a conn to be handed to a goroutine", func() bool { return r.last.Load() != nil })
	return r.last.Load()
}

// connPromotedRunning reads cs's promotion and goroutine state in a way the
// race detector accepts from the test goroutine.
func connPromotedRunning(cs *connState) (promoted, running bool) {
	cs.asyncInMu.Lock()
	running = cs.asyncRun
	cs.asyncInMu.Unlock()
	return cs.asyncPromoted.Load(), running
}

// revertClient is one keep-alive client conn.
type revertClient struct {
	t  *testing.T
	c  net.Conn
	br *bufio.Reader

	cs  *connState // the conn's state, once promote has found it
	fed int64      // requests sent that go down the hand-off path (each owes one hook call)
}

func (r *revertRig) dial() *revertClient { return r.dialWith(nil) }

// dialWith dials with a socket option applied before connect (a small receive
// buffer, for the arms that need the server's flush to be partial).
func (r *revertRig) dialWith(rcvbuf *int) *revertClient {
	r.t.Helper()
	d := net.Dialer{Timeout: 3 * time.Second}
	if rcvbuf != nil {
		d.Control = func(_, _ string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, *rcvbuf)
			})
		}
	}
	c, err := d.Dial("tcp", r.addr)
	if err != nil {
		r.t.Fatalf("dial: %v", err)
	}
	r.t.Cleanup(func() { _ = c.Close() })
	return &revertClient{t: r.t, c: c, br: bufio.NewReader(c)}
}

func (c *revertClient) send(raw string) {
	c.t.Helper()
	_ = c.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c.c, raw); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

// read reads one response and returns its body.
func (c *revertClient) read() (string, error) {
	_ = c.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err == nil && resp.StatusCode != 200 {
		err = fmt.Errorf("status %d", resp.StatusCode)
	}
	return string(b), err
}

func revertReq(path string) string {
	return "GET " + path + " HTTP/1.1\r\nHost: x\r\n\r\n"
}

// get sends one request and checks the response is the path's own text.
func (c *revertClient) get(path string) {
	c.t.Helper()
	c.send(revertReq(path))
	body, err := c.read()
	if err != nil {
		c.t.Fatalf("GET %s: %v", path, err)
	}
	if body != path {
		c.t.Fatalf("GET %s: body %q", path, body)
	}
}

// promote makes the conn's next request go to a goroutine: the route is
// promoted (async set), and one request promotes the conn. c must be a conn
// that has not been handed a read yet. It returns once the conn's goroutine
// has PARKED with nothing queued (parked, idle, no request running): the
// response is written before the goroutine reaches its park, and a route
// flipped to un-promoted in that gap makes the goroutine revert the conn at
// that very park, before the next request the test means to be served by it.
// A test that wants the revert right after the promotion says so
// (revertCycle); everything else flips the route only after promote returns.
func (r *revertRig) promote(c *revertClient) {
	r.t.Helper()
	r.h.async.Store(true)
	r.getFed(c, "/r/p")
	// The loop counts the hand-off after it has woken the goroutine, so the
	// response can come first: the conn is the one with a hand-off that no
	// earlier promote has claimed.
	waitFor(r.t, "the promoting read to be handed to the goroutine", func() bool {
		r.perConn.Range(func(k, _ any) bool {
			cs := k.(*connState)
			for _, known := range r.claimed {
				if known == cs {
					return true
				}
			}
			c.cs = cs
			return false
		})
		return c.cs != nil
	})
	r.claimed = append(r.claimed, c.cs)
	r.settle(c)
	r.waitParked(c)
}

// handoffsOf is the number of hand-offs counted for c's conn. A count of the
// conn's own, not the rig's total: the total is raised after the conn's, by a
// hook that can be preempted between the two.
func (r *revertRig) handoffsOf(c *revertClient) int64 {
	n, ok := r.perConn.Load(c.cs)
	if !ok {
		return 0
	}
	return n.(*atomic.Int64).Load()
}

// waitParked waits until the conn's goroutine is parked with nothing queued.
// Every flip of the route to un-promoted comes after it: see promote.
func (r *revertRig) waitParked(c *revertClient) {
	r.t.Helper()
	waitFor(r.t, "the dispatch goroutine to park", func() bool {
		c.cs.asyncInMu.Lock()
		defer c.cs.asyncInMu.Unlock()
		return c.cs.asyncRun && c.cs.asyncParked && len(c.cs.asyncInBuf) == 0
	})
}

// getFed is get for a request that goes down the hand-off path (the conn is
// promoted, or the request promotes it): the request owes one call of
// testHookAsyncHandoff, which the loop makes AFTER it has queued the bytes and
// woken the goroutine, so the response can come first.
func (r *revertRig) getFed(c *revertClient, path string) {
	r.t.Helper()
	c.fed++
	c.get(path)
}

// settle waits until every hand-off the conn's fed requests owe has been
// counted. A count taken before it can miss a hook that the loop, descheduled
// between the wake and the hook, calls later, and read it as a hand-off of a
// request sent after. c.fed counts the requests sent with getFed and the ones
// a test adds by hand (c.fed++ before a send that goes down the hand-off path).
func (r *revertRig) settle(c *revertClient) {
	r.t.Helper()
	waitFor(r.t, "the hand-offs of the conn's requests to be counted", func() bool {
		n, ok := r.perConn.Load(c.cs)
		return ok && n.(*atomic.Int64).Load() >= c.fed
	})
}

// revertCycle de-promotes the route and sends the request that ends at a park
// with the route un-promoted, and waits for the revert. It returns the conn.
func (r *revertRig) revertCycle(c *revertClient) *connState {
	r.t.Helper()
	r.waitParked(c)
	r.h.async.Store(false)
	r.getFed(c, "/r/x")
	cs := r.waitReverted()
	r.settle(c)
	return cs
}

func (c *revertClient) rst() {
	if tc, ok := c.c.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = c.c.Close()
}

// waitFor polls cond to a deadline.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for dl := time.Now().Add(5 * time.Second); !cond(); {
		if time.Now().After(dl) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}
