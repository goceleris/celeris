//go:build linux

package epoll

import (
	"bufio"
	"fmt"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/resource"
)

// celeris#364 on epoll: a conn promoted to its dispatch goroutine by a route
// goes back to inline dispatch, at the goroutine's first park with nothing
// queued, once the route's promotion has expired (serveAsync). One test per
// interleaving of that change; the rig is in async_revert_rig_linux_test.go.
// Each runs under -race and is repeated (-count=20 in the PR).

// TestRevertReturnsConnToInlineAtItsFirstGap is the conn-level assertion of the
// revert, on the engine alone: a promoted conn whose route has expired is
// inline again after its first request (the first park), pays no hand-off from
// then on, and is promoted again, once, when the route is promoted again.
func TestRevertReturnsConnToInlineAtItsFirstGap(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	c := r.dial()
	r.promote(c)
	r.getFed(c, "/r/p")
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want 1", got)
	}
	r.settle(c)
	if r.handoffsOf(c) < 2 {
		t.Fatalf("hand-offs = %d after three requests on a promoted conn, want at least 2", r.handoffsOf(c))
	}

	cs := r.revertCycle(c)
	if p, run := connPromotedRunning(cs); p || run {
		t.Fatalf("after the revert asyncPromoted=%v asyncRun=%v, want both false", p, run)
	}
	h0 := r.handoffsOf(c)
	for i := 0; i < 20; i++ {
		c.get(fmt.Sprintf("/r/inline%d", i))
	}
	if got := r.handoffsOf(c); got != h0 {
		t.Fatalf("hand-offs rose from %d to %d on a reverted conn: it still pays the dispatch", h0, got)
	}
	if got := r.reverts.Load(); got != 1 {
		t.Fatalf("reverts = %d, want 1", got)
	}

	// The route is promoted again: the reverted conn promotes again, once, and
	// a conn that is promoted does not promote again.
	r.h.async.Store(true)
	for i := 0; i < 6; i++ {
		r.getFed(c, fmt.Sprintf("/r/again%d", i))
	}
	r.settle(c)
	if got := r.promotions(); got != 2 {
		t.Fatalf("AsyncPromotedConns = %d after the route promoted again, want 2", got)
	}
	if r.handoffsOf(c) <= h0 {
		t.Fatalf("hand-offs did not rise after the re-promotion")
	}
	if got := r.reverts.Load(); got != 1 {
		t.Fatalf("reverts = %d after the re-promotion, want 1", got)
	}
}

// TestRevertWaitsForQueuedOutput is interleavings (i) and (v): a response the
// kernel has not taken whole is the loop's (a partial write: the dirty list,
// EPOLLOUT armed), and the conn does not revert while it is queued. A client
// that reads nothing holds 16 MiB in the engine; the conn reverts only at a
// park after the response has gone out, and the response arrives whole and in
// order on both sides of it.
func TestRevertWaitsForQueuedOutput(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	small := 4096
	c := r.dialWith(&small)
	r.promote(c)
	cs := r.lastConn()

	r.h.async.Store(false)
	c.fed++ // the /r/big request is fed to the goroutine
	c.send(revertReq("/r/big"))
	waitFor(t, "the response to be queued", func() bool {
		cs.detachMu.Lock()
		defer cs.detachMu.Unlock()
		return csWritePending(cs)
	})
	r.noRevertFor(300*time.Millisecond, "while 16 MiB of response is queued")
	if p, run := connPromotedRunning(cs); !p || !run {
		t.Fatalf("while output is queued asyncPromoted=%v asyncRun=%v, want both true", p, run)
	}

	// Drain it, byte for byte.
	body, err := c.read()
	if err != nil {
		t.Fatalf("reading the big response: %v", err)
	}
	if len(body) != revertBigLen {
		t.Fatalf("big response is %d bytes, want %d", len(body), revertBigLen)
	}
	for i := 0; i < len(body); i++ {
		if body[i] != revertByte(i) {
			t.Fatalf("big response differs at byte %d", i)
		}
	}
	r.noRevertFor(100*time.Millisecond, "right after the drain: the goroutine has not parked again")

	// The next request ends at a park with nothing queued: the revert.
	r.getFed(c, "/r/after")
	r.waitReverted()
	r.settle(c)
	h0 := r.handoffsOf(c)
	c.get("/r/inline")
	if r.handoffsOf(c) != h0 {
		t.Fatal("the reverted conn was handed to a goroutine")
	}
}

// TestRevertSkipsADetachedConn is interleaving (ii-a): a WebSocket or SSE conn
// is shuttled by its dispatch goroutine for its life. The route has expired
// when the conn detaches, so every other condition for a revert holds at the
// goroutine's next park, and it does not revert. A plain conn on the same rig
// reverts, which is the control that the hook sees reverts.
func TestRevertSkipsADetachedConn(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	d := r.dial()
	r.promote(d)
	csD := r.lastConn()
	r.h.async.Store(false)
	d.send(revertReq("/r/det"))
	if body, err := d.read(); err != nil || body != "det" {
		t.Fatalf("detaching request: %q, %v", body, err)
	}
	r.noRevertFor(300*time.Millisecond, "a detached conn")
	if p, run := connPromotedRunning(csD); !p || !run {
		t.Fatalf("detached conn: asyncPromoted=%v asyncRun=%v, want both true", p, run)
	}

	p := r.dial()
	r.promote(p)
	if cs := r.revertCycle(p); cs == csD {
		t.Fatal("the detached conn reverted")
	}
	if got := r.reverts.Load(); got != 1 {
		t.Fatalf("reverts = %d, want 1 (the plain conn only)", got)
	}
}

// TestRevertAndHijack is interleaving (ii-b): a hijack on a promoted conn is
// made on its goroutine, which leaves through its error path and never
// reaches the park (no revert); on a reverted conn it is inline, and the conn
// is not pooled (see TestDispatchedConnIsNeverPooled for the stale entry).
func TestRevertAndHijack(t *testing.T) {
	r := newRevertRig(t, 2, nil)

	a := r.dial()
	r.promote(a)
	r.h.async.Store(false)
	a.send(revertReq("/r/hj"))
	if body, err := a.read(); err != nil || body != "hj" {
		t.Fatalf("off-thread hijack: %q, %v", body, err)
	}
	r.noRevertFor(200*time.Millisecond, "a hijacked conn")

	b := r.dial()
	r.promote(b)
	r.revertCycle(b)
	b.send(revertReq("/r/hj"))
	if body, err := b.read(); err != nil || body != "hj" {
		t.Fatalf("inline hijack after a revert: %q, %v", body, err)
	}
	if got := r.h.hijacked.Load(); got != 2 {
		t.Fatalf("hijacks = %d, want 2", got)
	}
	// The loop still serves: a hijack must not have taken the loop's state
	// with it.
	z := r.dial()
	z.get("/r/z")
}

// TestRevertWithARoutePromotedAgain is interleaving (iii): the route is
// promoted again between the goroutine's decision to revert and the flip. The
// decision is a hint and the flip does not depend on the route, so the conn
// reverts, its next request is handed to a new goroutine by the inline gate,
// and that is one flap: promotions are reverts plus one, and with the route
// promoted the conn does not revert again.
func TestRevertWithARoutePromotedAgain(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	c := r.dial()
	r.promote(c)

	var windows atomic.Int64
	window := func(*connState) {
		windows.Add(1)
		r.h.async.Store(true) // the route is promoted again, after the check
	}
	testHookRevertWindow.Store(&window)

	r.h.async.Store(false)
	c.get("/r/x")
	r.waitReverted()
	if windows.Load() != 1 {
		t.Fatalf("revert window ran %d times, want 1", windows.Load())
	}
	for i := 0; i < 8; i++ {
		c.get(fmt.Sprintf("/r/y%d", i))
	}
	if got, want := r.promotions(), uint64(r.reverts.Load())+1; got != want {
		t.Fatalf("promotions = %d, reverts = %d: want promotions = reverts + 1", got, r.reverts.Load())
	}
	if r.reverts.Load() != 1 {
		t.Fatalf("reverts = %d, want 1: one flap", r.reverts.Load())
	}
	cs := r.lastConn()
	if p, run := connPromotedRunning(cs); !p || !run {
		t.Fatalf("after the flap asyncPromoted=%v asyncRun=%v, want both true", p, run)
	}
}

// TestRevertWithBytesReadWhilePromoted is interleaving (iv), the bytes the loop
// holds across the flip: the loop thread has read a pipelined burst, found the
// conn promoted, and is about to queue it for the goroutine, which is at the
// same moment reverting the conn. The loop reads the flag again under
// asyncInMu, finds it clear, and serves the burst inline: three responses, in
// order, none lost. Without that second read the bytes are queued, a goroutine
// is spawned for them on a conn that is inline, and the loop's next read
// serves the conn a second time.
func TestRevertWithBytesReadWhilePromoted(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	c := r.dial()
	r.promote(c)

	atWindow := make(chan struct{})
	atGate := make(chan struct{})
	reverted := make(chan struct{})
	var revertedOnce sync.Once
	onReverted := func(*connState) { revertedOnce.Do(func() { close(reverted) }) }
	r.onReverted.Store(&onReverted)
	var gateOnce, windowOnce sync.Once
	var gateArmed atomic.Bool
	window := func(*connState) {
		windowOnce.Do(func() {
			close(atWindow)
			select {
			case <-atGate: // the loop is at the gate: let the flip go
			case <-time.After(5 * time.Second):
			}
		})
	}
	gate := func(int, *connState) {
		if !gateArmed.Load() {
			return
		}
		gateOnce.Do(func() {
			close(atGate)
			// Hold the loop here until the goroutine has reverted the conn.
			select {
			case <-reverted:
			case <-time.After(5 * time.Second):
			}
		})
	}
	testHookRevertWindow.Store(&window)
	testHookFeedGate.Store(&gate)

	r.h.async.Store(false)
	c.fed++ // /r/x is fed to the goroutine
	c.send(revertReq("/r/x"))
	<-atWindow // the goroutine has answered and decided to revert
	body, err := c.read()
	if err != nil || body != "/r/x" {
		t.Fatalf("first response: %q, %v", body, err)
	}
	r.settle(c) // the hook of /r/x is counted before the burst is sent
	gateArmed.Store(true)
	h0 := r.handoffsOf(c)
	c.send(revertReq("/r/1") + revertReq("/r/2") + revertReq("/r/3"))
	for _, want := range []string{"/r/1", "/r/2", "/r/3"} {
		got, err := c.read()
		if err != nil || got != want {
			t.Fatalf("pipelined response: got %q (%v), want %q", got, err, want)
		}
	}
	if r.reverts.Load() != 1 {
		t.Fatalf("reverts = %d, want 1", r.reverts.Load())
	}
	if got := r.handoffsOf(c); got != h0 {
		t.Fatalf("the burst was handed to a goroutine (%d hand-offs after the gate, %d before)", got, h0)
	}
	if p, run := connPromotedRunning(r.lastConn()); p || run {
		t.Fatalf("after the burst asyncPromoted=%v asyncRun=%v, want both false: the conn is inline", p, run)
	}
}

// TestRevertWithPipelinedRequestsQueued is interleaving (iv), the queue: while
// the goroutine runs a request, the next two arrive and are queued. A revert
// needs an empty queue, so the conn reverts only after all three are
// answered, and the responses are in order.
func TestRevertWithPipelinedRequestsQueued(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	c := r.dial()
	r.promote(c)

	release := make(chan struct{})
	r.h.holdRelease.Store(&release)
	var servedAtRevert atomic.Int64
	rev := func(*connState) { servedAtRevert.Store(r.h.served.Load()) }
	r.onReverted.Store(&rev)

	served0 := r.h.served.Load()
	r.h.async.Store(false)
	c.send(revertReq("/r/hold"))
	<-r.h.holdEntered
	queued := revertReq("/r/2") + revertReq("/r/3")
	c.send(queued)
	// Wait until the loop has queued the two behind the held request.
	cs := r.lastConn()
	waitFor(t, "the loop to queue the two requests", func() bool {
		cs.asyncInMu.Lock()
		defer cs.asyncInMu.Unlock()
		return len(cs.asyncInBuf) >= len(queued)
	})
	close(release)
	for _, want := range []string{"held", "/r/2", "/r/3"} {
		got, err := c.read()
		if err != nil || got != want {
			t.Fatalf("response: got %q (%v), want %q", got, err, want)
		}
	}
	waitFor(t, "the revert", func() bool { return servedAtRevert.Load() != 0 })
	if got := servedAtRevert.Load() - served0; got != 3 {
		t.Fatalf("the conn reverted with %d of 3 requests answered", got)
	}
}

// TestRevertWaitsForTheRestOfARequest is interleaving (iv), the parser: a
// request that arrives in two reads leaves the head in the conn's parser, and
// a conn does not revert mid-request however long the route has been
// expired. The whole request is answered, byte-exact, and the conn reverts at
// the park after it.
func TestRevertWaitsForTheRestOfARequest(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	c := r.dial()
	r.promote(c)
	r.h.async.Store(false)

	// Head of a request with a body, then the body in a second write.
	c.send("POST /r/body HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n01234")
	r.noRevertFor(200*time.Millisecond, "a request half received")
	c.send("56789")
	if got, err := c.read(); err != nil || got != "/r/body" {
		t.Fatalf("response: %q, %v", got, err)
	}
	// The park after the request is the first with the parser empty.
	r.waitReverted()
	c.get("/r/inline")
}

// TestRevertAndCloseWinsTheRace is interleaving (vi), a close that comes
// before the flip: the peer resets the conn while its goroutine has decided to
// revert and not taken the lock. The close runs on the loop, finds nothing
// running (the goroutine is between requests), and closes the conn; the
// goroutine finds asyncClosed under the lock and leaves through the closed
// exit: no revert, one OnDisconnect.
func TestRevertAndCloseWinsTheRace(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	c := r.dial()
	r.promote(c)

	atWindow := make(chan struct{})
	proceed := make(chan struct{})
	var once sync.Once
	window := func(*connState) {
		once.Do(func() {
			close(atWindow)
			select {
			case <-proceed:
			case <-time.After(10 * time.Second):
			}
		})
	}
	testHookRevertWindow.Store(&window)

	r.h.async.Store(false)
	c.send(revertReq("/r/x"))
	<-atWindow
	d0 := r.disconnects.Load()
	c.rst()
	waitFor(t, "the loop to close the conn", func() bool { return r.disconnects.Load() > d0 })
	close(proceed)
	r.noRevertFor(300*time.Millisecond, "a conn closed before the flip")
	if r.stop() != true {
		t.Fatal("the engine did not stop: a dispatch goroutine is still running")
	}
	if got := r.disconnects.Load() - d0; got != 1 {
		t.Fatalf("OnDisconnect ran %d times for the conn, want 1", got)
	}
}

// TestRevertAndCloseLandsInsideTheFlip is interleaving (vi), the close that
// lands in the middle of the revert: the goroutine has read asyncClosed clear
// and is flipping the conn when the peer resets it, so closeConn stores
// asyncClosed and then waits for asyncInMu, which the flip holds. The flip
// completes (the conn is inline, no goroutine runs), and closeConn then
// closes it as it closes any conn: one revert, one OnDisconnect, nothing left
// running. The hook, which runs inside the flip, waits until the loop has
// stored asyncClosed, so the order is the one under test and not a chance.
func TestRevertAndCloseLandsInsideTheFlip(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	c := r.dial()
	r.promote(c)

	inFlip := make(chan struct{})
	var closedInFlip atomic.Bool
	onReverted := func(cs *connState) {
		close(inFlip)
		for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); {
			if cs.asyncClosed.Load() {
				closedInFlip.Store(true)
				return
			}
			time.Sleep(100 * time.Microsecond)
		}
	}
	r.onReverted.Store(&onReverted)

	// The flip holds asyncInMu while it waits for the loop to store
	// asyncClosed, and a loop thread that is itself waiting for asyncInMu, in the
	// read it makes after every hand-off (readPromoted), could never store it.
	// So the goroutine does not start the flip until the loop has made those
	// reads: three in all since the promotion (the promoting request's, then
	// /r/x's data and its end).
	var promotedReads atomic.Int64
	countRead := func(int, *connState) { promotedReads.Add(1) }
	testHookReadPromoted.Store(&countRead)
	t.Cleanup(func() { testHookReadPromoted.Store(nil) })
	window := func(*connState) {
		for dl := time.Now().Add(5 * time.Second); promotedReads.Load() < 3 && time.Now().Before(dl); {
			time.Sleep(100 * time.Microsecond)
		}
	}
	testHookRevertWindow.Store(&window)

	r.h.async.Store(false)
	d0 := r.disconnects.Load()
	c.send(revertReq("/r/x"))
	if body, err := c.read(); err != nil || body != "/r/x" {
		t.Fatalf("response: %q, %v", body, err)
	}
	<-inFlip
	c.rst()
	waitFor(t, "the loop to close the conn", func() bool { return r.disconnects.Load() > d0 })
	if !closedInFlip.Load() {
		t.Fatal("the close did not land while the flip held asyncInMu: the ordering was not exercised")
	}
	time.Sleep(100 * time.Millisecond)
	if got := r.disconnects.Load() - d0; got != 1 {
		t.Fatalf("OnDisconnect ran %d times for the conn, want 1", got)
	}
	if r.reverts.Load() != 1 {
		t.Fatalf("reverts = %d, want 1", r.reverts.Load())
	}
	if r.stop() != true {
		t.Fatal("the engine did not stop: a dispatch goroutine is still running")
	}
}

// TestRevertAndCloseAfterTheFlip is interleaving (vi), a close that comes
// after the flip: the conn is inline when the peer resets it, closeConn finds
// no goroutine (asyncRun is false) and no lock held, and closes it as it
// closes any conn: one OnDisconnect, nothing left running.
func TestRevertAndCloseAfterTheFlip(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	c := r.dial()
	r.promote(c)
	d0 := r.disconnects.Load()
	cs := r.revertCycle(c)
	c.rst()
	waitFor(t, "the loop to close the reverted conn", func() bool { return r.disconnects.Load() > d0 })
	time.Sleep(100 * time.Millisecond)
	if got := r.disconnects.Load() - d0; got != 1 {
		t.Fatalf("OnDisconnect ran %d times for the conn, want 1", got)
	}
	if p, run := connPromotedRunning(cs); p || run {
		t.Fatalf("closed conn asyncPromoted=%v asyncRun=%v, want both false", p, run)
	}
	if r.stop() != true {
		t.Fatal("the engine did not stop")
	}
}

// TestRevertAndTimeoutReap is interleaving (vi), the sweep: the conn idles
// past ReadTimeout while its goroutine waits in the revert window; the sweep
// closes it. Same outcome as a reset: no revert, one OnDisconnect.
func TestRevertAndTimeoutReap(t *testing.T) {
	r := newRevertRig(t, 2, func(c *resource.Config) { c.ReadTimeout = 300 * time.Millisecond })
	c := r.dial()
	r.promote(c)

	atWindow := make(chan struct{})
	proceed := make(chan struct{})
	var once sync.Once
	window := func(*connState) {
		once.Do(func() {
			close(atWindow)
			select {
			case <-proceed:
			case <-time.After(10 * time.Second):
			}
		})
	}
	testHookRevertWindow.Store(&window)
	r.h.async.Store(false)
	d0 := r.disconnects.Load()
	c.send(revertReq("/r/x"))
	<-atWindow
	waitFor(t, "the sweep to reap the conn", func() bool { return r.disconnects.Load() > d0 })
	close(proceed)
	r.noRevertFor(300*time.Millisecond, "a conn reaped before the flip")
	if r.stop() != true {
		t.Fatal("the engine did not stop")
	}
	if got := r.disconnects.Load() - d0; got != 1 {
		t.Fatalf("OnDisconnect ran %d times, want 1", got)
	}
}

// TestRevertSettlesAHalfClose is the debts at the top of the park loop (the
// note's interleaving ix): the peer half-closes while the handler runs, which
// the loop cannot act on under the handler's lock and owes (halfCloseOwed,
// relinkOwed), and the goroutine hands back at its next park, then reverts.
// The response is delivered whole, the half-close acted on once.
func TestRevertSettlesAHalfClose(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	c := r.dial()
	r.promote(c)
	release := make(chan struct{})
	r.h.holdRelease.Store(&release)
	r.h.async.Store(false)
	d0 := r.disconnects.Load()

	c.send(revertReq("/r/hold"))
	<-r.h.holdEntered
	if tc, ok := c.c.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
	time.Sleep(100 * time.Millisecond) // the loop meets the FIN while the handler runs
	close(release)
	if got, err := c.read(); err != nil || got != "held" {
		t.Fatalf("response: %q, %v", got, err)
	}
	waitFor(t, "the half-closed conn to be closed", func() bool { return r.disconnects.Load() > d0 })
	time.Sleep(100 * time.Millisecond)
	if got := r.disconnects.Load() - d0; got != 1 {
		t.Fatalf("OnDisconnect ran %d times, want 1", got)
	}
	if r.stop() != true {
		t.Fatal("the engine did not stop")
	}
}

// TestPartialStatePromotionNeverReverts is the note's row x(1): a conn that
// was promoted because a request reached the loop in pieces has no route
// recorded, so nothing can tell when its promotion expires and it stays
// promoted, as before the revert existed.
func TestPartialStatePromotionNeverReverts(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	r.h.async.Store(false)
	c := r.dial()
	c.send("GET /r/split HTTP/1.1\r\nHo")
	// The loop has read the head and left it in the parser: the conn is
	// promoted (the engine's counter), and the rest is a read of its own.
	waitFor(t, "the partial head to promote the conn", func() bool { return r.promotions() == 1 })
	c.send("st: x\r\n\r\n")
	if got, err := c.read(); err != nil || got != "/r/split" {
		t.Fatalf("response: %q, %v", got, err)
	}
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want 1 (the partial request promoted the conn)", got)
	}
	for i := 0; i < 5; i++ {
		c.get(fmt.Sprintf("/r/n%d", i))
	}
	r.noRevertFor(200*time.Millisecond, "a conn promoted with no route")
	if cs := r.lastConn(); !cs.asyncPromoted.Load() {
		t.Fatal("the conn is no longer promoted")
	}
}

// TestRevertKeepsTheRouteAsItWas is the note's row xii (celeris#631): the
// route handed to the goroutine is a copy, not a view of the loop's read
// buffer, which the next request overwrites. /async promotes the conn and
// stays promoted; /sync requests on the same conn overwrite the buffer; a
// goroutine that read the route from it would see /sync, find it not
// promoted, and revert a conn whose route is still promoted.
func TestRevertKeepsTheRouteAsItWas(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	route := "/r/async"
	r.h.only.Store(&route)
	r.h.async.Store(true)
	c := r.dial()
	for i := 0; i < 3; i++ {
		c.get("/r/async")
	}
	for i := 0; i < 10; i++ {
		c.get("/r/sync0")
		c.get("/r/async")
	}
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want exactly one promotion", got)
	}
	if got := r.reverts.Load(); got != 0 {
		t.Fatalf("reverts = %d: the conn's route is promoted, it must not revert", got)
	}
}

// TestRevertOnFirstRouteOnly is the note's row xi: a conn records the route
// that promoted it. When that route expires the conn reverts even though it
// also serves an explicit .Async() route, and that route's next request
// promotes it again at once: one flap per expiry.
func TestRevertOnFirstRouteOnly(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	x := "/r/x"
	r.h.only.Store(&x)
	r.h.async.Store(true)
	c := r.dial()
	c.get("/r/x") // promotes the conn, on route x
	c.get("/r/x")
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want 1", got)
	}
	// x expires: the conn reverts at its park. z is async for good.
	r.h.async.Store(false)
	c.get("/r/x")
	r.waitReverted()
	z := "/r/z"
	r.h.only.Store(&z)
	r.h.alwaysOnly.Store(true)
	c.get("/r/z") // inline gate: ErrAsyncDispatch, promoted again
	c.get("/r/z")
	c.get("/r/z")
	if got := r.promotions(); got != 2 {
		t.Fatalf("AsyncPromotedConns = %d, want 2 (one flap)", got)
	}
}

// TestRevertToggleRace is interleaving (vii), the goroutine's exit against the
// loop's next read, at scale: 64 conns, a route that is promoted and expired
// every 3 ms, some conns reset at random points. Every response is its
// request's own, in order; no conn is left without a consumer (a request that
// is not answered times out); and the books balance: every promotion is
// either a revert or a conn that is still promoted. Skipped under -short.
func TestRevertToggleRace(t *testing.T) {
	if testing.Short() {
		t.Skip("64-conn toggling race")
	}
	r := newRevertRig(t, 4, nil)
	const conns = 64
	stopToggle := make(chan struct{})
	var toggler sync.WaitGroup
	toggler.Add(1)
	go func() {
		defer toggler.Done()
		v := false
		for {
			select {
			case <-stopToggle:
				return
			case <-time.After(3 * time.Millisecond):
				v = !v
				r.h.async.Store(v)
			}
		}
	}()

	deadline := time.Now().Add(1500 * time.Millisecond)
	var wg sync.WaitGroup
	var failures atomic.Int64
	fail := func(format string, a ...any) {
		failures.Add(1)
		t.Errorf(format, a...)
	}
	for i := 0; i < conns; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(i), 7))
			c, err := net.DialTimeout("tcp", r.addr, 3*time.Second)
			if err != nil {
				fail("dial: %v", err)
				return
			}
			defer func() { _ = c.Close() }()
			cl := &revertClient{t: t, c: c, br: bufio.NewReader(c)}
			resetAt := -1
			if i%8 == 7 {
				resetAt = rng.IntN(300)
			}
			for n := 0; time.Now().Before(deadline); n++ {
				if n == resetAt {
					cl.rst()
					return
				}
				path := fmt.Sprintf("/r/c%d/n%d", i, n)
				if _, err := fmt.Fprint(c, revertReq(path)); err != nil {
					fail("conn %d write: %v", i, err)
					return
				}
				body, err := cl.read()
				if err != nil || body != path {
					fail("conn %d request %d: %q, %v", i, n, body, err)
					return
				}
				if rng.IntN(3) == 0 {
					time.Sleep(time.Duration(rng.IntN(6000)) * time.Microsecond)
				}
			}
		}(i)
	}
	wg.Wait()
	close(stopToggle)
	toggler.Wait()
	if failures.Load() != 0 {
		return
	}

	r.mu.Lock()
	var stillPromoted uint64
	for _, cs := range r.css {
		if cs.asyncPromoted.Load() {
			stillPromoted++
		}
	}
	r.mu.Unlock()
	promos, reverts := r.promotions(), uint64(r.reverts.Load())
	if promos != reverts+stillPromoted {
		t.Fatalf("promotions = %d, reverts = %d, conns still promoted = %d: every promotion must be a revert or a promoted conn",
			promos, reverts, stillPromoted)
	}
	if reverts == 0 {
		t.Fatalf("no conn reverted in 1.5 s of toggling (%d promotions): the test does not exercise the revert", promos)
	}
	t.Logf("%d promotions, %d reverts, %d conns still promoted", promos, reverts, stillPromoted)
	if !r.stop() {
		t.Fatal("the engine did not stop: a dispatch goroutine is still running")
	}
}

// TestRevertShutdownWhileToggling is the shutdown gates' tolerance of the
// revert (poolwait_gate_885.go reads asyncPromoted on the loop thread and
// takes the locked look that follows): the engine is stopped while 32 conns are
// busy and the route is promoted and expired every 3 ms, so the pool wait's
// gate and the shutdown's phases meet conns that revert and are promoted again
// under them. Stop returns (no dispatch goroutine is left running, no gate
// waits for a conn that has no goroutine), and the race detector, which this
// runs under, reports nothing. Client errors after the stop began are expected
// and ignored. Skipped under -short.
func TestRevertShutdownWhileToggling(t *testing.T) {
	if testing.Short() {
		t.Skip("shutdown while 32 conns toggle")
	}
	r := newRevertRig(t, 4, nil)
	stopToggle := make(chan struct{})
	var toggler sync.WaitGroup
	toggler.Add(1)
	go func() {
		defer toggler.Done()
		v := false
		for {
			select {
			case <-stopToggle:
				return
			case <-time.After(3 * time.Millisecond):
				v = !v
				r.h.async.Store(v)
			}
		}
	}()
	var started atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, err := net.DialTimeout("tcp", r.addr, 3*time.Second)
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			cl := &revertClient{t: t, c: c, br: bufio.NewReader(c)}
			for n := 0; ; n++ {
				path := fmt.Sprintf("/r/c%d/n%d", i, n)
				if _, err := fmt.Fprint(c, revertReq(path)); err != nil {
					return
				}
				body, err := cl.read()
				if err != nil {
					return // the engine is shutting down
				}
				if body != path {
					t.Errorf("conn %d request %d: body %q", i, n, body)
					return
				}
				started.Add(1)
				time.Sleep(time.Duration(n%3) * time.Millisecond)
			}
		}(i)
	}
	waitFor(t, "traffic", func() bool { return started.Load() > 500 })
	done := make(chan bool, 1)
	go func() { done <- r.stop() }()
	select {
	case ok := <-done:
		if !ok {
			t.Error("the engine did not stop while conns reverted and were promoted again")
		}
	case <-time.After(20 * time.Second):
		t.Error("the engine's stop did not return within 20 s")
	}
	close(stopToggle)
	toggler.Wait()
	wg.Wait()
}
