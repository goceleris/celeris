//go:build linux

package epoll

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// The engine keeps one count of the open connections a switch cannot move:
// detached streams (WebSocket, SSE) and HTTP/2 connections (prior knowledge and
// upgraded). The adaptive controller subtracts it from the open-connection
// count before it decides to switch up. The count mirrors two per-loop ledgers,
// detachedCount and h2Conns, and changes only where they change: never per
// request, read or message. These tests pin that mirror, first on the loop
// alone and then on a running engine, where it is also held to what the
// transplant does with each kind of connection.

// nmLoop returns l with the engine-wide counter wired, as Listen wires it.
func nmLoop(l *Loop) (*Loop, *atomic.Int64) {
	n := new(atomic.Int64)
	l.nonMovable = n
	return l, n
}

// ledgerSum is what the counter must equal: the loop's own two ledgers.
func ledgerSum(l *Loop) int64 { return int64(l.detachedCount + len(l.h2Conns)) }

// A sync-mode Detach counts once, and a panic inside the hook undoes the
// count at each of the three points it can happen.
func TestNonMovableDetachSyncCountsOnceAndUndoes(t *testing.T) {
	r := newRig889(false)
	_, n := nmLoop(r.l)
	r.h1.OnDetach()
	if n.Load() != 1 || r.l.detachedCount != 1 {
		t.Fatalf("after Detach: counter %d, detachedCount %d, want 1 and 1", n.Load(), r.l.detachedCount)
	}

	for _, where := range []string{faultCount889, faultEarly889, faultLate889} {
		t.Run("panic-"+where, func(t *testing.T) {
			r := newRig889(false)
			_, n := nmLoop(r.l)
			r.panicking(t, where, r.h1.OnDetach)
			if n.Load() != 0 || r.l.detachedCount != 0 {
				t.Errorf("after a panic at %q: counter %d, detachedCount %d, want 0 and 0", where, n.Load(), r.l.detachedCount)
			}
			// The conn goes on as an ordinary one and can detach for real.
			r.h1.OnDetach()
			if n.Load() != 1 || n.Load() != ledgerSum(r.l) {
				t.Errorf("Detach after the rollback: counter %d, ledger %d, want 1", n.Load(), ledgerSum(r.l))
			}
		})
	}
}

// The close of a detached conn takes its count back once. A conn that was never
// counted (the async drain had not run, a panic inside OnDetach's window) must
// not take another detached conn's place. Mirrors
// TestCloseOfADetachedConnTheDrainNeverCounted844 with the counter added.
func TestNonMovableCloseTakesTheCountBackOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		counted bool
		want    int64
	}{
		{"never-counted", false, 1},
		{"counted", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := hijackRaceConn(t)
			l, cs, local := rig.l, rig.cs, rig.local
			_, n := nmLoop(l)
			l.async = true
			l.detachedCount = 1 // one detached conn is live on this loop: this one, or another
			n.Store(1)
			cs.asyncRun = false
			cs.asyncPromoted.Store(true)
			cs.h1State.Detached.Store(true)
			cs.asyncDetachPending = !tc.counted
			cs.detachCounted = tc.counted
			l.closeConn(local)
			if l.closeCount.Load() != 1 {
				t.Fatalf("PREMISE: closeConn did not close the conn (closeCount=%d)", l.closeCount.Load())
			}
			if n.Load() != tc.want || n.Load() != int64(l.detachedCount) {
				t.Errorf("after the close: counter %d, detachedCount %d, want both %d", n.Load(), l.detachedCount, tc.want)
			}
		})
	}
}

// In async mode the dispatch goroutine only marks the conn; the loop thread
// counts it when it drains the queue, once however often the conn is enqueued.
func TestNonMovableDetachAsyncCountsAtTheDrain(t *testing.T) {
	r := newRig889(true)
	_, n := nmLoop(r.l)
	r.h1.OnDetach()
	if n.Load() != 0 {
		t.Fatalf("after OnDetach on the dispatch goroutine: counter %d, want 0 (counted at the drain)", n.Load())
	}
	r.l.enqueueDetach(r.cs)
	r.l.drainDetachQueue()
	if n.Load() != 1 || n.Load() != ledgerSum(r.l) {
		t.Fatalf("after the drain: counter %d, ledger %d, want 1", n.Load(), ledgerSum(r.l))
	}
	r.l.enqueueDetach(r.cs) // any later enqueue of the same conn
	r.l.drainDetachQueue()
	if n.Load() != 1 {
		t.Errorf("after a second drain of the same conn: counter %d, want 1", n.Load())
	}
}

// The H2 ledger: prior knowledge counts at initProtocol, the async upgrade at
// the drain, and the removal takes one back only when the conn was in the
// list (a conn whose async upgrade never finished was never appended).
func TestNonMovableH2Ledger(t *testing.T) {
	l, n := nmLoop(&Loop{epollFD: -1})
	a := &connState{fd: 7, protocol: engine.H2C}
	a.writeFn = func([]byte) {}
	l.initProtocol(a)
	if n.Load() != 1 || len(l.h2Conns) != 1 {
		t.Fatalf("after an h2c conn: counter %d, h2Conns %d, want 1 and 1", n.Load(), len(l.h2Conns))
	}

	// The async upgrade: the goroutine promoted the conn, the loop thread finishes it at the drain.
	b := &connState{fd: 9}
	b.asyncH2Promoted.Store(true)
	l.enqueueDetach(b)
	l.drainDetachQueue()
	if n.Load() != 2 || n.Load() != ledgerSum(l) {
		t.Fatalf("after the async upgrade drained: counter %d, ledger %d, want 2", n.Load(), ledgerSum(l))
	}

	l.removeH2Conn(99) // not in the list: a conn whose upgrade never finished
	if n.Load() != 2 {
		t.Errorf("after removing an fd that is not listed: counter %d, want 2 (no underflow)", n.Load())
	}
	l.removeH2Conn(7)
	l.removeH2Conn(7) // again: gone already
	if n.Load() != 1 || n.Load() != ledgerSum(l) {
		t.Errorf("after removing one conn twice: counter %d, ledger %d, want 1", n.Load(), ledgerSum(l))
	}
	l.removeH2Conn(9)
	if n.Load() != 0 || ledgerSum(l) != 0 {
		t.Errorf("after the last removal: counter %d, ledger %d, want 0", n.Load(), ledgerSum(l))
	}
}

// After a run of detaches and h2 opens and h2 removals, the counter equals the
// sum of the two ledgers it mirrors, at every step.
func TestNonMovableEqualsTheLedgers(t *testing.T) {
	l, n := nmLoop(&Loop{epollFD: -1})
	var detachers []*rig889
	h2fd := 100
	var open []int
	seed := uint32(12345)
	next := func(m int) int { seed = seed*1664525 + 1013904223; return int(seed>>8) % m }
	for i := 0; i < 400; i++ {
		switch next(3) {
		case 0:
			r := newRig889(false)
			r.l = l
			r.cs.writeFn = func([]byte) {}
			l.initProtocol(r.cs) // rebuilds the hook over this loop
			r.h1 = r.cs.h1State
			r.h1.OnDetach()
			detachers = append(detachers, r)
		case 1:
			cs := &connState{fd: h2fd, protocol: engine.H2C}
			cs.writeFn = func([]byte) {}
			l.initProtocol(cs)
			open = append(open, h2fd)
			h2fd++
		case 2:
			if len(open) > 0 {
				j := next(len(open))
				l.removeH2Conn(open[j])
				open = append(open[:j], open[j+1:]...)
			}
		}
		if n.Load() != ledgerSum(l) {
			t.Fatalf("step %d: counter %d, detachedCount+h2Conns %d", i, n.Load(), ledgerSum(l))
		}
	}
	if len(detachers) == 0 || len(open) == 0 {
		t.Fatalf("the sequence exercised %d detaches and %d open h2 conns: both must be non-zero", len(detachers), len(open))
	}
}

// A Loop built without the counter (as many tests do) still counts its own
// ledgers and does not fault.
func TestNonMovableUnwiredLoopStillWorks(t *testing.T) {
	r := newRig889(false)
	r.h1.OnDetach()
	if r.l.detachedCount != 1 {
		t.Errorf("detachedCount %d, want 1", r.l.detachedCount)
	}
}

// Balanced adds from many loop-like goroutines on one counter, read through
// the engine's accessor by another: never negative, and zero at the end. Run
// with -race.
func TestNonMovableCounterRace(t *testing.T) {
	e := &Engine{}
	const loops, pairs = 8, 20000
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var bad atomic.Int64
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if e.NonMovableConns() < 0 {
				bad.Add(1)
			}
			runtime.Gosched()
		}
	}()
	for i := 0; i < loops; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l := &Loop{nonMovable: &e.nonMovableConns}
			for j := 0; j < pairs; j++ {
				l.addNonMovable(1)
				l.addNonMovable(-1)
			}
		}()
	}
	wg.Wait()
	close(stop)
	if bad.Load() != 0 {
		t.Errorf("the reader saw a negative count %d times", bad.Load())
	}
	if got := e.NonMovableConns(); got != 0 {
		t.Errorf("counter %d after balanced adds, want 0", got)
	}
}

// ---- a running engine ----------------------------------------------------

// nmHandler answers 200 to everything except /stream, which it detaches the way
// Context.Detach does (the stream's OnDetach hook) before it answers: the conn
// is then a detached stream for good, as a WebSocket or SSE conn is.
type nmHandler struct{ async bool }

func (h *nmHandler) HandleStream(_ context.Context, s *stream.Stream) error {
	if s.ResponseWriter == nil {
		return nil
	}
	if s.Path == "/stream" && s.OnDetach != nil {
		s.MarkDetached()
		s.OnDetach()
	}
	return s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", "2"}}, []byte("ok"))
}

func (h *nmHandler) RouteAsync(_, _ string) bool { return h.async }
func (h *nmHandler) HasAsyncRoutes() bool        { return h.async }

var _ stream.AsyncRouteResolver = (*nmHandler)(nil)

// startNMEngine runs an epoll engine on Protocol Auto with h2c upgrade on.
func startNMEngine(t *testing.T, async bool, loops int) (*Engine, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	h := &nmHandler{async: async}
	e, err := New(resource.Config{
		Addr: addr, Protocol: engine.Auto, EnableH2Upgrade: true, AsyncHandlers: async,
		Resources: resource.Resources{Workers: loops},
	}, h)
	if err != nil {
		t.Fatalf("epoll engine unavailable: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Listen(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("engine did not stop within 5s")
		}
	})
	if err := awaitBound(e, done, 8*time.Second); err != nil {
		t.Fatalf("epoll engine did not bind: %v", err)
	}
	return e, addr
}

// waitNM waits for the counter to read want.
func waitNM(t *testing.T, e *Engine, want int64, what string) {
	t.Helper()
	var got int64
	for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
		if got = e.NonMovableConns(); got == want {
			return
		}
	}
	t.Fatalf("%s: NonMovableConns = %d, want %d (active %d)", what, got, want, e.Metrics().ActiveConnections)
}

func waitActive(t *testing.T, e *Engine, want int64, what string) {
	t.Helper()
	var got int64
	for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
		if got = e.Metrics().ActiveConnections; got == want {
			return
		}
	}
	t.Fatalf("%s: ActiveConnections = %d, want %d", what, got, want)
}

// dialStream opens a connection, asks for /stream and reads the answer.
func dialStream(addr string) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return nil, err
	}
	if _, err := c.Write([]byte("GET /stream HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		_ = c.Close()
		return nil, err
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	_ = c.SetReadDeadline(time.Time{})
	return c, nil
}

func openStream(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := dialStream(addr)
	if err != nil {
		t.Fatalf("open a stream: %v", err)
	}
	return c
}

const h2PriorKnowledge = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + "\x00\x00\x00\x04\x00\x00\x00\x00\x00"

func openH2Prior(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if _, err := c.Write([]byte(h2PriorKnowledge)); err != nil {
		t.Fatalf("write: %v", err)
	}
	return c
}

// openH2Upgrade sends an h2c upgrade request and reads the 101.
func openH2Upgrade(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if _, err := c.Write([]byte(h2cUpgradeHead908())); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	status, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || !strings.Contains(status, " 101 ") {
		t.Fatalf("h2c upgrade: status %q err %v, want a 101", status, err)
	}
	_ = c.SetReadDeadline(time.Time{})
	return c
}

// Detached streams, prior-knowledge h2c and upgraded h2c connections are
// counted out; plain keep-alives are not; and the transplant hands over exactly
// the connections that are not counted out, and leaves the count as it was.
// Sync and async loops.
func TestNonMovableH2AndUpgradedAreCountedOut(t *testing.T) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		t.Run(name, func(t *testing.T) {
			const k, j, d, m = 3, 3, 4, 6 // h2c prior knowledge, h2c upgrade, detached streams, keep-alives
			e, addr := startNMEngine(t, async, 2)
			var held []net.Conn
			t.Cleanup(func() {
				for _, c := range held {
					_ = c.Close()
				}
			})
			for i := 0; i < k; i++ {
				held = append(held, openH2Prior(t, addr))
			}
			for i := 0; i < j; i++ {
				held = append(held, openH2Upgrade(t, addr))
			}
			for i := 0; i < d; i++ {
				held = append(held, openStream(t, addr))
			}
			held = append(held, idleKeepAlives(t, addr, m)...)
			waitNM(t, e, k+j+d, "h2c, upgraded h2c and detached streams")
			waitActive(t, e, k+j+d+m, "every connection open")
			if got := e.Metrics().ActiveConnections - e.NonMovableConns(); got != m {
				t.Fatalf("movable = active - counted out = %d, want the %d keep-alives", got, m)
			}

			// The transplant moves the keep-alives and only them; the counter does not move.
			tgt := &countingTarget{}
			defer tgt.closeAll()
			e.StartTransplant(tgt)
			for dl := time.Now().Add(3 * time.Second); time.Now().Before(dl) && tgt.count() < m; time.Sleep(5 * time.Millisecond) {
			}
			time.Sleep(300 * time.Millisecond) // time for a conn it should not move to be moved all the same
			if got := tgt.count(); got != m {
				t.Errorf("the drain handed over %d connections, want exactly the %d keep-alives", got, m)
			}
			if got := e.NonMovableConns(); got != k+j+d {
				t.Errorf("after the drain: NonMovableConns = %d, want %d", got, k+j+d)
			}
			e.StopTransplant()

			// The close of a real h2 connection gives its count back (closeConnAfter,
			// removeH2Conn), prior knowledge and upgraded alike; then the streams'.
			for _, c := range held[:k+j] {
				_ = c.Close()
			}
			waitNM(t, e, d, "the h2c and upgraded connections closed")
			for _, c := range held[k+j : k+j+d] {
				_ = c.Close()
			}
			waitNM(t, e, 0, "the streams closed")
		})
	}
}

// Detached streams opened from several goroutines and closed half cleanly and
// half by a reset: the counter is the number of live streams once they are all
// open and 0 at the end.
func TestNonMovableCounterOnARunningEngine(t *testing.T) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		t.Run(name, func(t *testing.T) {
			const streams, workers = 256, 8
			e, addr := startNMEngine(t, async, 4)
			conns := make([]net.Conn, streams)
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := w; i < streams; i += workers {
						c, err := dialStream(addr)
						if err != nil {
							t.Errorf("open stream %d: %v", i, err)
							return
						}
						conns[i] = c
					}
				}()
			}
			wg.Wait()
			waitNM(t, e, streams, "all streams open")
			for i, c := range conns {
				if c == nil {
					continue
				}
				if i%2 == 1 {
					if tc, ok := c.(*net.TCPConn); ok {
						_ = tc.SetLinger(0) // a reset, not a FIN
					}
				}
				_ = c.Close()
			}
			waitNM(t, e, 0, "all streams closed")
			waitActive(t, e, 0, "all streams closed")
		})
	}
}

// nmEndingHandler detaches, answers with a body small enough for the socket buffers, and
// marks the conn to be closed once sent when the test says so (end), as the
// goroutine of a stream the server ends does.
type nmEndingHandler struct {
	body []byte
	end  chan struct{}
}

func (h *nmEndingHandler) HandleStream(_ context.Context, s *stream.Stream) error {
	if s.ResponseWriter == nil {
		return nil
	}
	s.MarkDetached()
	if s.OnDetach != nil {
		s.OnDetach()
	}
	err := s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", strconv.Itoa(len(h.body))}}, h.body)
	// What Stream.CloseWhenSent does, with the hook taken now: the stream may be
	// reset once the handler has returned, and the hook is safe from any goroutine.
	set := s.OnWSSetIdleDeadline
	go func() {
		<-h.end
		if set != nil {
			set(stream.IdleDeadlineCloseWhenSent)
		}
	}()
	return err
}

// A detached stream that the server ends (closed once sent) lingers: its count
// drops at the first close, but the conn stays in ActiveConnections until the
// lingering close ends, 500 ms after its response is all acknowledged when the
// peer sends no FIN. In that window it reads as movable although the drain
// refuses it (it lingers). This pins the accepted, bounded residual.
func TestLingeringDetachedConnIsBoundedResidual(t *testing.T) {
	if !lingerOn {
		t.Skip("the lingering close is off in this build")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	h := &nmEndingHandler{body: []byte(strings.Repeat("x", 1<<10)), end: make(chan struct{})}
	e, err := New(resource.Config{
		Addr: addr, Protocol: engine.HTTP1, Resources: resource.Resources{Workers: 2},
	}, h)
	if err != nil {
		t.Fatalf("epoll engine unavailable: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Listen(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}()
	if err := awaitBound(e, done, 8*time.Second); err != nil {
		t.Fatalf("epoll engine did not bind: %v", err)
	}

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	// The client reads nothing and sends no FIN: the small answer fits the socket
	// buffers, and the conn lingers once the server ends it.
	waitNM(t, e, 1, "the stream detached")
	close(h.end)
	start := time.Now()
	waitNM(t, e, 0, "the server ended the stream (the count drops at the first close)")
	if got := e.Metrics().ActiveConnections; got != 1 {
		t.Errorf("%v after the count dropped: ActiveConnections = %d, want 1 (the conn lingers)", time.Since(start), got)
	}
	waitActive(t, e, 0, "the lingering close ended")
	if got := e.NonMovableConns(); got != 0 {
		t.Errorf("NonMovableConns = %d at the end, want 0", got)
	}
}
