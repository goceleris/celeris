//go:build linux

package epoll

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// celeris#1801, the engine's side of the wait for detached requests.

// detach1801 detaches every request and never ends it.
type detach1801 struct {
	detached chan struct{}
	async    bool
}

func (h *detach1801) HandleStream(_ context.Context, s *stream.Stream) error {
	s.OnDetach()
	h.detached <- struct{}{}
	return nil
}

func (h *detach1801) RouteAsync(_, _ string) bool { return h.async }
func (h *detach1801) HasAsyncRoutes() bool        { return h.async }

// held1801 is a detached conn of a running engine, found from its loop's own
// thread by a driver conn registered on it, whose onClose also records when the
// loop entered shutdown().
type held1801 struct {
	cs      atomic.Pointer[connState]
	entered atomic.Int64 // UnixNano of the owning loop's shutdown()
}

func startHeld1801(t *testing.T, async bool) (*Engine, *held1801, context.CancelFunc, chan error, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	h := &detach1801{detached: make(chan struct{}, 1), async: async}
	e, err := New(resource.Config{Addr: addr, Protocol: engine.HTTP1, AsyncHandlers: async, Resources: resource.Resources{Workers: 2}}, h)
	if err != nil {
		t.Fatalf("epoll engine unavailable: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- e.Listen(ctx) }()
	t.Cleanup(cancel)
	for dl := time.Now().Add(15 * time.Second); e.Addr() == nil && time.Now().Before(dl); {
		time.Sleep(10 * time.Millisecond)
	}
	if e.Addr() == nil {
		t.Fatal("engine did not bind")
	}
	c, err := net.Dial("tcp", e.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Write([]byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.detached:
	case <-time.After(10 * time.Second):
		t.Fatal("the request did not detach")
	}
	held := &held1801{}
	var looked sync.WaitGroup
	var peers []int
	for i := range e.loops {
		l := e.loops[i]
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fds[0]); _ = unix.Close(fds[1]) })
		peers = append(peers, fds[1])
		looked.Add(1)
		var once sync.Once
		var mine atomic.Bool
		err = l.RegisterConn(fds[0], func([]byte) {
			once.Do(func() {
				defer looked.Done()
				for _, cs := range l.liveConns {
					if cs.detachMu != nil && cs.h1State != nil && cs.h1State.Detached.Load() {
						mine.Store(true)
						held.cs.Store(cs)
					}
				}
			})
		}, func(error) {
			if mine.Load() {
				held.entered.Store(time.Now().UnixNano())
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, fd := range peers {
		if _, err := unix.Write(fd, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	looked.Wait()
	if held.cs.Load() == nil {
		t.Fatal("no detached conn on any loop")
	}
	return e, held, cancel, errCh, c
}

// TestShutdownHeldDetachLockIsWaitedToTheBudget1801: a conn whose detachMu is
// held counts as waited, and a lock held past the budget does not hold the loop
// past it.
func TestShutdownHeldDetachLockIsWaitedToTheBudget1801(t *testing.T) {
	const budget = time.Second
	for _, async := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "async"}[async], func(t *testing.T) {
			e, held, cancel, errCh, _ := startHeld1801(t, async)
			// The detach's own release of the lock, on the dispatch goroutine,
			// is over once the Lock below returns.
			time.Sleep(100 * time.Millisecond)
			cs := held.cs.Load()
			cs.detachMu.Lock()
			unlock := sync.OnceFunc(cs.detachMu.Unlock)
			defer unlock()
			ctx, stop := context.WithTimeout(context.Background(), budget)
			defer stop()
			addr := e.Addr().String()
			began := time.Now()
			_ = e.Shutdown(ctx)
			cancel()
			for held.entered.Load() == 0 && time.Since(began) < budget+3*time.Second {
				time.Sleep(5 * time.Millisecond)
			}
			at := held.entered.Load()
			if at == 0 {
				t.Fatalf("the loop has not reached shutdown() %v after a budget of %v: the held lock holds it", time.Since(began), budget)
			}
			took := time.Unix(0, at).Sub(began)
			t.Logf("shutdown() entered %v into a budget of %v", took, budget)
			if took < budget-100*time.Millisecond || took > budget+500*time.Millisecond {
				t.Errorf("shutdown() entered after %v, want at the budget %v", took, budget)
			}
			// No listener is left, with the lock still held. A plain Listen
			// (no SO_REUSEPORT) is refused beside one.
			for dl := time.Now().Add(500 * time.Millisecond); ; time.Sleep(10 * time.Millisecond) {
				ln, err := net.Listen("tcp", addr)
				if err == nil {
					_ = ln.Close()
					break
				}
				if time.Now().After(dl) {
					t.Errorf("the port is not free while the lock is held: %v", err)
					break
				}
			}
			unlock()
			select {
			case <-errCh:
			case <-time.After(10 * time.Second):
				t.Fatal("Listen did not return")
			}
		})
	}
}

// TestListenCancelWithoutShutdownDoesNotWait1801: without an Engine.Shutdown
// there is no budget, and no wait.
func TestListenCancelWithoutShutdownDoesNotWait1801(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "async"}[async], func(t *testing.T) {
			_, _, cancel, errCh, _ := startHeld1801(t, async)
			began := time.Now()
			cancel()
			select {
			case <-errCh:
			case <-time.After(5 * time.Second):
				t.Fatal("Listen did not return: a detached request was waited for without a budget")
			}
			if d := time.Since(began); d > 2*time.Second {
				t.Errorf("Listen returned after %v", d)
			}
		})
	}
}

// waitedConn1801 is a hand-built detached conn that a shutdown waits for.
func waitedConn1801() *connState {
	cs := &connState{detected: true, protocol: engine.HTTP1, detachMu: &sync.Mutex{}, h1State: conn.NewH1State()}
	cs.h1State.Detached.Store(true)
	return cs
}

// TestWaitedDetached1801: what is waited for, and what is not.
func TestWaitedDetached1801(t *testing.T) {
	for _, row := range []struct {
		name string
		mut  func(*connState)
		want bool
	}{
		{"detached", func(*connState) {}, true},
		{"lock held", func(cs *connState) { cs.detachMu.Lock() }, true},
		{"not detached", func(cs *connState) { cs.h1State.Detached.Store(false) }, false},
		{"no lock", func(cs *connState) { cs.detachMu = nil }, false},
		{"told", func(cs *connState) { cs.h1State.WSReady.Store(true) }, false},
		{"upgraded", func(cs *connState) { cs.h1State.WSDataDelivery = func([]byte) {} }, false},
		{"marked", func(cs *connState) { cs.h1State.IdleDeadlineNs.Store(stream.IdleDeadlineCloseWhenSent) }, false},
		{"h2", func(cs *connState) { cs.protocol = engine.H2C }, false},
		{"closed", func(cs *connState) { cs.detachClosed = true }, false},
		{"closing behind a response", func(cs *connState) { cs.peerClosed = true }, false},
		{"close asked, not run", func(cs *connState) { cs.asyncClosed.Store(true) }, true},
		{"lingering", func(cs *connState) { cs.linger = lingerActive }, false},
		{"hijacked", func(cs *connState) { cs.hijacked.Store(true) }, false},
	} {
		cs := waitedConn1801()
		row.mut(cs)
		if got := waitedDetached(cs); got != row.want {
			t.Errorf("%s: waited = %v, want %v", row.name, got, row.want)
		}
	}
}

// TestShutdownWaitTurnCost1801: one look of the wait over 1000 waited detached
// conns (the gate's walks), which the loop makes at most once per 10 ms.
func TestShutdownWaitTurnCost1801(t *testing.T) {
	const n = 1000
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	var budget atomic.Pointer[context.Context]
	budget.Store(&ctx)
	l := &Loop{drainBudget: &budget, detachWaiting: true, refuseRecv: true}
	for range n {
		l.liveConns = append(l.liveConns, waitedConn1801())
	}
	const turns = 200
	began := time.Now()
	for range turns {
		if !l.detachedWait() {
			t.Fatal("not waiting")
		}
	}
	look := time.Since(began) / turns
	l.detachWaitNext = 1 << 62
	began = time.Now()
	for range turns {
		if l.shutdownDue() {
			t.Fatal("due")
		}
	}
	paced := time.Since(began) / turns
	t.Logf("%d waited conns: %v per look, %v per turn between looks", n, look, paced)
	if look > 10*time.Millisecond {
		t.Errorf("a look takes %v, more than the 10 ms between two", look)
	}
}

// TestShutdownWaitFirstTurnClosesEveryIdleConn1801: the wait's first turn
// closes every idle conn, as phase 0 of shutdown does, not one pass of them
// (gateClosesPerPass), and leaves the waited one.
func TestShutdownWaitFirstTurnClosesEveryIdleConn1801(t *testing.T) {
	const idle = 3*gateClosesPerPass + 8
	l := newReapLoop(t)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	var budget atomic.Pointer[context.Context]
	budget.Store(&ctx)
	l.drainBudget = &budget
	add := func(cs *connState) {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fds[1]) })
		cs.fd = fds[0]
		l.conns[cs.fd] = cs
		l.addLiveConn(cs)
	}
	waited := waitedConn1801()
	add(waited)
	t.Cleanup(func() { _ = unix.Close(waited.fd) })
	for range idle {
		add(&connState{})
	}
	if !l.detachedWait() {
		t.Fatal("not waiting")
	}
	if n := len(l.liveConns); n != 1 || l.conns[waited.fd] != waited {
		t.Errorf("%d conns left after the first turn, want the waited one alone", n)
	}
}

// TestShutdownBudgetNeedsADeadline1801: only a live ctx with a deadline is a
// budget a detached request is waited for.
func TestShutdownBudgetNeedsADeadline1801(t *testing.T) {
	withDeadline, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	cancellable, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, over := context.WithTimeout(context.Background(), time.Minute)
	over()
	for _, row := range []struct {
		name string
		ctx  context.Context
		want bool
	}{{"deadline", withDeadline, true}, {"background", context.Background(), false},
		{"cancellable", cancellable, false}, {"done", done, false}} {
		var budget atomic.Pointer[context.Context]
		budget.Store(&row.ctx)
		x := &Loop{drainBudget: &budget}
		if got := x.budgetLive(); got != row.want {
			t.Errorf("%s: budget = %v, want %v", row.name, got, row.want)
		}
	}
}
