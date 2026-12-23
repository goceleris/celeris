//go:build linux

package iouring

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// rigOpts1573 shapes startRig1573.
type rigOpts1573 struct {
	disableDeferAccept bool // the listener has no TCP_DEFER_ACCEPT: a connection is accepted at its handshake
	waitAddr           bool // return once Engine.Addr is published (false: Listen is held before that)
}

// startRig1573 starts an io_uring engine on addr (two workers, every route
// inline) like startHold896, with the options above.
func startRig1573(t *testing.T, addr string, h stream.Handler, o rigOpts1573, release func()) *engineRun896 {
	t.Helper()
	var run *engineRun896
	_, _, err := retryRingENOMEM(func() error {
		e, err := New(resource.Config{
			Addr:               addr,
			Engine:             engine.IOUring,
			Protocol:           engine.Auto,
			AsyncHandlers:      true,
			DisableDeferAccept: o.disableDeferAccept,
			Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
			Resources:          resource.Resources{Workers: 2},
		}, h)
		if err != nil {
			skipOrFail656(t, "New: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done, returned := listenAsync896(ctx, e)
		run = &engineRun896{e: e, cancel: cancel, done: done, returned: returned}
		if !o.waitAddr {
			return nil
		}
		for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); {
			if e.Addr() != nil {
				return nil
			}
			select {
			case lerr := <-done:
				cancel()
				return lerr
			case <-time.After(time.Millisecond):
			}
		}
		cancel()
		<-done
		t.Fatalf("engine on %s never published an address", addr)
		return nil
	})
	if err != nil {
		if ioUringUnavailable639(err) {
			skipUnlessIOUringUnusable(t, err)
		}
		t.Fatalf("engine start on %s: %v", addr, err)
	}
	run.reapAtCleanup(t, release)
	return run
}

// TestAbandonDuringListenStart1573 forces the window of the reader's finding 1:
// every worker is ready and serving, Listen has not yet published e.workers and
// the address, and the shutdown has run out of time, so Abandon runs inside the
// gap. It used to find no workers and an unpublished address, mark nobody, shut
// nothing and return: Start returned with its listeners open and its workers
// unmarked, which then served on (a worker stuck in a handler goes on through its
// batch and its connections' bytes reach their clients). The port is fixed, so
// Listen holds no port and nothing else stops it.
//
// A worker is held in a handler (the gate); 23 more connections send their
// requests into the rings; the context is cancelled and Shutdown is given an
// expired one; Abandon runs. Asserted: no listener accepts on the port once
// Abandon has returned; zero bytes at every connection whose handler started
// after Abandon returned (the late ones, counted in the log; not exercised when
// the gate never held a handler); every connection ends.
func TestAbandonDuringListenStart1573(t *testing.T) {
	const k = 24
	addr := freeAddr639(t) // a fixed port: no hold
	h := &midBatchHandler1573{
		gateStarted: make(chan struct{}), gateOpen: make(chan struct{}),
		blockStarted: make(chan struct{}), blockRelease: make(chan struct{}),
		late: make(map[int]bool),
	}
	inGap := make(chan struct{})
	releaseGap := make(chan struct{})
	var gapOnce sync.Once
	releaseGapOnce := func() { gapOnce.Do(func() { close(releaseGap) }) }
	seam := func() {
		close(inGap)
		<-releaseGap
	}
	listenGapSeam.Store(&seam)
	t.Cleanup(func() { listenGapSeam.Store(nil) })

	release := func() { releaseGapOnce(); h.releaseBlock(); h.openGate() }
	run := startRig1573(t, addr, h, rigOpts1573{}, release)
	defer release()

	select {
	case <-inGap:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: Listen never reached the gap (every worker ready, nothing published)")
	}
	if run.e.Addr() != nil {
		t.Fatal("not exercised: the address was published inside the gap")
	}

	conns := make([]net.Conn, k)
	for i := range conns {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("not exercised: dial %d: %v", i, err)
		}
		conns[i] = c
		defer func() { _ = c.Close() }()
	}
	send := func(i int) {
		if _, err := conns[i].Write([]byte("GET /g/" + strconv.Itoa(i) + " HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatalf("not exercised: write %d: %v", i, err)
		}
	}
	send(0)
	select {
	case <-h.gateStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("not exercised: the gate handler never ran")
	}
	for i := 1; i < k; i++ {
		send(i)
	}
	time.Sleep(300 * time.Millisecond) // the requests complete into the CQ rings

	// The shutdown begins and runs out of time inside the gap.
	ectx, ecancel := context.WithTimeout(context.Background(), 0)
	defer ecancel()
	_ = run.e.Shutdown(ectx)
	run.cancel()
	time.Sleep(100 * time.Millisecond)
	run.e.Abandon()
	h.returned.Store(true)

	// Start has returned: this server has no listener.
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Errorf("a listener still accepts on %s after Abandon returned (Listen had not published its workers)", addr)
	}

	release() // the gap, then the held handler
	var bytesLate, timeouts int
	var lateConns []int
	got := make([]string, k)
	for i, c := range conns {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		b, err := io.ReadAll(c)
		got[i] = string(b)
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			timeouts++
		}
	}
	if _, err := run.stopped(); err != nil {
		t.Errorf("Listen returned %v", err)
	}
	h.mu.Lock()
	for i := range h.late {
		lateConns = append(lateConns, i)
		bytesLate += len(got[i])
	}
	h.mu.Unlock()
	t.Logf("%s: %d connections; %d handler(s) started after Abandon returned (connections %v); %d byte(s) at those clients; %d connection(s) left open",
		describeEngine896(run.e), k, len(lateConns), lateConns, bytesLate, timeouts)
	if bytesLate != 0 {
		t.Errorf("%d bytes reached clients whose handlers started after Abandon returned", bytesLate)
	}
	if timeouts != 0 {
		t.Errorf("%d connection(s) were left open: no end of stream or reset within 3 s", timeouts)
	}
}

// pauseRouteHandler1573 serves every route inline and counts the handlers of
// /pq that start after the test says Abandon has returned.
type pauseRouteHandler1573 struct {
	returned atomic.Bool
	late     atomic.Int64
}

func (h *pauseRouteHandler1573) HandleStream(_ context.Context, s *stream.Stream) error {
	if s.ResponseWriter == nil {
		return nil
	}
	if s.Path == "/pq" && h.returned.Load() {
		h.late.Add(1)
	}
	body := []byte("served")
	return s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", strconv.Itoa(len(body))}}, body)
}
func (h *pauseRouteHandler1573) RouteAsync(_, _ string) bool { return false }
func (h *pauseRouteHandler1573) HasAsyncRoutes() bool        { return false }

// TestAbandonDuringThePausePass1573 forces the window of the reader's finding 2
// on io_uring: a worker closes its listener for a pause (closeListenerAfterDrain)
// and takes the connections still in its accept queue (acceptQueuedOnPause)
// with accept4; Abandon runs between an accept4 and the registration. The pass
// used to read no mark, so the connection was registered, its recv submitted by
// the same iteration's wait, and its handler started after Start had returned.
//
// The listener has no TCP_DEFER_ACCEPT, so a connection is accepted at its
// handshake. The worker is held at the entry of cancelAccept (cancelAcceptSeam);
// connection 1 connects (the single-shot accept of the base tier takes it:
// no request, so no handler), connection 2 connects and sends its request and
// stays in the queue; the worker is released; its pass takes connection 2 and
// the pass seam holds it before the registration; the context is cancelled and
// Abandon runs; the pass is released. Asserted: no /pq handler starts after
// Abandon returned, zero bytes, and the connection ends. At the high tier the
// multishot accept takes the queue at the cancel's ring enter, the pass finds it
// empty and is not reached: logged, not failed.
func TestAbandonDuringThePausePass1573(t *testing.T) {
	addr := freeAddr639(t)
	h := &pauseRouteHandler1573{}

	inCancel := make(chan struct{})
	releaseCancel := make(chan struct{})
	var cancelOnce, releaseCancelOnce sync.Once
	setCancelAcceptSeam1229(t, func(_ *Worker, _ int) {
		first := false
		cancelOnce.Do(func() { first = true })
		if first {
			close(inCancel)
			<-releaseCancel
		}
	})
	inPass := make(chan struct{})
	releasePass := make(chan struct{})
	var passOnce, releasePassOnce sync.Once
	passSeam := func() {
		first := false
		passOnce.Do(func() { first = true })
		if first {
			close(inPass)
			<-releasePass
		}
	}
	acceptPauseSeam.Store(&passSeam)
	t.Cleanup(func() { acceptPauseSeam.Store(nil) })

	release := func() {
		releaseCancelOnce.Do(func() { close(releaseCancel) })
		releasePassOnce.Do(func() { close(releasePass) })
	}
	run := startRig1573(t, addr, h, rigOpts1573{disableDeferAccept: true, waitAddr: true}, release)
	defer release()

	run.e.BeginPauseAccept()
	select {
	case <-inCancel:
	case <-time.After(5 * time.Second):
		t.Fatal("not exercised: no worker reached the pause's cancelAccept")
	}
	time.Sleep(100 * time.Millisecond)

	x1, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("not exercised: dial 1: %v", err)
	}
	defer func() { _ = x1.Close() }()
	time.Sleep(150 * time.Millisecond) // the armed accept takes it (base tier)
	x2, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("not exercised: dial 2: %v", err)
	}
	defer func() { _ = x2.Close() }()
	if _, err := x2.Write([]byte("GET /pq HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatalf("not exercised: write: %v", err)
	}
	time.Sleep(150 * time.Millisecond)

	releaseCancelOnce.Do(func() { close(releaseCancel) })
	select {
	case <-inPass:
	case <-time.After(3 * time.Second):
		if tier := describeEngine896(run.e); tier != "tier=base workers=2" {
			t.Logf("%s: the pause's pass took nothing (the queue was taken at the cancel's ring enter): not exercised at this tier", tier)
			return
		}
		t.Fatal("not exercised: the pause's accept pass took no connection at the base tier")
	}

	run.cancel()
	time.Sleep(100 * time.Millisecond)
	run.e.Abandon()
	h.returned.Store(true)
	releasePassOnce.Do(func() { close(releasePass) })

	_ = x2.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, rerr := io.ReadAll(x2)
	if _, err := run.stopped(); err != nil {
		t.Errorf("Listen returned %v", err)
	}
	t.Logf("%s: client read %d bytes %q (err %v); %d /pq handler(s) started after Abandon returned",
		describeEngine896(run.e), len(got), got, rerr, h.late.Load())
	if n := h.late.Load(); n != 0 {
		t.Errorf("%d handler(s) started for a connection the pause's pass accepted while Abandon ran, after Abandon had returned", n)
	}
	if len(got) != 0 {
		t.Errorf("%d bytes reached the client of a connection the pause's pass accepted while Abandon ran: %q", len(got), got)
	}
	if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
		t.Errorf("the connection was left open: no end of stream or reset within 3 s")
	}
}
