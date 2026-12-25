//go:build linux

package epoll

import (
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/drainclock"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// The gate of the wait for HTTP/2 pool handlers (celeris#885 item 49), the
// epoll twin of io_uring's (celeris#884 item 50). A loop whose context is
// cancelled waits, as long as an HTTP/2 conn has a handler running on the
// shared worker pool, a response queued or DATA waiting for a window
// (h2PoolSettled), and the wait can last the whole budget of the shutdown. It
// used to go on reading and answering the keep-alive requests of its HTTP/1
// clients and let detached streams (Server-Sent Events, a WebSocket) write
// meanwhile: the phases of shutdown that stop both (its phase 1 and the send
// drain) run only after the wait. Measured with
// TestShutdownPoolWaitStopsServingH1AndDetached884 on epoll: 16 of 16
// requests answered and about 700 ticks written 1.5 s into the shutdown.
//
// The gate is not what makes a response close any more (celeris#884): from
// Engine.Shutdown on, every HTTP/1 response written, in the first poolWaitGrace
// as after it, carries Connection: close and ends its conn (conn.H1State.Shutdown,
// read where the response head is built). The CloseAfter marks below stay: they
// make a conn the gate meets close-after for the request it reads on, and are the
// per-conn half the flag does not replace.
//
// The gate comes poolWaitGrace after the wait began, as the send drain's does,
// so a request in flight when the shutdown began is still answered. From then
// on the loop reads no more new requests from an HTTP/1 conn (refuseRecv) and
// ends the writes of every detached stream (stopDetachedProducers). A request
// already in progress on a conn the loop parses itself (headers in pieces, a
// body arriving) is read on and answered, as std's Shutdown answers an active
// conn, with Connection: close (H1State.CloseAfter, as net/http's response
// written after Shutdown began). The HTTP/2 conns the wait is for are served on:
// they have had GOAWAY since the wait began.
//
// A request that reached the kernel before the gate but that the loop has not
// read yet is a request in progress too (celeris#1104): the gate's first pass
// asks the kernel for the receive queue of every conn it would close
// (TIOCINQ), and a conn that holds bytes is read on, once, and answered with
// Connection: close, not closed (close(2) with unread bytes is an RST, and with
// none left to read the client sees an EOF in place of its answer). A request
// that reaches the kernel after that pass is a request that begins after the
// gate, and is refused as before.
//
// An HTTP/1 conn that is idle, holds nothing queued and has no request in
// progress is closed, as std's Shutdown closes its idle conns: its client fails
// at once and retries elsewhere, where it would otherwise wait, with no answer,
// for as long as the wait lasts (up to the budget of the shutdown) and then be
// cut (closeIdleH1). So is a conn that was accepted and has sent nothing, and a
// detached stream the gate has ended once what was queued for it has gone out
// (its client gets a FIN and reconnects), whatever kind of route it is on. A
// conn a dispatch goroutine owns (asyncPromoted: on a server with any Async
// route every conn whose read leaves a partial request is promoted, whatever its
// route, and a conn on an Async route is) is looked at under the goroutine's own
// locks, as io_uring's gate does (shutdown_gate_884.go; celeris#1165, #1166):
// closed when idle, read on and answered when a request is in progress on it.
//
// A conn that has sent nothing is therefore closed at once and never answered
// (epoll has a send drain too, but does not serve on during it, as an io_uring
// worker does for the first 250 ms of its own): a request it sends after the
// shutdown began is dropped. (Until TCP_DEFER_ACCEPT hands it over, about a
// second after its SYN, the kernel holds it back and the loop does not see it at
// all.) The Server.Shutdown godoc has the per-engine contract and
// test/server/shutdown_conn_shapes_1208_linux_test.go pins it (celeris#1208).
//
// A loop with no HTTP/2 conn runs the same gate for as long as an HTTP/1
// request is in progress on it (poolWaitSettled), and closes its idle conns at
// the start of shutdown (celeris#1104), so the gate's behaviour does not depend
// on whether the server has an HTTP/2 client.

// poolWaitGrace is how long into the wait for the HTTP/2 pool handlers the
// gate stays open: io_uring's shutdownSendDrainNanos, and this engine's
// shutdownSendDrainFloor.
const poolWaitGrace = shutdownSendDrainFloor

// gateClosesPerPass caps the conns closeIdleH1 closes in one pass, so that a
// loop with thousands of idle conns does not stop serving the HTTP/2 conns the
// wait is for while it closes them all (several syscalls each): the next pass,
// 10 ms on, goes on.
const gateClosesPerPass = 64

// refusesRecv reports whether a loop past the pool wait's gate reads no more
// from cs: an HTTP/1 conn (detached or not) or one whose protocol is not
// detected yet, which io_uring's gateReadsOn mirrors: a request in progress is
// read on, and answered, as std's Shutdown answers the request of an active
// conn (headers in pieces, a body still arriving, the bytes of a protocol
// decision begun). A conn whose dispatch goroutine owns its parse state
// (asyncPromoted) is looked at the same way, under its locks (celeris#1166):
// read on while a request is in progress on it, refused when it is idle. Loop
// thread.
func refusesRecv(cs *connState) bool {
	if cs.gateRead {
		// The gate's first pass found the bytes of a request in the kernel's
		// receive queue (holdUnreadAtGate): it is read, and answered, however
		// the conn looks to the tests below.
		return false
	}
	if !cs.detected {
		return cs.detectN == 0
	}
	if cs.asyncPromoted.Load() {
		// A true read may be stale: the dispatch goroutine reverts a conn
		// (serveAsync, celeris#364) at a park, and the look under its locks that
		// follows finds a conn with no goroutine (asyncRun false) and reads it
		// as an idle or a busy conn by its parser, as it reads a promoted conn
		// whose goroutine has not started. A false read is a loop-owned conn.
		// protocol, h1State and h2State are the dispatch goroutine's, which
		// writes them in switchToH2Local under detachMu: not read here but
		// under the lock (promotedRequestInProgress). The conn is HTTP/1 until the
		// goroutine sets h2Switched (under asyncInMu, which is held for an
		// instant, never across a handler, so waiting for it cannot stall the
		// pass); one it has switched is HTTP/2 and is served (celeris#885 item
		// 28). An HTTP/1 conn it owns is read on while a request is in progress
		// on it (input waiting for the goroutine, a handler running, a parser
		// holding part of a request), as io_uring's gateReadsOn does for a
		// promoted conn (celeris#1166), and refused when it is idle.
		if cs.switchedToH2() {
			return false
		}
		return !promotedRequestInProgress(cs, false)
	}
	if cs.protocol != engine.HTTP1 {
		return false
	}
	return cs.h1State == nil || !cs.h1State.HasPendingData()
}

// poolWaitGate applies the gate once the loop has waited poolWaitGrace for the
// HTTP/2 pool handlers (h2PoolSettled has set h2DrainStart). The wait is a
// serving phase, so the walk over every conn, which ends the producers and
// closes the idle HTTP/1 conns, is not paid on every pass: it runs at most once
// per h2PoolDrainPollMs. Loop thread.
func (l *Loop) poolWaitGate() {
	now := time.Now()
	if now.Sub(l.h2DrainStart) <= poolWaitGrace {
		return
	}
	first := !l.refuseRecv
	l.refuseRecv = true
	if p := drainclock.Now(); first || p >= l.producersStopNext {
		l.producersStopNext = p + int64(h2PoolDrainPollMs*time.Millisecond)
		l.stopDetachedProducers()
		// The loop's clock (internal/mono), not the pacer's: closeIdleH1 hands it
		// to drainRead, which stamps a conn's lastActivity with it. FromTime makes
		// it of the time.Now() the gate already holds, without a second read.
		l.closeIdleH1(first, mono.FromTime(now))
	}
}

// closeIdleH1 closes the HTTP/1 conns the gate has stopped reading that hold
// nothing: no response queued in the engine or the kernel's send queue (a close
// with bytes unsent would reset them away), no request in progress, not a
// detached stream still running (one the gate has ended is closed once it has
// flushed, on a sync route or an Async one), no dispatch goroutine otherwise
// (see the gate's comment), no byte in the kernel's receive queue (first pass,
// celeris#1104), and a conn with no byte sent (not detected, detectN 0). It also marks every conn it meets close-after (H1State.CloseAfter),
// so that a request it still reads (one in progress) is answered with
// Connection: close. A conn whose response is
// still going out is met again by the next pass. closeConn removes the conn
// from liveConns by swapping it with the last entry, so the walk goes from the
// top down, as checkTimeouts does.
//
// first is the pass that raised the gate (poolWaitGate): the bytes the kernel
// holds for a conn at that instant reached it before the gate, and are a
// request in progress, which holdUnreadAtGate reads and answers instead of
// closing the conn (celeris#1104). The receive queue is asked for every conn
// the pass would otherwise close, ahead of the cap and the send-side tests so
// that a conn those leave for the next pass is not met unasked; later passes
// do not ask: what has arrived since is a request that begins after the gate,
// refused as before, and its conn is closed. now is the pass's UnixNano. It
// returns the number of conns it closed. Loop thread.
func (l *Loop) closeIdleH1(first bool, now int64) int {
	closed := 0
	for i := len(l.liveConns) - 1; i >= 0; i-- {
		cs := l.liveConns[i]
		if cs.hijacked.Load() || cs.linger == lingerActive {
			// A lingering conn (celeris#1695) ends by its own bounds, or in
			// the shutdown's linger stage.
			continue
		}
		// A conn a dispatch goroutine owns (asyncPromoted: every conn that ever served
		// an Async route, and on a server with any Async route every conn whose
		// request once arrived in pieces) is looked at as io_uring's gate looks at
		// it (gateCloseable, celeris#884; here celeris#1165): not while the goroutine
		// has input waiting or is inside a handler (promotedGateState), and then
		// under detachMu, which a goroutine parked between requests does not hold.
		// Closed when the gate has ended its detached stream, or when it is idle:
		// no request in progress in its parser. The state is read under the lock;
		// closeConn takes the lock itself, and a goroutine that is parked exits on
		// the asyncClosed it sets.
		ended, promotedIdle := false, false
		// A true read may be stale: the dispatch goroutine reverts a conn
		// (serveAsync, celeris#364) at a park, and the look under its locks that
		// follows finds a conn with no goroutine (asyncRun false) and reads it
		// as an idle or a busy conn by its parser, as it reads a promoted conn
		// whose goroutine has not started. A false read is a loop-owned conn.
		if cs.asyncPromoted.Load() {
			ended, promotedIdle = promotedGateState(cs)
			if !ended && !promotedIdle {
				continue
			}
		}
		h1Detached := false
		if !promotedIdle {
			if cs.detected {
				if cs.protocol != engine.HTTP1 {
					continue
				}
				if h := cs.h1State; h != nil && !ended {
					// A request read after the gate is answered close-after (net/http
					// does the same for a response written after Shutdown began).
					h.CloseAfter = true
					if h.HasPendingData() || (h.Detached.Load() && !cs.detachClosed) {
						continue
					}
				}
			} else if cs.detectN != 0 {
				continue
			}
			h1Detached = cs.h1State != nil && cs.h1State.Detached.Load()
		}
		if first && !ended && !h1Detached && cs.peerClosed {
			// A conn that is already closing (closeWhenFlushed after a response
			// that said Connection: close, or a peer's FIN) is not read again
			// and not served: its close waits for the response it has queued.
			// A request in its receive queue reached it behind that response
			// (pipelined late), and is dropped unparsed (celeris#884). It is
			// read off and discarded, not left: close(2) with unread bytes in the
			// receive queue sends an RST, which destroys the response still in
			// flight (a 16 MiB body arrived at 14.5 to 15.3 MiB, then ECONNRESET).
			discardUnreadOfClosingConn(cs.fd)
		} else if first && !ended && !h1Detached {
			// The kernel's receive queue, last before the tests that lead to
			// the close, so that the window between the question and close(2)
			// is the few microseconds of those tests (a request that arrives
			// in it is cut as std's Shutdown cuts one that arrives as it
			// closes an idle conn, an RST for the unread bytes). An error is
			// not an answer: the conn is left alone in this pass (a later pass,
			// which does not ask, closes it).
			q, err := unix.IoctlGetInt(cs.fd, unix.TIOCINQ)
			if err != nil {
				continue
			}
			if q != 0 {
				l.holdUnreadAtGate(cs, now)
				continue
			}
		}
		if closed >= gateClosesPerPass || csWritePending(cs) || cs.dirty || cs.epollOut {
			continue
		}
		if q, err := unix.IoctlGetInt(cs.fd, unix.TIOCOUTQ); err != nil || q != 0 {
			continue
		}
		if h := testHookGateBeforeClose.Load(); h != nil {
			(*h)(cs.fd)
		}
		l.closeConn(cs.fd)
		closed++
	}
	return closed
}

// discardUnreadOfClosingConn reads what the kernel holds in fd's receive queue
// and drops it, without parsing it: the bytes of a request that reached a conn
// after the response that closes it (see closeIdleH1). Bounded (64 reads of 4
// KiB; the rest of a flood is the close's RST, as before); EAGAIN, an EOF or an
// error ends it. Loop thread, on a conn that is closing and so not read by
// anything else.
func discardUnreadOfClosingConn(fd int) {
	var buf [4096]byte
	for range 64 {
		if n, err := unix.Read(fd, buf[:]); n <= 0 || err != nil {
			return
		}
	}
}

// testHookGateBeforeClose, when set, runs on the loop thread in closeIdleH1
// after the last question (the send queue's) and right before close(2): the
// window in which a request can still reach a conn the pass has judged idle
// (celeris#1104). Tests only; one atomic load per conn closed, on the gate's
// pass, which is not a per-request path.
var testHookGateBeforeClose atomic.Pointer[func(fd int)]

// holdUnreadAtGate reads, once, the request the kernel holds for cs and
// answers it with Connection: close: cs is marked to be read on whatever its
// state (refusesRecv), and read now, because the epoll event that reported
// these bytes may already have been taken (a read refused at the gate consumes
// the edge, and nothing reports bytes that were there before). It runs on the
// loop thread inside the gate's walk, as the read event would, with the same
// bounded budget (drainRead); the conn may be closed by it, which the walk
// from the top down survives. A conn whose protocol turns out to be HTTP/2 is
// served as one (initProtocol marks only HTTP/1 close-after). Loop thread.
func (l *Loop) holdUnreadAtGate(cs *connState, now int64) {
	cs.gateRead = true
	if h := cs.h1State; h != nil {
		h.CloseAfter = true
	}
	l.drainRead(cs.fd, now)
}

// stopDetachedProducers is the detached half of shutdown's phase 1, run early
// by the pool wait's gate: a detached conn (Server-Sent Events, a WebSocket)
// has a goroutine of its own that keeps writing, and with the wait lasting as
// long as the budget a stream that never ends would write for all of it. The
// stream is told as shutdown tells it: asyncClosed, which the write-error
// query reads first, then, under detachMu, the parked read-end error, then
// detachClosed (the guarded write hook no-ops from there) and OnDetachClose.
// Only conns that have detached (h1State.Detached) and whose dispatch
// goroutine is not inside the handler: the goroutine holds detachMu across
// the handler, so the TryLock fails for a running async handler, which is
// answered, up to the budget, as before. TryLock, never Lock, so a goroutine
// parked inside a write cannot wedge the loop; a conn whose lock is busy is
// tried again on the next pass of the pacing. A conn whose async Detach is
// not yet finalised (asyncDetachPending) is left for that pass.
//
// What the producer's guarded write hook left queued is flushed, not
// stranded: the inline write may have taken only part of the bytes, and
// drainDetachQueue skips a detachClosed conn, so a conn with bytes queued and
// neither EPOLLOUT armed nor on the dirty list is put on the list here. The
// rest is shutdown's own, which every step repeats harmlessly (the parked
// error and OnDetachClose are consumed once). Loop thread.
func (l *Loop) stopDetachedProducers() {
	for i := len(l.liveConns) - 1; i >= 0; i-- {
		cs := l.liveConns[i]
		mu := cs.detachMu
		if mu == nil || cs.hijacked.Load() {
			continue
		}
		// h1State is read before the lock only on a conn the loop owns: on a
		// promoted conn the dispatch goroutine sets it to nil in the h2c switch,
		// under detachMu, so it is read under the lock (celeris#885 item 28).
		// A true read may be stale (a revert, serveAsync): the lock and the
		// re-read of h1State below are what make either value safe.
		promoted := cs.asyncPromoted.Load()
		if !promoted && (cs.h1State == nil || !cs.h1State.Detached.Load()) {
			continue
		}
		if !mu.TryLock() {
			continue
		}
		if promoted && (cs.h1State == nil || !cs.h1State.Detached.Load()) {
			mu.Unlock()
			continue
		}
		// A detached request the shutdown waits for writes on, and one that is
		// over (marked to close once sent) has no more to write and drains as any
		// closing response does (celeris#1801). Only while a budget is live.
		if h := cs.h1State; h != nil && !cs.detachClosed && l.budgetLive() &&
			(h.ShutdownWaits() || h.IdleDeadlineNs.Load() == stream.IdleDeadlineCloseWhenSent) {
			mu.Unlock()
			continue
		}
		// Re-tested under the lock, as closeConn's ownership check is: an async
		// Hijack takes the conn and closes its descriptor under this lock.
		if cs.hijacked.Load() || (!cs.detachClosed && cs.asyncDetachPending) {
			mu.Unlock()
			continue
		}
		if !cs.detachClosed {
			cs.asyncClosed.Store(true)
			if cs.asyncCond.L != nil {
				cs.asyncInMu.Lock()
				cs.asyncCond.Broadcast()
				cs.asyncInMu.Unlock()
			}
			if err := cs.closeErr; err != nil {
				cs.closeErr = nil
				if cs.h1State.OnError != nil {
					cs.h1State.OnError(err)
				}
			}
			cs.detachClosed = true
			if cs.h1State.WSReady.Load() && cs.h1State.OnDetachClose != nil {
				cs.h1State.OnDetachClose()
				cs.h1State.OnDetachClose = nil
			}
		}
		// What is queued must still reach the peer, and nothing but this pass
		// will see to it once detachClosed is set: drainDetachQueue skips such
		// a conn, so a remainder the producer's write queued for the loop, or a
		// conn a relink gave up (its hand-back is skipped the same way) and
		// that EPOLLOUT no longer watches, is stranded. Met again on every
		// pass, for a conn that is given up after this one.
		if csWritePending(cs) && !cs.epollOut && !cs.dirty {
			l.markDirty(cs)
		}
		mu.Unlock()
	}
}

// promotedGateState is closeIdleH1's look at a conn whose dispatch goroutine
// owns its parse state (asyncPromoted). ended: the gate has ended its detached
// stream and what was queued has been handed over, so the conn may be closed.
// idle: the goroutine is parked with no input waiting, nothing is detached, the
// conn is still HTTP/1 and its parser holds no part of a request; the conn is
// marked close-after, as the gate marks every conn it meets, since the loop
// cannot know that no request will follow before it closes the conn. Both false
// while the goroutine has work (dispatchHasWork) or holds detachMu inside a
// handler or a guarded write, and for a conn the goroutine switched to HTTP/2.
// Loop thread.
func promotedGateState(cs *connState) (ended, idle bool) {
	cs.asyncInMu.Lock()
	busy := len(cs.asyncInBuf) > 0 || (cs.asyncRun && !cs.asyncParked && !cs.asyncDetachUnlocked)
	cs.asyncInMu.Unlock()
	if busy {
		return false, false
	}
	mu := cs.detachMu
	if mu == nil || !mu.TryLock() {
		return false, false
	}
	defer mu.Unlock()
	h := cs.h1State
	if h == nil || cs.protocol != engine.HTTP1 || cs.switchedToH2() {
		return false, false
	}
	if h.Detached.Load() {
		return cs.detachClosed, false
	}
	h.CloseAfter = true
	return false, !h.HasPendingData() && h.AtRequestBoundary()
}

// poolWaitSettled reports whether a loop whose context is cancelled may go on to
// shutdown(): the HTTP/2 pool handlers are done (h2PoolSettled) and no HTTP/1
// request is in progress on it (celeris#1166). The gate answers a request in
// progress (a slow upload, headers in pieces, a body arriving, a request not
// read yet) with Connection: close, as std's Shutdown does; it ran only on a loop
// that had an HTTP/2 conn to wait for, and on every other loop shutdown() cut the
// request with its conn, unanswered. A loop with such a request now waits for
// it as it waits for the pool handlers, from h2DrainStart and for as long as
// sendDrainWait gives, and runs the same gate meanwhile (poolWaitGate). Loop
// thread.
func (l *Loop) poolWaitSettled() bool {
	// A loop that has seen Engine.Abandon's mark (stopAccepting just swept its
	// table, celeris#1573) serves nothing more: it goes straight to shutdown,
	// without the wait for HTTP/2 handlers or for an HTTP/1 request in progress
	// and without the gate, whose first pass reads the request the kernel holds
	// for a conn (holdUnreadAtGate) and so starts its handler. No epoll_wait, no
	// read and no new handler follow the sweep. Cancelled-context branch only.
	if l.abandonSwept {
		return true
	}
	if !l.h2PoolSettled() {
		return false
	}
	if !l.h1InProgress() {
		return true
	}
	if l.h2DrainStart.IsZero() {
		l.h2DrainStart = time.Now()
	}
	_, more := l.sendDrainWait(l.h2DrainStart)
	return !more
}

// h1InProgress reports whether an HTTP/1 conn of the loop has a request in
// progress: part of one in its parser (headers in pieces, a body arriving, an
// upgrade pending), the protocol decision of its first bytes begun, a dispatch
// goroutine with input waiting or inside a handler, and, on the first call of the
// shutdown, bytes in the kernel's receive queue of a conn that holds nothing (a
// request that reached the kernel before the cancel and that the loop has not
// read: the epoll event that reports it is still to come, and the gate's first
// pass holds it as celeris#1104 does). Detached streams and HTTP/2 conns are not
// requests in progress here (the gate ends the first, h2PoolSettled waits for the
// second). It is asked at most once per h2PoolDrainPollMs while it answers yes.
// Loop thread.
func (l *Loop) h1InProgress() bool {
	now := drainclock.Now()
	if l.h1InProgressNext != 0 && now < l.h1InProgressNext {
		return true
	}
	first := !l.h1InProgressAsked
	l.h1InProgressAsked = true
	for i := len(l.liveConns) - 1; i >= 0; i-- {
		cs := l.liveConns[i]
		if cs.hijacked.Load() {
			continue
		}
		// A true read may be stale (a revert, serveAsync): the look under the
		// conn's locks reads a conn with no goroutine by its parser.
		if cs.asyncPromoted.Load() {
			if promotedRequestInProgress(cs, first) {
				l.h1InProgressNext = now + int64(h2PoolDrainPollMs*time.Millisecond)
				return true
			}
			continue
		}
		if cs.detected {
			if cs.protocol != engine.HTTP1 {
				continue
			}
			if h := cs.h1State; h != nil && !h.Detached.Load() && (h.HasPendingData() || !h.AtRequestBoundary()) {
				l.h1InProgressNext = now + int64(h2PoolDrainPollMs*time.Millisecond)
				return true
			}
		} else if cs.detectN != 0 {
			l.h1InProgressNext = now + int64(h2PoolDrainPollMs*time.Millisecond)
			return true
		}
		// A detached stream is not asked: its writer goroutine owns the conn's
		// write state (writeBuf and the fields csWritePending reads) under its own
		// lock, which the loop does not take here, so the test for Detached comes
		// before the one for the queue.
		if detached := cs.h1State != nil && cs.h1State.Detached.Load(); first && !detached && !csWritePending(cs) {
			if q, err := unix.IoctlGetInt(cs.fd, unix.TIOCINQ); err == nil && q != 0 {
				l.h1InProgressNext = now + int64(h2PoolDrainPollMs*time.Millisecond)
				return true
			}
		}
	}
	l.h1InProgressNext = 0
	return false
}

// promotedRequestInProgress is h1InProgress's look at a conn whose dispatch
// goroutine owns its parse state: true while input waits for the goroutine, it is
// inside a handler (not one that has detached and streams inline), or its parser
// holds part of a request. A lock held by a goroutine that is parked is a guarded
// write of a stream, not a request. With askKernel (the shutdown's first look)
// the kernel's receive queue of an idle conn that holds nothing is asked too.
// Loop thread.
func promotedRequestInProgress(cs *connState, askKernel bool) bool {
	cs.asyncInMu.Lock()
	busy := len(cs.asyncInBuf) > 0 || (cs.asyncRun && !cs.asyncParked && !cs.asyncDetachUnlocked)
	cs.asyncInMu.Unlock()
	if busy {
		return true
	}
	mu := cs.detachMu
	if mu == nil || !mu.TryLock() {
		return false
	}
	defer mu.Unlock()
	h := cs.h1State
	if h == nil || cs.protocol != engine.HTTP1 || cs.switchedToH2() || h.Detached.Load() {
		return false
	}
	if h.HasPendingData() || !h.AtRequestBoundary() {
		return true
	}
	if askKernel && !csWritePending(cs) {
		// The goroutine is parked with no input (busy above) and the lock is
		// ours, so nothing writes the state csWritePending reads: the question
		// h1InProgress asks of a plain conn on its first call, here (review r2 of
		// celeris#1168: a request in the kernel's queue of an idle promoted conn
		// was cut by phase 0 while a plain conn's was waited for).
		if q, err := unix.IoctlGetInt(cs.fd, unix.TIOCINQ); err == nil && q != 0 {
			return true
		}
	}
	return false
}
