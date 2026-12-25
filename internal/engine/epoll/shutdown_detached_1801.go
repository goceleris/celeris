//go:build linux

package epoll

import (
	"time"

	"github.com/goceleris/celeris/internal/drainclock"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/mono"
)

// Shutdown waits for a detached HTTP/1.1 request (celeris#1801): until its
// handler has returned and done has been called, but no longer than the
// deadline of the Engine.Shutdown call's ctx, the budget. A ctx without a
// deadline has no such wait (budgetLive). The wait comes after the wait for the pool
// handlers and the requests in progress (poolWaitSettled) and before
// shutdown(), and its phases stay as they are: the send drain stamps its own
// start inside shutdown(), and a connection that is still waited for at the end
// of the budget is ended by phase 1. While it waits the loop serves on: the
// writes of the request's goroutine go out, its connection is read (a client
// that left ends it, and the wait), and no new request is taken.
//
// The signal that the request is over is the mark closeDetached leaves
// (stream.IdleDeadlineCloseWhenSent, celeris#1768); a marked connection is an
// ordinary closing response and is not waited for. None of this runs, and no
// field here is read, until the loop's context is cancelled, but for one test
// in drainRead past the gate.

// waitedDetached reports whether cs holds a detached request that a shutdown
// with a budget waits for (conn.H1State.ShutdownWaits), and is not closing,
// closed or hijacked. A close that a dispatch goroutine has asked for
// (asyncClosed) and the loop has not run yet is still waited: the loop runs it
// from its detach queue, at the end of a turn, and shutdown() does not, so a
// wait that ended before it would lose its OnDisconnect. The state is read under detachMu, with TryLock: a
// dispatch goroutine holds it across its handler and may rewrite h1State and
// protocol (an h2c upgrade), and a Lock would park the loop behind it
// (celeris#669). A held lock counts as waited. The loop asks only past its wait
// for the requests in progress (poolWaitSettled), which a running handler holds
// with main's bounds: so a handler that has not detached is counted here only
// once that wait has given it up, and one that calls Detach then is waited for.
// Loop thread.
func waitedDetached(cs *connState) bool {
	if cs.hijacked.Load() || cs.detachClosed || cs.peerClosed || cs.linger >= lingerActive {
		return false
	}
	mu := cs.detachMu
	if mu == nil {
		return false // never detached: no lock, no detach
	}
	if !mu.TryLock() {
		return true
	}
	defer mu.Unlock()
	h := cs.h1State
	return h != nil && cs.protocol == engine.HTTP1 && h.ShutdownWaits()
}

// gateRefuses is drainRead's question past the gate: refusesRecv, but for a
// conn the shutdown waits for, which is read so that a client that left ends the
// wait (a FIN, a reset). Bytes it sends behind its request close it, as when
// serving: ProcessH1 takes no second request on a detached conn. A function of
// its own so that drainRead keeps its one load and branch. Loop thread.
//
//go:noinline
func (l *Loop) gateRefuses(cs *connState) bool {
	return refusesRecv(cs) && !l.waitsFor(cs)
}

// budgetLive reports whether an Engine.Shutdown has handed over a budget with a
// deadline that is not done yet. Without one (a cancelled Listen context, or a
// Shutdown ctx with no deadline, a cancellable one included) no request is
// waited for and every detached stream is ended as before: a stream that only
// stops when a write fails must not hold such a Shutdown (celeris#806).
func (l *Loop) budgetLive() bool {
	if l.drainBudget == nil {
		return false
	}
	p := l.drainBudget.Load()
	if p == nil || (*p).Err() != nil {
		return false
	}
	_, ok := (*p).Deadline()
	return ok
}

// waitsFor is waitedDetached for a loop that has a live budget. Loop thread.
func (l *Loop) waitsFor(cs *connState) bool {
	return l.budgetLive() && waitedDetached(cs)
}

// shutdownDue reports whether a loop whose context is cancelled goes on to
// shutdown() now, and runs the gate of whichever wait holds it. Once the loop
// waits for a detached request, the looks are made at most once per
// h2PoolDrainPollMs (the loop may turn far more often, for the writes of the
// requests it waits for). An abandoned loop (celeris#1573) is due at once.
// Loop thread.
func (l *Loop) shutdownDue() bool {
	if l.detachWaiting && !l.abandonSwept && drainclock.Now() < l.detachWaitNext {
		return false
	}
	if !l.poolWaitSettled() {
		l.poolWaitGate()
		return false
	}
	return !l.detachedWait()
}

// detachedWait reports whether the loop, settled as to the pool handlers and
// the requests in progress, waits on for detached requests, and runs the gate
// meanwhile: no more requests are read (refuseRecv; drainRead reads a waited
// conn all the same), the idle conns are closed, and the producers that are not
// waited for are ended (stopDetachedProducers). The first turn closes every
// idle conn, as phase 0 of shutdown would, not one pass of them
// (gateClosesPerPass); it has no grace of its own, the pool wait's gate having
// one of its own. It marks the start of a wait in h2DrainStart, which bounds the
// epoll_wait to h2PoolDrainPollMs: the mark that ends the wait does not wake the
// loop. Loop thread.
func (l *Loop) detachedWait() bool {
	if l.abandonSwept || !l.budgetLive() {
		return false
	}
	waited := false
	for i := len(l.liveConns) - 1; i >= 0; i-- {
		if waitedDetached(l.liveConns[i]) {
			waited = true
			break
		}
	}
	if !waited {
		return false
	}
	l.detachWaitNext = drainclock.Now() + int64(h2PoolDrainPollMs*time.Millisecond)
	first := !l.detachWaiting
	l.detachWaiting = true
	if l.h2DrainStart.IsZero() {
		l.h2DrainStart = time.Now()
	}
	raise := !l.refuseRecv
	l.refuseRecv = true
	l.stopDetachedProducers()
	closed := l.closeIdleH1(raise, mono.Now())
	if first {
		for passes := len(l.liveConns)/gateClosesPerPass + 1; passes > 0 && closed >= gateClosesPerPass; passes-- {
			closed = l.closeIdleH1(false, mono.Now())
		}
	}
	return true
}
