//go:build linux

package iouring

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/drainclock"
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
		t.Fatalf("io_uring engine unavailable: %v", err)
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
	for i := range e.NumWorkers() {
		l := e.workers[i]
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
				for _, lfd := range l.liveConns {
					if cs := l.conns[lfd]; cs != nil && cs.detachMu != nil && cs.h1State != nil && cs.h1State.Detached.Load() {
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
	cs := &connState{detected: true, detachMu: &sync.Mutex{}, h1State: conn.NewH1State()}
	cs.protocol.Store(int32(engine.HTTP1))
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
		{"h2", func(cs *connState) { cs.protocol.Store(int32(engine.H2C)) }, false},
		{"closed", func(cs *connState) { cs.writeEnded.Store(true) }, false},
		{"closing behind a response", func(cs *connState) { cs.closing = true }, false},
		{"close asked, not run", func(cs *connState) { cs.asyncClosed.Store(true) }, true},
		{"lingering", func(cs *connState) { cs.linger = lingerActive }, false},
	} {
		cs := waitedConn1801()
		row.mut(cs)
		if got := waitedDetached(cs); got != row.want {
			t.Errorf("%s: waited = %v, want %v", row.name, got, row.want)
		}
	}
}

// TestShutdownWaitTurnCost1801: one look of the wait over 1000 waited detached
// conns, which the worker makes at most once per 10 ms.
func TestShutdownWaitTurnCost1801(t *testing.T) {
	const n = 1000
	w := waitWorker1801(t)
	for fd := range n {
		w.conns[fd] = waitedConn1801()
		w.liveConns = append(w.liveConns, fd)
	}
	const turns = 200
	began := time.Now()
	for i := range turns {
		if !w.detachedWait(int64(i+1) * int64(h2PoolDrainPoll) * 2) {
			t.Fatal("not waiting")
		}
		// The caller's paced gate.
		w.detach.stopNext = 0
		w.stopDetachedProducers()
		w.closeIdleH1()
	}
	look := time.Since(began) / turns
	w.detach.waitNext = 1 << 62
	began = time.Now()
	for range turns {
		if !w.detachedWait(1) {
			t.Fatal("not waiting")
		}
	}
	paced := time.Since(began) / turns
	t.Logf("%d waited conns: %v per look, %v per turn between looks", n, look, paced)
	if look > 10*time.Millisecond {
		t.Errorf("a look takes %v, more than the 10 ms between two", look)
	}
}

// waitWorker1801 is a hand-built worker in a wait whose first turn is done,
// with a live budget.
func waitWorker1801(t *testing.T) *Worker {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(stop)
	budget := new(atomic.Pointer[context.Context])
	budget.Store(&ctx)
	return &Worker{drainBudget: budget, conns: make([]*connState, 2048), listenFD: -1,
		detach: &detachState{}, gateSwept: true, refuseRecv: true}
}

// TestShutdownDrainIsRestampedOnce1801: the drain's clock is restamped when the
// wait ends, once: a second wait that ends does not move it again, and a wait
// that ends with the budget does not move it at all.
func TestShutdownDrainIsRestampedOnce1801(t *testing.T) {
	w := waitWorker1801(t)
	w.shutdownDrainStart = 1
	a, b := waitedConn1801(), waitedConn1801()
	w.conns[3], w.liveConns = a, []int{3}
	step := int64(h2PoolDrainPoll) * 2
	mark := func(cs *connState) { cs.h1State.IdleDeadlineNs.Store(stream.IdleDeadlineCloseWhenSent) }
	if !w.detachedWait(step) || w.shutdownDrainStart != 1 {
		t.Fatalf("waiting: start %d", w.shutdownDrainStart)
	}
	mark(a)
	if w.detachedWait(2*step) || w.shutdownDrainStart != 2*step {
		t.Fatalf("after the first wait: start %d, want %d", w.shutdownDrainStart, 2*step)
	}
	w.conns[4], w.liveConns = b, []int{3, 4}
	if !w.detachedWait(3 * step) {
		t.Fatal("a second waited conn was not waited for")
	}
	mark(b)
	if w.detachedWait(4*step) || w.shutdownDrainStart != 2*step {
		t.Errorf("after the second wait: start %d, want it left at %d", w.shutdownDrainStart, 2*step)
	}

	w = waitWorker1801(t)
	w.shutdownDrainStart = 1
	w.conns[3], w.liveConns = waitedConn1801(), []int{3}
	if !w.detachedWait(step) {
		t.Fatal("not waiting")
	}
	done, stop := context.WithCancel(context.Background())
	stop()
	w.drainBudget.Store(&done)
	if w.detachedWait(2*step) || w.shutdownDrainStart != 1 {
		t.Errorf("at the budget: start %d, want it left at 1", w.shutdownDrainStart)
	}
}

// TestShutdownLateRestampStaysInTheBudget1801: a wait that ends less than the
// drain's floor before the budget's deadline does not move the drain's end past
// it.
func TestShutdownLateRestampStaysInTheBudget1801(t *testing.T) {
	w := waitWorker1801(t)
	deadline := time.Now().Add(time.Minute)
	ctx, stop := context.WithDeadline(context.Background(), deadline)
	defer stop()
	w.drainBudget.Store(&ctx)
	at := drainclock.At(deadline)
	w.shutdownDrainStart = at - int64(2*time.Second)
	a := waitedConn1801()
	w.conns[3], w.liveConns = a, []int{3}
	if !w.detachedWait(at - int64(time.Second)) {
		t.Fatal("not waiting")
	}
	a.h1State.IdleDeadlineNs.Store(stream.IdleDeadlineCloseWhenSent)
	if w.detachedWait(at - int64(100*time.Millisecond)) {
		t.Fatal("still waiting")
	}
	end, bounded := w.drainEnd(w.shutdownDrainStart, shutdownSendDrainNanos)
	// drainclock.At reads the clocks at each call, so the deadline on its scale
	// moves by a little between the two reads.
	if !bounded || end > at+int64(time.Millisecond) {
		t.Errorf("the drain ends %v past the budget (bounded %v)", time.Duration(end-at), bounded)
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
		x := &Worker{drainBudget: &budget}
		if got := x.budgetLive(); got != row.want {
			t.Errorf("%s: budget = %v, want %v", row.name, got, row.want)
		}
	}
}

// TestShutdownRunningHandlerCountsOnlyPastTheFloor1801: in the drain's first
// 250 ms a conn whose dispatch goroutine runs a handler that has not detached
// does not start the wait; a held lock of any other holder does, and so does
// that conn once the 250 ms are over.
func TestShutdownRunningHandlerCountsOnlyPastTheFloor1801(t *testing.T) {
	const start = int64(time.Second)
	early, late := start+shutdownSendDrainNanos/2, start+shutdownSendDrainNanos+1
	for _, row := range []struct {
		name  string
		mut   func(*connState)
		early bool // waited for inside the floor
	}{
		{"handler running, not detached", func(cs *connState) { cs.asyncRun = true }, false},
		{"handler running after its Detach", func(cs *connState) { cs.asyncRun, cs.asyncDetachUnlocked = true, true }, true},
		{"goroutine parked", func(cs *connState) { cs.asyncRun, cs.asyncParked = true, true }, true},
		{"no dispatch goroutine", func(*connState) {}, true},
	} {
		for _, at := range []int64{early, late} {
			w := waitWorker1801(t)
			w.detach = nil
			w.shutdownDrainStart = start
			cs := waitedConn1801()
			row.mut(cs)
			cs.detachMu.Lock()
			w.conns[3], w.liveConns = cs, []int{3}
			want := row.early || at == late
			if got := w.detachedWait(at); got != want {
				t.Errorf("%s, %v into the drain: waited = %v, want %v", row.name, time.Duration(at-start), got, want)
			}
		}
	}
}
