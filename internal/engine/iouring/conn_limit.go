//go:build linux

package iouring

import (
	"context"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/mono"
)

// ConnLimiter returns the server-wide connection limiter of Config.MaxConns,
// nil when the user set none.
func (e *Engine) ConnLimiter() *limit.Limiter { return e.limiter }

// The server-wide connection limit (celeris.Config.MaxConns) on io_uring.
//
// With no limit (w.limiter == nil) nothing here runs: the multishot accept is
// armed, handled and re-armed as before.
//
// With a limit there are two ways to accept, chosen each time accept is armed
// (prepareAccept):
//
//   - Headroom: while the limit is more than connLimitBurst connections per
//     worker above the connections open, the multishot accept stays armed and
//     each accept completion takes its slot after the accept (TryAcquire). A
//     completion that finds none closes its descriptor at once and counts it
//     (EngineMetrics.ConnLimitRejected): the residue of this path, which a
//     burst larger than the margin can produce. When the headroom shrinks to
//     the margin the multishot accept is cancelled (cancelMultishotForLimit)
//     and its terminal completion arms the second way.
//   - Near the limit: no accept SQE is armed, because an accept that waits
//     holds a slot for nothing (the connection that needs it may be queued on
//     another worker's listener) and a completed accept cannot be given back.
//     A POLL_ADD on the listen socket (the same user_data as an accept, so the
//     cancels of the pause and the shutdown end it) reports that the accept
//     queue is not empty, and the worker runs epoll's loop on it: take a slot,
//     accept4 (the listen socket is non-blocking), give the slot back on
//     EAGAIN, and stop calling accept4 when no slot is to be had. The
//     connections then wait in the kernel's accept queue, and the release
//     that takes the count off the limit wakes the worker through its eventfd.
//     Nothing is accepted that has to be closed, and the count is exact.
//
// The limited accept needs no accept SQE, so it also covers the tier without
// multishot accept, and ACCEPT_DIRECT (the unsupported fixed-files mode, whose
// accepts install into the ring's file table and cannot be taken by accept4).

// connLimitBurst is how many connections a worker's accept queue can hold at
// once, its listen backlog (createListenSocket): the most that a single
// multishot accept can complete before the worker reacts. The multishot path
// is used only while the limit is that far, for every worker, above the open
// connections.
//
// A variable only so that a test can make the margin small; nothing else
// writes it.
var connLimitBurst int64 = 4096

// acceptPollGen is the generation field of the readiness poll's user_data
// (an accept's is 0, as it is bound to no connection). It is how a completion
// tells the two apart: the result of a poll is a readiness mask, the result of
// an accept a descriptor, and the shutdown's drain must never close the former.
const acceptPollGen = 1

// acceptDrainCap bounds one run of drainAcceptLimited, as acceptAllCap bounds
// epoll's: the poll is level-triggered, so what is left is reported at once.
const acceptDrainCap = 1024

// limitMargin is the headroom under which the multishot accept is not used.
func (w *Worker) limitMargin() int64 {
	n := int64(w.resolved.Workers)
	if n < 1 {
		n = 1
	}
	return n * connLimitBurst
}

// acceptViaPoll reports whether the next accept is armed the exact way (see
// above). Only called with a limiter.
func (w *Worker) acceptViaPoll() bool {
	return w.fixedFiles || !w.tier.SupportsMultishotAccept() || w.limiter.Headroom() <= w.limitMargin()
}

// preparePollAccept arms the single-shot readiness poll of the limited accept.
func (w *Worker) preparePollAccept() {
	sqe := w.ring.GetSQE()
	if sqe == nil {
		// SQ ring full: retried at the top of the loop, as an accept's arm is
		// (acceptRearmPending).
		w.acceptRearmPending = true
		return
	}
	w.acceptRearmPending = false
	prepPollAdd(sqe, w.listenFD, unix.POLLIN)
	setSQEUserData(sqe, encodeUserDataGen(udAccept, w.listenFD, acceptPollGen))
	w.acceptPoll = true
}

// reserveConn takes a slot before accept4 is called. False: the limit is
// reached and the worker is gated (acceptGated): it stops accepting and the
// release that frees a slot wakes it. Only called with a limiter.
func (w *Worker) reserveConn() bool {
	if w.limiter.TryAcquire() {
		return true
	}
	// Gate publishes the gate and tries once more: a slot freed between the
	// failed TryAcquire and the publication would otherwise wake nobody.
	if w.limWaiter.Gate() {
		return true
	}
	// A worker with no wake eventfd (its creation failed) cannot be woken by
	// the release: it does not gate, it asks for the next pass to arm the poll
	// again (acceptRearmPending, which the loop already reads on every pass), so
	// that the loop's passes carry no test of the gate. It costs a core only
	// for a worker at the limit whose eventfd could not be had.
	if w.wakeFD.FD() >= 0 {
		w.acceptGated = true
	} else {
		w.acceptRearmPending = true
	}
	return false
}

// releaseConn gives a slot back. Only called with a limiter.
func (w *Worker) releaseConn() { w.limiter.Release() }

// handleAcceptLimited handles an accept-op completion of a worker with a
// limiter. The error of a multishot accept that is not the cancel it asked for
// is the ordinary handling (handleAcceptError).
func (w *Worker) handleAcceptLimited(ctx context.Context, c *completionEntry, now int64) {
	if decodeGen(c.UserData) == acceptPollGen {
		// The readiness poll. It is single-shot: this completion ends it. A
		// poll completion that finds none armed (one left by a listener that
		// was closed before its cancel was reaped) is ignored.
		if !w.acceptPoll {
			return
		}
		w.acceptPoll = false
		if c.Res < 0 {
			// ECANCELED is what the pause's and the shutdown's cancel leave;
			// they have cleared listenFD, so there is no re-arm for them.
			w.errs.AcceptFailed(unix.Errno(-c.Res))
			if w.listenFD >= 0 {
				w.prepareAccept()
			}
			return
		}
		if w.listenFD >= 0 {
			w.drainAcceptLimited(ctx, now)
		}
		return
	}

	more := cqeHasMore(c.Flags)
	if c.Res < 0 {
		if w.acceptLimitCancel && c.Res == -int32(unix.ECANCELED) {
			// The terminal completion of the cancel cancelMultishotForLimit
			// queued: not an error. Whatever is armed next is chosen by
			// prepareAccept, which finds the headroom gone.
			w.acceptLimitCancel = false
			if w.listenFD >= 0 && !more {
				w.prepareAccept()
			}
			return
		}
		if !more {
			w.acceptLimitCancel = false
		}
		w.handleAcceptError(c)
		return
	}

	newFD := int(c.Res)
	if !more {
		w.acceptLimitCancel = false
	}
	if !w.limiter.TryAcquire() {
		// The limit was reached between the arm and this accept: the residue.
		// Counted before the close, so a client that sees the close finds the
		// count already moved.
		if w.connLimitRejected != nil {
			w.connLimitRejected.Add(1)
		}
		closeFD(newFD)
	} else {
		w.onAcceptedFD(ctx, newFD, now, false)
	}
	switch {
	case !more:
		// The multishot ended (the kernel's backpressure): arm again, which
		// picks the way for the headroom there is now.
		if w.listenFD >= 0 {
			w.prepareAccept()
		}
	case w.listenFD >= 0 && w.limiter.Headroom() <= w.limitMargin():
		w.cancelMultishotForLimit()
	}
}

// cancelMultishotForLimit asks the kernel to end the multishot accept, so that
// the accepts that follow are taken the exact way. The cancel keeps no CQE of
// its own (skip-success); the accept's terminal completion (ECANCELED, no
// F_MORE) is what re-arms, in handleAcceptLimited. With no SQE to be had it
// does nothing: the next completion asks again.
func (w *Worker) cancelMultishotForLimit() {
	if w.acceptLimitCancel || w.listenFD < 0 || w.ring == nil {
		return
	}
	sqe := w.getCancelSQE()
	if sqe == nil {
		return
	}
	prepCancelUserDataSkipSuccess(sqe, encodeUserData(udAccept, w.listenFD))
	w.acceptLimitCancel = true
}

// drainAcceptLimited takes the connections queued on the listen socket, a slot
// at a time, until the queue is empty, the limit is reached (the worker gates
// and arms nothing) or the cap is hit; it then arms the poll (or the multishot
// accept, when the headroom is back) again. Worker thread.
func (w *Worker) drainAcceptLimited(ctx context.Context, now int64) {
	for range acceptDrainCap {
		if !w.reserveConn() {
			return
		}
		newFD, _, err := unix.Accept4(w.listenFD, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
		if err != nil {
			w.releaseConn() // no connection came: the slot goes back
			if err == unix.EAGAIN {
				break
			}
			if w.acceptRetry(err) {
				continue
			}
			errno, _ := err.(unix.Errno)
			w.errs.AcceptFailed(errno)
			break
		}
		w.onAcceptedFD(ctx, newFD, now, false)
	}
	if w.listenFD >= 0 {
		w.prepareAccept()
	}
}

// wakeFromConnLimit runs on the wake eventfd's completion (handleH2Wakeup) once
// a release has woken the gated worker: it takes what is queued, as epoll's loop does. Worker thread.
func (w *Worker) wakeFromConnLimit(ctx context.Context) {
	w.acceptGated = false
	if w.listenFD < 0 || w.acceptPoll {
		return // no listener (a pause), or one armed poll will report the queue
	}
	w.drainAcceptLimited(ctx, mono.Now())
}
