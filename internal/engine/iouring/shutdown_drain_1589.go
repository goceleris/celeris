//go:build linux

package iouring

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/portcheck"
)

// gracefulShutdown reports whether an Engine.Shutdown has reached the engine
// (a Server.Shutdown, or a cancel of StartWithContext's context, which goes
// through it): only then does the listener's close drain its accept queue
// first (celeris#1589). A cancel of Listen's context with no Shutdown closes
// it at once, as before. Worker thread.
func (w *Worker) gracefulShutdown() bool {
	return w.drainBudget != nil && w.drainBudget.Load() != nil
}

// drainQueueAtShutdown empties the accept queue of lfd once, right before a
// graceful shutdown closes the listener (stopAccepting, celeris#1589). The
// close used to reset every connection still in that queue: connections whose
// handshake the kernel had completed, and which on a port another process
// shares (a restart with Config.ReusePort) that process would have served. A
// listener's close takes it out of the SO_REUSEPORT group, so from then on
// the kernel hands new connections to the group's other listeners, or refuses
// them when there are none.
//
// The caller has cancelled the multishot accept (cancelAccept, which also
// handles the accept completions already posted) and cleared w.listenFD. Each
// connection is accepted with accept4 and goes to onAcceptedFD, as the
// pause's drain does (acceptQueuedOnPause): it takes a Config.MaxConns slot
// first, it is counted, and its first recv is armed; its response says
// Connection: close (shutdownBegun), and the normal graceful path closes it.
// At MaxConns the drain stops, and what is still queued is reset by the
// close. With TCP_DEFER_ACCEPT on (the default) every queued connection has
// its first bytes in the kernel.
//
// The drain does not wait for arrivals to stop. Its cap is one pass of the
// queue as it is when the drain begins: the queue's length is read once
// (portcheck.AcceptQueueLen), and the drain takes at most that many
// connections, ending at the first empty read (EAGAIN). A count, not a clock:
// it covers exactly the connections queued before the shutdown, whatever the
// machine's speed or the race detector does to the time a pass takes, and
// connections that keep arriving cannot extend it, because they are not in
// the count. The queue is at most the listen backlog, so the pass is bounded
// by that many accepts, a few milliseconds. What remains is the kernel's own
// window: a handshake still in progress, or a connection whose first bytes
// arrive, between the last accept and the close; the close resets it.
//
// It returns the queue's length when it began, the connections it accepted,
// and the length it left for the close.
func (w *Worker) drainQueueAtShutdown(ctx context.Context, lfd int) (queued, accepted, left int) {
	queued = portcheck.AcceptQueueLen(lfd)
	now := mono.Now()
	// One accept4 per queued connection: a retried one (ECONNABORTED, a
	// connection reset in the queue, or EINTR) uses its turn too.
	for i := 0; i < queued && accepted < len(w.conns); i++ {
		if w.abandoned.Load() {
			break // what is still queued is reset: Abandon has shut the listener down
		}
		// At Config.MaxConns nothing more is taken: what is still queued is
		// reset by the close, as MaxConns refuses it, and as the pause's drain
		// does (acceptQueuedOnPause). Every connection taken here gives its
		// slot back at its close (releaseConn), so each one takes a slot first.
		if w.limiter != nil && !w.limiter.TryAcquire() {
			break
		}
		newFD, _, err := unix.Accept4(lfd, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
		if err != nil {
			if w.limiter != nil {
				w.releaseConn()
			}
			if err == unix.EAGAIN {
				break
			}
			if w.acceptRetry(err) {
				continue
			}
			var errno unix.Errno
			_ = errors.As(err, &errno)
			w.errs.AcceptFailed(errno)
			break
		}
		accepted++
		// An Engine.Abandon that has run (celeris#1573; abandon_marked_1573.go):
		// the connection is closed, not registered, and the pass ends. Abandon
		// walked the conn table once and shut the listener down; what this pass
		// registers after that walk is in no table it read. The mark is read
		// before the registration (no OnConnect call, no table entry) and again
		// after it, which is the read that decides (the entry is put in the table
		// before it): a connection registered in between is closed here.
		if w.abandoned.Load() {
			closeFD(newFD)
			if w.limiter != nil {
				w.releaseConn()
			}
			break
		}
		n0 := len(w.liveConns)
		w.onAcceptedFD(ctx, newFD, now, false)
		if w.abandoned.Load() {
			w.closeConnsFrom(n0)
			break
		}
	}
	return queued, accepted, portcheck.AcceptQueueLen(lfd)
}

// afterShutdownDrain runs once the listener is closed. When the send drain
// has begun, it takes the snapshot of the requests in the kernel again
// (markUnreadAtShutdown): the connections the drain accepted, and those an
// accept completion brought since the first snapshot, have a request the
// worker has not read, and are waited for inside the floor and answered, as
// the ones of the first snapshot are. No connection arrives after this, so
// the look cannot be renewed (celeris#1229). Worker thread.
func (w *Worker) afterShutdownDrain(queued, accepted, left int) {
	if w.shutdownDrainStart != 0 {
		w.markUnreadAtShutdown()
	}
	if (accepted > 0 || left > 0) && w.logger != nil {
		w.logger.Debug("io_uring: shutdown drained the listener's accept queue before its close",
			"worker", w.id, "queued", queued, "accepted", accepted, "left_at_close", left)
	}
}

// readOnWhatTheDrainTook marks to be read on (gateRead, gateReadsOn) every conn
// that afterShutdownDrain's snapshot found with a request in the kernel, for the
// caller that raises refuseRecv right after the listener's close: the shutdown's
// linger stage (celeris#1695) holds the worker with conns lingering, and the
// refusal would drop the first request of a conn the drain accepted (or an
// accept completion brought) in that very call, whose recv completes after it.
// The conn would then be closed with an empty receive queue, a FIN for a request
// it was accepted for; before the linger stage the worker shut down at once and
// the kernel reset it. A conn the snapshot did not mark holds no request yet and
// is dropped when it sends one, as any conn is after the worker has looked
// (celeris#1229). A lingering conn is closing, not asked (h1Asked), so it is
// not marked. Only after a graceful shutdown's drain, whose snapshot this reads
// (the marks are stale otherwise); with no Engine.Shutdown the caller raises the
// refusal first and cancelAccept closes what it finds posted, unregistered, so
// no conn is accepted and left unread. Worker thread.
func (w *Worker) readOnWhatTheDrainTook() {
	if w.shutdownDrainStart == 0 || !w.gracefulShutdown() {
		return
	}
	for _, fd := range w.liveConns {
		if cs := w.conns[fd]; cs != nil && cs.shutdownUnread {
			cs.gateRead = true
		}
	}
}

// leaveOwedAtDone reports, for a worker of a graceful shutdown whose send
// drain has nothing left to wait for, whether its listener is
// still open with something it must not drop: connections in its accept queue,
// or a connection accepted since the drain's snapshot whose request is in the
// kernel, unread (an accept completion reaped on this pass arms the first recv
// that the next ring enter submits). Then the drain is held one more turn and
// the caller stops accepting (stopAccepting, which drains the queue and takes
// the snapshot again), instead of the shutdown closing the listener on them.
// With nothing of that, the shutdown goes straight on, as before, with no ring
// submit (TestDriverShutdownReleasesDescriptors). Worker thread.
func (w *Worker) leaveOwedAtDone() bool {
	if w.listenFD < 0 || !w.gracefulShutdown() {
		return false
	}
	if portcheck.AcceptQueueLen(w.listenFD) > 0 {
		return true
	}
	for _, fd := range w.liveConns {
		if cs := w.conns[fd]; cs != nil && !cs.shutdownUnread && w.h1Asked(cs) && socketUnread(cs) {
			return true
		}
	}
	found := false
	w.eachPostedRecv(func(cs *connState) bool {
		found = !cs.shutdownUnread && w.h1Asked(cs)
		return found
	})
	return found
}
