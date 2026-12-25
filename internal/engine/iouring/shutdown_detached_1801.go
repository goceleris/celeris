//go:build linux

package iouring

import (
	"github.com/goceleris/celeris/internal/drainclock"
	"github.com/goceleris/celeris/internal/engine"
)

// Shutdown waits for a detached HTTP/1.1 request (celeris#1801), the io_uring
// twin of epoll's shutdown_detached_1801.go: until its handler has returned and
// done has been called, but no longer than the deadline of the Engine.Shutdown
// call's ctx, the budget. A ctx without a deadline has no such wait
// (budgetLive). The wait is part of the send drain (sendDrainDone), behind the
// abandon check: while a conn is waited for the drain is held, and its end is
// the budget's alone, not WriteTimeout's (drainEnd). The loop serves on: the
// writes of the request's goroutine go out, its conn is read (a client that
// left ends it, and the wait), and no new request is taken.
//
// The signal that the request is over is the mark closeDetached leaves
// (stream.IdleDeadlineCloseWhenSent, celeris#1768); a marked connection is an
// ordinary closing response. The drain's clock was stamped before the wait, so
// it is restamped once, when the last waited conn is marked (or gone): without
// that the drain's end, taken from the old stamp, could be past already and cut
// the response done has just queued. None of this runs until the loop's context
// is cancelled, but for one test in gateReadsOn past the gate.

// detachState is a worker's wait for detached requests, made at its first turn.
type detachState struct {
	// waiting while the wait holds the send drain.
	waiting bool
	// restamped once shutdownDrainStart has been restamped.
	restamped bool
	// waitNext (drainclock.Now) is when the conns are looked at again, and
	// stopNext when stopDetachedProducers next walks them while waiting.
	waitNext, stopNext int64
}

// waitingDetached reports whether a detached request holds the send drain.
func (w *Worker) waitingDetached() bool { return w.detach != nil && w.detach.waiting }

// waitedDetached reports whether cs holds a detached request that a shutdown
// with a budget waits for (conn.H1State.ShutdownWaits), and is not closing or
// closed. The state is read under detachMu, with TryLock: a dispatch goroutine
// holds it across its handler and may rewrite h1State and protocol (an h2c
// upgrade), and a Lock would park the loop behind it (celeris#593). A held
// lock counts as waited, but see detachedWait for the drain's first 250 ms.
// Worker thread.
func waitedDetached(cs *connState) bool {
	// Not excluded: a close that a dispatch goroutine has asked for
	// (asyncClosed) and the worker has not run yet. The worker runs it from its
	// detach queue, at the end of a turn, and shutdown() does not, so a wait
	// that ended before it would lose its OnDisconnect.
	if cs.closing || cs.linger >= lingerActive || cs.writeEnded.Load() {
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
	return h != nil && engine.Protocol(cs.protocol.Load()) == engine.HTTP1 && h.ShutdownWaits()
}

// handlerRunning reports whether cs's dispatch goroutine is running a handler
// that has not detached: out of its park loop, and detachMu not released for
// good at a Detach (asyncDetachUnlocked, which OnDetach sets before it
// publishes Detached and lets go of the lock). Read under asyncInMu, so with
// no need of detachMu. False is "detached, or not known".
func handlerRunning(cs *connState) bool {
	cs.asyncInMu.Lock()
	defer cs.asyncInMu.Unlock()
	return cs.asyncRun && !cs.asyncParked && !cs.asyncDetachUnlocked
}

// budgetLive reports whether an Engine.Shutdown has handed over a budget with a
// deadline that is not done yet. Without one (a cancelled Listen context, or a
// Shutdown ctx with no deadline, a cancellable one included) no request is
// waited for and every detached stream is ended as before: a stream that only
// stops when a write fails must not hold such a Shutdown (celeris#806).
func (w *Worker) budgetLive() bool {
	if w.drainBudget == nil {
		return false
	}
	p := w.drainBudget.Load()
	if p == nil || (*p).Err() != nil {
		return false
	}
	_, ok := (*p).Deadline()
	return ok
}

// waitsFor is waitedDetached for a worker that has a live budget. Worker
// thread.
func (w *Worker) waitsFor(cs *connState) bool {
	return w.budgetLive() && waitedDetached(cs)
}

// restampAt is the drain's new start when the wait ends at now: now, but no
// later than the floor (shutdownSendDrainNanos) before the budget's deadline,
// since drainEnd grants the floor from the start: restamped just before the
// deadline, the drain would end up to the floor past the budget. It never moves
// the start back before the old stamp, whose floor stands. Worker thread.
func (w *Worker) restampAt(now int64) int64 {
	if p := w.drainBudget.Load(); p != nil {
		if d, ok := (*p).Deadline(); ok {
			now = max(w.shutdownDrainStart, min(now, drainclock.At(d)-shutdownSendDrainNanos))
		}
	}
	return now
}

// detachedWait reports whether the send drain waits on for detached requests,
// and does the wait's work at its first turn and its end. While it waits the
// drain is held (sendDrainDone) and its end is the budget's (drainEnd). The
// first turn closes the listener, reads no more requests (refuseRecv;
// gateReadsOn reads a waited conn all the same), ends the producers that are not
// waited for and closes every idle conn, not one pass of them
// (gateClosesPerPass). Later turns are left to the drain's own gate. The conns
// are looked at once per h2PoolDrainPoll. When the wait ends with no conn waited
// for, the drain's clock is restamped, once; when it ends because the budget is
// done it is not, and the drain's end, past already, stops the worker as
// before. Worker thread.
func (w *Worker) detachedWait(now int64) bool {
	d := w.detach
	if !w.budgetLive() {
		if d != nil {
			d.waiting = false
		}
		return false
	}
	if w.waitingDetached() && now < d.waitNext {
		return true
	}
	// In the drain's first 250 ms, with no first turn made yet, a conn whose
	// handler is running and has not detached is not one to wait for here: it
	// is a request in progress, which the drain already waits for
	// (h1RequestInProgress), and counting it would stop the accept and the
	// reads at once, which the drain otherwise keeps for those 250 ms. Later
	// its held lock counts, so that a handler that calls Detach after the drain
	// began is waited for to the budget, and not cut at WriteTimeout.
	early := d == nil && now <= w.shutdownDrainStart+shutdownSendDrainNanos
	waited := false
	for _, fd := range w.liveConns {
		if cs := w.conns[fd]; cs != nil && waitedDetached(cs) && (!early || !handlerRunning(cs)) {
			waited = true
			break
		}
	}
	if !waited {
		if w.waitingDetached() {
			d.waiting = false
			if !d.restamped {
				d.restamped = true
				w.shutdownDrainStart = w.restampAt(now)
			}
		}
		return false
	}
	first := d == nil
	if first {
		d = &detachState{}
		w.detach = d
	}
	d.waiting = true
	d.waitNext = now + int64(h2PoolDrainPoll)
	if !first {
		return true
	}
	// The listener closes first, with the refusal still down: what stopAccepting
	// accepts (the queue it drains) is read on and answered (celeris#1589).
	open := w.listenFD >= 0
	w.stopAccepting(w.runCtx)
	if open {
		w.readOnWhatTheDrainTook()
	}
	w.refuseRecv = true
	w.stopDetachedProducers()
	closed := w.closeIdleH1()
	for passes := len(w.liveConns)/gateClosesPerPass + 1; passes > 0 && closed >= gateClosesPerPass; passes-- {
		closed = w.closeIdleH1()
	}
	w.producersStopNext = drainclock.Now() + int64(h2PoolDrainPoll)
	return true
}
