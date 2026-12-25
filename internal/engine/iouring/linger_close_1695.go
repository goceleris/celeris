//go:build linux

package iouring

import (
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// The lingering close of a connection that the server ends after a response
// (celeris#1695), the io_uring twin of epoll's
// (internal/engine/epoll/linger_close_1695.go), modelled on net/http's
// closeWriteAndWait: the whole response sent, then a half-close (SHUT_WR),
// then what the client still sends is read and discarded until its own FIN or
// a bound, and only then the close. A close(2) with bytes unread is a reset,
// which destroys what the send queue still holds of the response. Only the
// server's own close after a response it queued lingers
// (conn.H1State.EndedByServer); a client's close, a close with no response, a
// lost response and a truly detached stream (except one marked to close once
// sent, closeWhenSent, celeris#1768) do not. HTTP/2 conns linger at the
// shutdown only (celeris#1796, lingerAtShutdown): nothing else marks them
// lingerOwed.
//
// The conn keeps its table slot, the live set, connCount and its
// Config.MaxConns slot until the real close (endLinger, then finishClose's
// usual tail: the cancel of the armed recv, the descriptor held while the
// kernel owes an op that names it, the deferred release). One recv stays
// armed on it, into cs.buf or a provided buffer, which handleRecv returns at
// once; a recv result of 0 is the client's FIN.

// Linger states of a conn (connState.linger).
const (
	lingerNone   uint8 = iota
	lingerOwed         // the verdict ends the conn after its response: linger at its close
	lingerDone         // endLinger ran: the close is the real one
	lingerActive       // SHUT_WR sent; read and discarded until endLinger (lingering: linger >= lingerActive)
	lingerAtStop       // as lingerActive, begun by the shutdown's linger stage (Worker.shutdown tells OnDisconnect only for lingerActive)
)

// lingerTimeNanos is how long a lingering conn is kept once the peer has
// acknowledged the whole response and the FIN (net/http's rstAvoidanceDelay).
const lingerTimeNanos = int64(500 * time.Millisecond)

// lingerMaxBytes bounds what a lingering conn reads and discards (net/http's
// maxPostHandlerReadBytes).
const lingerMaxBytes = 256 << 10

// lingerPollNanos is how often the sweep looks at a lingering conn whose
// response is still in the send queue. Most end on the client's FIN first.
const lingerPollNanos = int64(100 * time.Millisecond)

// prepShutdown prepares an IORING_OP_SHUTDOWN of fd with how; fixed: fd is a
// fixed file index (IOSQE_FIXED_FILE: the op resolves its file through the
// table, as every op that takes a file does, kernel 5.11+). Its success is not
// reported (CQE_SKIP_SUCCESS).
func prepShutdown(sqePtr unsafe.Pointer, fd int, how int, fixed bool) {
	sqe := (*[sqeSize]byte)(sqePtr)
	sqe[0] = opSHUTDOWN
	flags := uint8(sqeCQESkipSuccess)
	if fixed {
		flags |= sqeFixedFile
	}
	sqe[1] = flags
	*(*int32)(unsafe.Pointer(&sqe[4])) = int32(fd)
	*(*uint32)(unsafe.Pointer(&sqe[24])) = uint32(how)
}

// beginLinger starts the lingering close of cs at its close (finishClose,
// finishCloseDetached), once its protocol state is torn down and no send is
// in flight: SHUT_WR (by syscall, or by IORING_OP_SHUTDOWN for a fixed
// file, which has no descriptor of its own), the conn marked closing (so it
// is read no more as HTTP, takes no hand-off and is skipped by the
// shutdown's gate), one recv armed. It reports false, and the caller closes
// as before, when the linger is off, the conn is not lingerable
// (lingerableProtocol), or the half-close cannot be placed. Worker thread.
func (w *Worker) beginLinger(fd int, cs *connState) bool {
	if !lingerOn || cs.forceRSTClose || cs.sending || cs.zcNotifPending || len(cs.heldSends) > 0 {
		return false
	}
	if !lingerableProtocol(cs) {
		return false
	}
	if cs.recvPaused || cs.recvCancelPending > 0 || cs.transplantReap > 0 {
		return false
	}
	if cs.fixedFile {
		sqe := w.ring.GetSQE()
		if sqe == nil {
			return false
		}
		prepShutdown(sqe, fd, unix.SHUT_WR, true)
		setSQEUserData(sqe, encodeUserData(udProvide, fd))
	} else if unix.Shutdown(fd, unix.SHUT_WR) != nil {
		return false
	}
	w.removeDirty(cs)
	cs.linger = lingerActive
	cs.lingerBytes = 0
	cs.lingerDue = 0
	cs.closing = true
	cs.lastActivity = w.cachedNow
	bound := w.closingDrainBound()
	w.dueAt(cs.lastActivity+bound+1, w.cachedNow)
	w.dueAt(w.cachedNow+lingerPollNanos, w.cachedNow)
	if !cs.recvArmed {
		// SQ full: the sweep's next look arms it (sweepLinger).
		_ = w.prepareRecv(cs, cs.buf)
	}
	return true
}

// lingerableProtocol reports whether cs's protocol lets it linger: an HTTP/2
// conn (celeris#1796), or a plain HTTP/1 one, not truly detached (its
// middleware owns it) unless it is marked to close once sent (celeris#1768).
// Close paths only.
func lingerableProtocol(cs *connState) bool {
	switch engine.Protocol(cs.protocol.Load()) {
	case engine.H2C:
		return true
	case engine.HTTP1:
		return cs.h1State != nil && (!cs.h1State.Detached.Load() ||
			cs.h1State.IdleDeadlineNs.Load() == stream.IdleDeadlineCloseWhenSent)
	}
	return false
}

// lingerRecv is handleRecv for a lingering conn: the provided buffer goes back
// at once, the bytes are counted and dropped, and a terminal recv is armed
// again. The client's FIN (0), an error, or the byte bound ends the linger.
//
// The byte bound never cuts a response still being delivered (HARD 1): at
// lingerMaxBytes the conn is read no more (no recv re-armed; a multishot one
// is cancelled, and its -ECANCELED is not an end), so the client's window
// closes and its writes stall, and it is closed at once only when its send
// queue is empty; until then sweepLinger's delivery bound governs it.
func (w *Worker) lingerRecv(c *completionEntry, fd int, cs *connState) {
	if cqeHasBuffer(c.Flags) && w.bufRing != nil {
		w.bufRing.PushBuffer(cqeBufferID(c.Flags))
		w.hasBufReturns = true
	}
	full := cs.lingerBytes >= lingerMaxBytes
	if c.Res <= 0 {
		if c.Res == -105 && w.bufRing != nil { // ENOBUFS: the multishot recv ended for want of buffers
			// The buffers go back at the end of this pass; the sweep's next
			// look arms the recv again (no re-arm here, which an empty ring
			// would answer with ENOBUFS at once).
			w.bufRing.PublishBuffers()
			return
		}
		if full && c.Res == -int32(unix.ECANCELED) {
			return // the cancel of a full linger's recv
		}
		w.endLinger(fd, cs)
		return
	}
	if full {
		return // a multishot completion behind the cancel
	}
	cs.lingerBytes += uint32(min(c.Res, lingerMaxBytes))
	if cs.lingerBytes >= lingerMaxBytes {
		if !cs.fixedFile && !socketOwesOutput(fd) {
			w.endLinger(fd, cs) // delivered, and the client sent its fill
			return
		}
		if cs.recvArmed {
			_ = w.cancelRecvOp(fd, cs) // multishot: read no more
		}
		return
	}
	if !cs.recvArmed {
		_ = w.prepareRecv(cs, cs.buf)
	}
}

// sweepLinger is checkTimeouts' look at a lingering conn. While the send queue
// holds bytes (TIOCOUTQ: unsent and unacknowledged, the FIN included) the
// response is still being delivered and the closing drain's bound applies (no
// acknowledged byte for closingDrainBound, noteClosingAcked). Once it is empty
// the client has the whole response and the FIN, and lingerTimeNanos runs from
// that moment. A fixed file cannot be asked (no descriptor): it gets the
// closing drain's bound from the start of its linger. Each look lowers the
// next one itself (dueAt).
//
// A fixed file is the exception: it has no descriptor of its own, so neither
// TIOCOUTQ nor TCP_INFO can be asked (io_uring's SOCKET_URING_OP_SIOCOUTQ
// command needs kernel 6.7 and no tier probes it), and its linger is bounded
// by the client's FIN, the byte bound, or max(5 s, WriteTimeout) from its
// start. Fixed files are opt-in and unsupported
// (CELERIS_IOURING_FIXED_FILES=1). There a handler's Connection: close does
// not end the connection at all (conn.H1State.HandlerCloseStays, as before
// celeris#1695), so the handler-close case adds no truncation; what lingers
// with this bound is the shutdown's close, the error answers and CloseAfter,
// each of which closed at once before, and Shutdown still ends by its
// ShutdownTimeout. A delivery-measured linger for fixed files is celeris#1699.
func (w *Worker) sweepLinger(fd int, cs *connState, now int64) {
	if !cs.recvArmed && cs.lingerBytes < lingerMaxBytes {
		_ = w.prepareRecv(cs, cs.buf)
	}
	bound := w.closingDrainBound()
	if cs.fixedFile {
		if now-cs.lastActivity > bound {
			w.endLinger(fd, cs)
			return
		}
		w.dueAt(cs.lastActivity+bound+1, now)
		return
	}
	q, err := unix.IoctlGetInt(fd, unix.TIOCOUTQ)
	if err != nil {
		w.endLinger(fd, cs)
		return
	}
	if q == 0 {
		if cs.lingerBytes >= lingerMaxBytes {
			w.endLinger(fd, cs) // delivered, and the client sent its fill
			return
		}
		if cs.lingerDue == 0 {
			cs.lingerDue = now + lingerTimeNanos
		}
		if now >= cs.lingerDue {
			w.endLinger(fd, cs)
			return
		}
		w.dueAt(cs.lingerDue, now)
		return
	}
	if now-cs.closeSampled >= bound/4 || (now-cs.lastActivity > bound && cs.closeSampled <= cs.lastActivity+bound) {
		w.noteClosingAcked(cs, now)
	}
	if now-cs.lastActivity > bound {
		w.endLinger(fd, cs)
		return
	}
	w.dueAt(now+lingerPollNanos, now)
}

// endLinger is the real close of a lingering conn: what the client sent since
// the last recv is discarded (a real descriptor, within the byte bound), so
// the close finds nothing unread, then finishClose's usual tail runs: the live
// set, the counts, the MaxConns slot and OnDisconnect, the cancel of the
// recv still armed, and the close of the descriptor once the kernel owes no op
// that names it. Exactly once: lingerDone keeps beginLinger from starting
// again, and finishClose clears the slot, so a later CQE is stale. Worker
// thread.
func (w *Worker) endLinger(fd int, cs *connState) {
	cs.linger = lingerDone
	if !cs.fixedFile {
		var scratch [4096]byte
		for cs.lingerBytes < lingerMaxBytes {
			n, _, err := unix.Recvfrom(fd, scratch[:], unix.MSG_DONTWAIT)
			if err == unix.EINTR {
				continue
			}
			if err != nil || n <= 0 {
				break
			}
			cs.lingerBytes += uint32(n)
		}
	}
	w.removeDirty(cs)
	w.finishCloseAny(fd, cs)
}

// closeWhenSent closes a detached conn marked
// stream.IdleDeadlineCloseWhenSent (celeris#1768) as after a response that said
// Connection: close: closeConn defers itself behind what is still to be sent,
// under the closing drain's bound, and the close after a delivered response
// lingers (celeris#1695). Worker thread, from the sweep; a conn whose lock is
// held is met again at the next one.
//
//go:noinline
func (w *Worker) closeWhenSent(cs *connState, fd int) {
	mu := cs.detachMu
	if !mu.TryLock() {
		return
	}
	if !cs.writeRefused {
		cs.linger = lingerOwed
	}
	mu.Unlock()
	cs.stallSince = 0 // the stream's stall clock ends here
	w.closeConn(fd)
}

// lingerAtShutdown is the shutdown's linger stage (celeris#1695), run by
// the worker's loop once its send drain is done, while the ring still
// serves: every conn lingerableProtocol admits (plain HTTP/1, a detached
// one marked to close once sent, and HTTP/2) that still holds output in the
// kernel (a fixed file, which cannot be asked, always) is closed the way a
// server close is, so it lingers (beginLinger, at its close). The loop goes
// on serving the lingering conns' recvs, and its sweep their bounds; the
// stage is over when none is left (true), and the drain's end (drainEnd,
// what is left of the budget) ends it first: the caller then shuts the
// worker down. The other conns are closed by shutdown as before. Worker
// thread.
func (w *Worker) lingerAtShutdown() (over bool) {
	if !lingerOn {
		return true
	}
	active := false
	for i := len(w.liveConns) - 1; i >= 0; i-- {
		fd := w.liveConns[i]
		cs := w.conns[fd]
		if cs == nil {
			continue
		}
		if cs.linger >= lingerActive {
			active = true
			continue
		}
		if cs.closing || cs.linger == lingerDone || !cs.detected || cs.writeEnded.Load() {
			continue
		}
		if !lingerableProtocol(cs) {
			continue
		}
		if !cs.fixedFile && !socketOwesOutput(fd) {
			continue
		}
		cs.linger = lingerOwed
		w.closeConn(fd)
		if w.conns[fd] == cs && cs.linger == lingerActive {
			cs.linger = lingerAtStop
			active = true
		}
	}
	return !active
}

// socketOwesOutput reports whether fd's socket has bytes in its send queue
// (unsent or unacknowledged): a close now could cut a response still in
// flight. Only output counts: a conn whose response is all delivered has
// nothing for a linger to protect, and at the shutdown it is closed at the
// moment it was before (a conn holding only an unread request it will not be
// answered, celeris#1229, included). An ioctl that fails counts as yes.
func socketOwesOutput(fd int) bool {
	out, err := unix.IoctlGetInt(fd, unix.TIOCOUTQ)
	return err != nil || out != 0
}
