//go:build linux

package iouring

import (
	"context"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// asyncRoutes1573 serves /stuck and /slow on the async route (the connection's
// dispatch goroutine runs the handler, holding the connection's detachMu for as
// long as it runs) and everything else inline. /stuck waits for stuckRelease,
// /slow for slowRelease; each signals its start.
type asyncRoutes1573 struct {
	stuckStarted chan struct{}
	stuckRelease chan struct{}
	stuckOnce    sync.Once
	slowStarted  atomic.Int32
	slowRelease  chan struct{}
	slowOnce     sync.Once
}

func newAsyncRoutes1573() *asyncRoutes1573 {
	return &asyncRoutes1573{
		stuckStarted: make(chan struct{}, 4),
		stuckRelease: make(chan struct{}),
		slowRelease:  make(chan struct{}),
	}
}

func (h *asyncRoutes1573) releaseStuck() { h.stuckOnce.Do(func() { close(h.stuckRelease) }) }
func (h *asyncRoutes1573) releaseSlow()  { h.slowOnce.Do(func() { close(h.slowRelease) }) }

func (h *asyncRoutes1573) HandleStream(_ context.Context, s *stream.Stream) error {
	if s.ResponseWriter == nil {
		return nil
	}
	switch s.Path {
	case "/stuck":
		select {
		case h.stuckStarted <- struct{}{}:
		default:
		}
		<-h.stuckRelease
	case "/slow":
		h.slowStarted.Add(1)
		<-h.slowRelease
	}
	body := []byte("served")
	return s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", strconv.Itoa(len(body))}}, body)
}
func (h *asyncRoutes1573) RouteAsync(_, path string) bool { return path == "/stuck" || path == "/slow" }
func (h *asyncRoutes1573) HasAsyncRoutes() bool           { return true }

// readServed1573 reads from c until the response body "served" has arrived.
func readServed1573(c net.Conn, within time.Duration) error {
	_ = c.SetReadDeadline(time.Now().Add(within))
	var got []byte
	buf := make([]byte, 512)
	for !strings.Contains(string(got), "served") {
		n, err := c.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			return err
		}
	}
	return nil
}

// TestAbandonWhileShutdownWaitsOnAStuckAsyncHandler1573 forces the path of the
// round 8 read (H): with AsyncHandlers, a worker that entered ITS OWN shutdown
// before Abandon ran waits there, in the close loop, on the detachMu that a
// stuck async handler holds (runAsyncHandler holds it for the whole handler), and
// Abandon's walk finds connsClosing set and walks nothing. The connections the
// loop has not reached, whose clients are waiting, owe the kernel no op (their
// recv completed after the drain began refusing reads and was dropped without
// being re-armed), so endOwedOpsAtShutdown does not shut them either: they stay
// open, not shut, until the handler returns.
//
// The rig, on the worker thread through sendDrainSeam (the drain's per-iteration
// hook): R connections are established first (each answered once, so each is in
// the table below the later ones); S sends /stuck (async, stuck); the Listen
// context is cancelled (no Engine.Shutdown: the drain's end is its 250 ms floor,
// worker.go drainEnd). On the worker that owns S (the one whose hasPendingSends
// is true) the hook's first call sets refuseRecv, as the drain does past its
// floor, and releases the R clients to send a second request, which the worker
// reaps and drops (no re-arm); its second call holds the worker past the floor,
// so that the next check ends the drain and calls shutdown before any gate pass
// closes the idle connections. The shutdown seam holds the worker right after
// connsClosing; Abandon runs, returns; the seam is released.
//
// Asserted: the client of every connection sees the end of the stream within
// 1 s after Abandon returned (a reset or a close, not a hang), S's included, and
// no byte reaches S's client when its handler returns. Not exercised = FAIL: the
// gate never held a handler, the shutdown seam was never reached, or no
// connection of the worker owed no op at that point. Both tiers reach it.
func TestAbandonWhileShutdownWaitsOnAStuckAsyncHandler1573(t *testing.T) {
	abandonDuringStuckAsyncShutdown1573(t, false)
}

// TestAbandonAfterTheWorkerBlockedInItsShutdown1573 is the same rig with the
// worker-first order the first cell does not reach: the shutdown seam does not
// hold the worker, so it goes on, shuts the connections that owe an op, and
// BLOCKS in the close loop on the stuck handler's detachMu (lockDetachAtShutdown,
// seen on its stack); only then does Abandon run, so the mark rises while the
// worker is already blocked, after shutdown's entry shut had no mark to read. The
// connections that owe no op are shut by the watcher alone: with the watcher
// removed the cell fails. Not exercised = FAIL when the worker never blocked in
// the lock, or when the mark was already up before it did.
func TestAbandonAfterTheWorkerBlockedInItsShutdown1573(t *testing.T) {
	abandonDuringStuckAsyncShutdown1573(t, true)
}

// workerBlockedInDetachWait1573 reports whether a goroutine is inside
// lockDetachAtShutdown parked in a sync.Mutex.Lock.
func workerBlockedInDetachWait1573() bool {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "lockDetachAtShutdown(") &&
			(strings.Contains(g, "sync.(*Mutex).Lock") || strings.Contains(g, "sync.(*Mutex).lockSlow") ||
				strings.Contains(g, "[sync.Mutex.Lock")) {
			return true
		}
	}
	return false
}

func abandonDuringStuckAsyncShutdown1573(t *testing.T, workerFirst bool) {
	const nR = 12
	addr := freeAddr639(t)
	h := newAsyncRoutes1573()

	var wS atomic.Pointer[Worker] // the worker that owns S
	stage1 := make(chan struct{})
	var stage atomic.Int32
	hook := func(w *Worker) {
		if wp := wS.Load(); wp != nil && wp != w {
			return
		}
		if !w.hasPendingSends() { // not the worker whose async conn holds detachMu
			return
		}
		wS.CompareAndSwap(nil, w)
		switch stage.Add(1) {
		case 1:
			w.refuseRecv = true // what the drain sets past its floor
			close(stage1)
		case 2:
			time.Sleep(500 * time.Millisecond) // past the floor: the check after this ends the drain
		}
	}
	sendDrainSeam.Store(&hook)
	t.Cleanup(func() { sendDrainSeam.Store(nil) })

	var owesNothing atomic.Int32
	inShutdown := make(chan struct{})
	releaseShutdown := make(chan struct{})
	var relOnce sync.Once
	releaseShutdownOnce := func() { relOnce.Do(func() { close(releaseShutdown) }) }
	entry := func(w *Worker) {
		if w != wS.Load() {
			return
		}
		n := int32(0)
		for _, fd := range w.liveConns {
			if cs := w.conns[fd]; cs != nil && !cs.closing && !fdOwed(cs) && cs.detachMu != nil && cs.detachMu.TryLock() {
				cs.detachMu.Unlock()
				n++
			}
		}
		owesNothing.Store(n)
		close(inShutdown)
		if !workerFirst {
			<-releaseShutdown
		}
	}
	shutdownEntrySeam.Store(&entry)
	t.Cleanup(func() { shutdownEntrySeam.Store(nil) })

	release := func() { releaseShutdownOnce(); h.releaseStuck(); h.releaseSlow() }
	run := startRig1573(t, addr, h, rigOpts1573{waitAddr: true}, release)
	defer release()

	rs := make([]net.Conn, nR)
	for i := range rs {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("not exercised: dial R%d: %v", i, err)
		}
		rs[i] = c
		defer func() { _ = c.Close() }()
		if _, err := c.Write([]byte("GET /r HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatalf("not exercised: write R%d: %v", i, err)
		}
		if err := readServed1573(c, 3*time.Second); err != nil {
			t.Fatalf("not exercised: R%d not answered: %v", i, err)
		}
	}
	s, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("not exercised: dial S: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.Write([]byte("GET /stuck HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatalf("not exercised: write S: %v", err)
	}
	select {
	case <-h.stuckStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("not exercised: the /stuck handler never ran")
	}

	run.cancel()
	select {
	case <-stage1:
	case <-time.After(5 * time.Second):
		t.Fatal("not exercised: the worker that owns the stuck handler never reached its drain")
	}
	for i, c := range rs {
		if _, err := c.Write([]byte("GET /r2 HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatalf("not exercised: second request on R%d: %v", i, err)
		}
	}
	select {
	case <-inShutdown:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: the worker never entered its own shutdown")
	}
	if owesNothing.Load() < 1 {
		t.Fatalf("not exercised: no connection of the worker owed no op at its shutdown (the second requests were not dropped)")
	}

	if workerFirst {
		// The worker goes on from the seam and blocks on S's lock; the mark must
		// still be down when it does, and rise only after.
		blocked := false
		for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(2 * time.Millisecond) {
			if workerBlockedInDetachWait1573() {
				blocked = true
				break
			}
		}
		if !blocked {
			t.Fatal("not exercised: the worker never blocked in the close loop's detachMu wait")
		}
		if wS.Load().abandoned.Load() {
			t.Fatal("not exercised: Abandon had already run before the worker blocked in the lock")
		}
	}
	run.e.Abandon()
	releaseShutdownOnce()

	// Start has returned: every connection's client sees the end of the stream
	// within a second (all read at once, against one deadline).
	deadline := time.Now().Add(time.Second)
	type end struct {
		got  []byte
		open bool
	}
	ends := make([]end, nR+1)
	var rwg sync.WaitGroup
	for i, c := range append(append([]net.Conn(nil), rs...), s) {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			_ = c.SetReadDeadline(deadline)
			b, err := io.ReadAll(c)
			ne, ok := err.(net.Error)
			ends[i] = end{got: b, open: ok && ne.Timeout()}
		}()
	}
	rwg.Wait()
	open := 0
	for i, e := range ends {
		if !e.open {
			continue
		}
		open++
		if i < nR {
			t.Errorf("R%d: the connection was left open: no end of stream or reset within 1 s of Abandon's return", i)
		} else {
			t.Errorf("S: the stuck handler's connection was left open: no end of stream or reset within 1 s of Abandon's return")
		}
	}
	sGot := ends[nR].got
	h.releaseStuck()
	h.releaseSlow()
	_ = s.SetReadDeadline(time.Now().Add(2 * time.Second))
	rest, _ := io.ReadAll(s)
	if _, err := run.stopped(); err != nil {
		t.Errorf("Listen returned %v", err)
	}
	t.Logf("%s: %d connection(s) owed no op at the worker's shutdown; %d left open after Abandon; S read %d+%d bytes", describeEngine896(run.e), owesNothing.Load(), open, len(sGot), len(rest))
	if len(sGot)+len(rest) != 0 {
		t.Errorf("%d bytes reached the client of the stuck handler's connection after Abandon returned: %q%q", len(sGot)+len(rest), sGot, rest)
	}
}

// TestGracefulShutdownLetsAsyncHandlersFinish1573 is the other side of the
// round 11 change: a graceful shutdown before its deadline, with no Abandon,
// still lets async handlers in flight finish their responses. Eight connections
// send /slow; Engine.Shutdown is given a 5 s budget and Listen's context is
// cancelled, so each worker's drain waits for the handlers (hasPendingSends
// sees the detachMu a running handler holds, so the drain is not done and the
// sockets stay open); the handlers are released after the 250 ms floor, so that
// the responses of several handlers on one worker, not only the first, are
// written while the workers are already shutting down. Every client must
// receive its full response. It must pass before and after the change, which shuts connections
// early only once Abandon has run.
func TestGracefulShutdownLetsAsyncHandlersFinish1573(t *testing.T) {
	const n = 8
	addr := freeAddr639(t)
	h := newAsyncRoutes1573()
	release := func() { h.releaseStuck(); h.releaseSlow() }
	run := startRig1573(t, addr, h, rigOpts1573{waitAddr: true}, release)
	defer release()

	cs := make([]net.Conn, n)
	for i := range cs {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("not exercised: dial %d: %v", i, err)
		}
		cs[i] = c
		defer func() { _ = c.Close() }()
		if _, err := c.Write([]byte("GET /slow HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatalf("not exercised: write %d: %v", i, err)
		}
	}
	for dl := time.Now().Add(5 * time.Second); h.slowStarted.Load() < n; {
		if time.Now().After(dl) {
			t.Fatalf("not exercised: %d of %d /slow handlers started", h.slowStarted.Load(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	_ = run.e.Shutdown(sctx)
	run.cancel()
	time.Sleep(700 * time.Millisecond) // past the floor: the drains wait on the handlers
	h.releaseSlow()
	for i, c := range cs {
		if err := readServed1573(c, 3*time.Second); err != nil {
			t.Errorf("connection %d: its handler's response did not reach it in a graceful shutdown: %v", i, err)
		}
	}
	if _, err := run.stopped(); err != nil {
		t.Errorf("Listen returned %v", err)
	}
}
