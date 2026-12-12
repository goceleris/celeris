//go:build linux

package iouring

import (
	"context"
)

// The stop path of a worker that Engine.Abandon has marked (celeris#1573).
//
// Abandon shuts down the listeners and every connection in the conn tables, from
// its own goroutine, and returns; the Start call returns with it. A worker that
// was not stuck in a handler is still running its shutdown drain meanwhile, and
// two places on that stop path take a connection into the table: cancelAccept's
// loop (an accept completion it reaps goes through processCQEUnlessMarked; a cancelled Listen that is not a graceful Shutdown closes it unregistered instead, celeris#1704) and the drain's
// accept pass (drainQueueAtShutdown). A connection registered there after
// Abandon walked the table is in no table Abandon read, so its socket is not
// shut down, and the iteration that registered it would submit its recv and
// run its handler after Start had returned.
//
// Both places read Worker.abandoned (set first by Engine.Abandon) around the
// registration, and by the same argument as the drain's other mark check: the
// connection is put in the table under connsMu (setConnSlot) BEFORE the load
// that follows it. If that load sees the mark down, Abandon's Store comes after
// it, so Abandon's walk takes connsMu after the insert and finds the
// connection. If it sees the mark up, the connection is closed here, and no recv
// or handler is ever started for it. A load made before the registration
// (below, "before") only spares the work and the OnConnect callback.
//
// Neither is the serving path: cancelAccept runs only when a listener is
// closed (a pause, or stopAccepting), and the drain's accept pass only in a
// graceful shutdown's stopAccepting.

// processCQEUnlessMarked is processCQE for the completions cancelAccept reaps
// while the worker waits for its accept to end. A marked worker starts nothing
// from them: an accept completion's descriptor is closed (nobody serves it), a
// recv completion is retired as endOwedOpsAtShutdown retires one (its bytes are
// dropped, the buffer it holds goes back, and nothing is dispatched), and every
// other completion is handled as before. Worker thread.
func (w *Worker) processCQEUnlessMarked(ctx context.Context, c *completionEntry, now int64) {
	ud := c.UserData
	switch op := ud & udMask; op {
	case udAccept:
		if w.abandoned.Load() { // before: nothing is registered
			// A poll of the limited accept (decodeGen != 0) reports a
			// readiness mask, not a descriptor; fixed files are the ring's.
			if c.Res >= 0 && !w.fixedFiles && decodeGen(ud) == 0 {
				closeFD(int(c.Res))
			}
			return
		}
		n0 := len(w.liveConns)
		w.processCQE(ctx, c, now)
		if w.abandoned.Load() { // after: what the accept registered is closed
			w.closeConnsFrom(n0)
		}
	case udRecv:
		if w.abandoned.Load() {
			w.retireRecvMarked(c, ud)
			return
		}
		w.processCQE(ctx, c, now)
	default:
		w.processCQE(ctx, c, now)
	}
}

// retireRecvMarked drops a recv completion of a marked worker: the op is
// retired (staleConnCQE: the conn's in-flight count, recvArmed) and the
// provided buffer it carries goes back, as handleRecv's closing branch does.
// The conn is not closed here: the worker's next iteration sees the mark and
// runs shutdown, which closes every connection. Worker thread.
func (w *Worker) retireRecvMarked(c *completionEntry, ud uint64) {
	fd := decodeFD(ud)
	if !w.staleConnCQE(c, fd, ud) && cqeHasBuffer(c.Flags) && w.bufRing != nil {
		w.bufRing.PushBuffer(cqeBufferID(c.Flags))
		w.hasBufReturns = true
	}
}

// closeConnsFrom closes the connections that joined liveConns from index n0 on:
// the ones an accept just registered on a marked worker, each with its first
// recv placed and no handler ever started. closeConn is the ordinary close of a
// conn with a recv armed (the number stays allocated until the recv's terminal
// completion; the socket is shut down, and nothing is dispatched for it). The
// fds are copied first: a close can take an entry out of liveConns. Worker
// thread.
func (w *Worker) closeConnsFrom(n0 int) {
	if len(w.liveConns) <= n0 {
		return
	}
	fds := append([]int(nil), w.liveConns[n0:]...)
	for _, fd := range fds {
		if cs := w.conns[fd]; cs != nil && !cs.fixedFile {
			w.closeConn(fd)
		}
	}
}
