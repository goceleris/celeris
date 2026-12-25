//go:build linux

package epoll

import (
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// The lingering close of a connection that the server ends after a response
// (celeris#1695), modelled on net/http's closeWriteAndWait: send the
// whole response, half-close (SHUT_WR, the FIN behind the response), read and
// discard what the client still sends until its own FIN or a bound, then
// close. A close(2) with bytes unread in the receive queue is a reset (Linux
// tcp_close), and a reset purges the send queue: a client that pipelined its
// next request, or kept sending a body, lost the tail of the response, and an
// orphaned socket answers every byte that arrives after the close with a reset
// too. Only the server's own close after a response it queued lingers
// (conn.H1State.EndedByServer): a client's close does not (it does not send
// behind its own Connection: close, and churn workloads close that way), and
// neither does a close with no response or with a response already lost.
//
// The shutdown's linger stage (lingerAtShutdown) takes HTTP/2 conns too
// (celeris#1796): by then every response byte is in the kernel, and the client
// still sends WINDOW_UPDATEs (and SETTINGS acks, PINGs) as it reads, which a
// bare close(2) answers with a reset. Every other server close of an HTTP/2
// conn closes as before.

// Linger states of a conn (connState.linger).
const (
	lingerNone   uint8 = iota
	lingerOwed         // the verdict ends the conn after its response: linger once it has drained
	lingerActive       // SHUT_WR sent; the conn is read and discarded until endLinger
	// lingerAtStop: half-closed by the shutdown's linger stage, which phase 3
	// closes; lingerActive conns still lingering there began before the
	// shutdown and are told to OnDisconnect as their close would have told it.
	lingerAtStop
)

// lingerTime is how long a lingering conn is kept once the peer has
// acknowledged the whole response and the FIN (net/http's rstAvoidanceDelay).
// Before that the conn is still delivering its response and the closing
// drain's bound applies (closingDrainBound: no acknowledged byte for that
// long ends it).
const lingerTime = 500 * time.Millisecond

// lingerMaxBytes bounds what a lingering conn reads and discards, from the
// start of its linger to its close (net/http's maxPostHandlerReadBytes). A peer
// that sends more is closed at once: the reset is its own doing.
const lingerMaxBytes = 256 << 10

// lingerPoll is how often the sweep looks at a lingering conn whose response
// is still in the send queue. Most lingering conns end on the peer's FIN
// (EPOLLRDHUP) long before; the sweep is not held at its floor for them.
const lingerPoll = 100 * time.Millisecond

// lingerPollNanos is lingerPoll for the mono clock's arithmetic.
const lingerPollNanos = int64(lingerPoll)

// beginLinger starts the lingering close of cs, an HTTP/1 conn whose response
// has all reached the kernel and whose protocol state closeConn has torn down:
// SHUT_WR (the client sees the end of the response at once, as before), then
// the conn stays in the table, the live set, connCount and its Config.MaxConns
// slot, registered for EPOLLRDHUP only (with EPOLLERR and EPOLLHUP, which
// epoll always reports): no EPOLLIN, so drainRead is never called for it and
// the read path is unchanged. The peer's FIN arrives as EPOLLRDHUP
// (onPeerHalfClose), a reset as EPOLLERR/EPOLLHUP (closeConn); the MOD
// re-polls the socket, so a FIN that came earlier is reported now. The
// sweep's lingerStep reads what the peer sends meanwhile and applies the
// bounds. It reports false (the caller closes as before) when the linger is
// switched off or the socket refuses the half-close or the MOD. Loop thread.
func (l *Loop) beginLinger(cs *connState) bool {
	if !lingerOn {
		return false
	}
	if unix.Shutdown(cs.fd, unix.SHUT_WR) != nil {
		return false
	}
	ev := cs.epollEvent(unix.EPOLLRDHUP | unix.EPOLLET)
	if unix.EpollCtl(l.epollFD, unix.EPOLL_CTL_MOD, cs.fd, &ev) != nil {
		return false
	}
	cs.linger = lingerActive
	cs.epollOut = false
	cs.peerClosed = true
	cs.writeSince = 0
	now := mono.Now()
	if cs.closeSince == 0 {
		// The closing drain's clock, which a conn that closed with nothing
		// queued did not start: the response's delivery is dated from here.
		cs.closeSince = now
		cs.closeAckedKnown = false
		cs.closeSampled = 0
		// The first look at the stamp, as markClosing asks for a closing
		// drain's (the sweep's start-of-clock rule, celeris#1430): one walk at
		// the next tick, at most a sweepFloor on; lingerStep then dates the
		// conn's later looks itself.
		l.lowerNextDue(cs.closeSince)
	}
	// Reused while lingering (both idle on a closing HTTP/1 conn):
	// drainDeadline is when lingerTime ends once the send queue is empty,
	// closePending the bytes discarded so far.
	cs.drainDeadline = 0
	cs.closePending = 0
	l.lowerNextDue(now + lingerPollNanos)
	return true
}

// lingerStep is one look at a lingering conn, by the sweep and by the
// shutdown's linger stage: it discards what the peer sent, and reports
// whether the linger is over (the peer's FIN, an error, the byte bound once
// the response is delivered, the time bound) and, if not, when the next look
// is due.
//
// The byte bound never cuts a response still being delivered (HARD 1): once
// lingerMaxBytes are discarded the conn is read no more (the client's window
// closes and its writes stall), and it is closed at once only when the send
// queue is empty; until then the closing drain's bound governs it.
//
// While the send queue holds bytes (TIOCOUTQ: unsent and unacknowledged,
// counting the FIN) the response is still being delivered, and the bound is
// the closing drain's: no acknowledged byte for closingDrainBound
// (noteClosingAcked). Once it is empty the peer has the whole response and the
// FIN, and lingerTime runs from that moment; acknowledgements do not move it.
func (l *Loop) lingerStep(cs *connState, now int64) (done bool, next int64) {
	if l.lingerDiscard(cs) {
		return true, 0
	}
	q, err := unix.IoctlGetInt(cs.fd, unix.TIOCOUTQ)
	if err != nil {
		return true, 0
	}
	if q == 0 {
		if cs.closePending >= lingerMaxBytes {
			return true, 0 // delivered, and the client sent its fill
		}
		if cs.drainDeadline == 0 {
			cs.drainDeadline = now + int64(lingerTime)
		}
		if now >= cs.drainDeadline {
			return true, 0
		}
		// Looked at every lingerPoll meanwhile, so the byte bound ends a
		// client that keeps sending before the time bound does.
		return false, min(cs.drainDeadline, now+lingerPollNanos)
	}
	bound := l.closingDrainBound()
	if time.Duration(now-cs.closeSampled) >= bound/4 ||
		(time.Duration(now-cs.closeSince) > bound && cs.closeSampled <= cs.closeSince+int64(bound)) {
		l.noteClosingAcked(cs, now)
	}
	if time.Duration(now-cs.closeSince) > bound {
		return true, 0
	}
	return false, now + lingerPollNanos
}

// lingerHolds reports whether a lingering conn must not be closed on an event
// (the peer's FIN, a hang-up): it has stopped reading at the byte bound, so
// bytes may be unread, and its send queue still holds the response, which a
// close with bytes unread would reset. The sweep's lingerStep ends such a conn
// once the queue is empty, or by the closing drain's clock. An ioctl that fails
// says no: the socket is gone. Cold: called on those events only.
func lingerHolds(cs *connState) bool {
	if cs.closePending < lingerMaxBytes {
		return false
	}
	q, err := unix.IoctlGetInt(cs.fd, unix.TIOCOUTQ)
	return err == nil && q > 0
}

// lingerDiscard reads and discards what the peer of a lingering conn has sent,
// into the conn's own read buffer (no request is parsed on it any more), until
// the socket has nothing more or lingerMaxBytes have been discarded in all,
// after which it reads nothing (lingerStep decides on that). It reports whether
// the linger is over: the peer's FIN (a read of 0) or a read error.
func (l *Loop) lingerDiscard(cs *connState) (over bool) {
	buf := cs.buf
	if len(buf) == 0 {
		buf = make([]byte, 4096)
	}
	for {
		if cs.closePending >= lingerMaxBytes {
			return false
		}
		n, err := unix.Read(cs.fd, buf[:min(len(buf), lingerMaxBytes-cs.closePending)])
		switch {
		case err == unix.EAGAIN || err == unix.EWOULDBLOCK:
			return false
		case err == unix.EINTR:
			continue
		case err != nil, n <= 0:
			return true
		}
		cs.closePending += n
	}
}

// endLinger is the real close of a lingering conn: what the peer sent since
// the last look is discarded (within the byte bound), so that close(2) finds
// no unread byte and sends no reset, then the descriptor is closed and the
// conn leaves the live set, the counts and its Config.MaxConns slot, and
// OnDisconnect runs (finishClose), exactly once: every path that ends a
// lingering conn (the peer's FIN, a hang-up or error, the sweep's bounds)
// comes here, and the slot is cleared first, so a second event finds nothing.
// Loop thread.
func (l *Loop) endLinger(cs *connState) {
	fd := cs.fd
	l.lingerDiscard(cs)
	_ = unix.EpollCtl(l.epollFD, unix.EPOLL_CTL_DEL, fd, nil)
	l.driverMu.Lock()
	l.conns[fd] = nil
	l.driverMu.Unlock()
	_ = unix.Close(fd)
	l.finishClose(cs, fd, cs.detachMu != nil)
}

// lingerAtShutdown is the shutdown's linger stage (phase 2c, celeris#1695),
// after the send drain and before phase 3 closes every conn: each HTTP/2
// conn (celeris#1796), and each HTTP/1 conn that is not hijacked and not
// truly detached (its middleware owns it; one marked to close once sent is
// not, celeris#1768), is half-closed now, if it was not lingering already,
// and all of them linger together, in one poll loop on POLLIN|POLLRDHUP,
// each until its own end (lingerStep) or until what is left of the
// shutdown's budget is spent (lingerShutdownEnd), whichever comes first.
// One wait for all conns, never one per conn, so the stage adds nothing
// past the budget. Phase 3 then closes them, after one more discard. Loop
// thread, after phase 2: no dispatch goroutine is left.
func (l *Loop) lingerAtShutdown(drainStart time.Time) {
	if !lingerOn {
		return
	}
	start := time.Now()
	now := mono.Now()
	var held []*connState
	for i := len(l.liveConns) - 1; i >= 0; i-- {
		cs := l.liveConns[i]
		if cs.hijacked.Load() {
			continue
		}
		if cs.linger != lingerActive {
			// An HTTP/2 conn lingers whatever its h1State (celeris#1796):
			// its streams are closed and no more is written after SHUT_WR.
			// A detached HTTP/1 conn is its middleware's, unless it is marked
			// to close once sent (celeris#1768).
			if !cs.detected || (cs.h2State == nil && (cs.h1State == nil || (cs.h1State.Detached.Load() &&
				cs.h1State.IdleDeadlineNs.Load() != stream.IdleDeadlineCloseWhenSent))) {
				continue
			}
			if unix.Shutdown(cs.fd, unix.SHUT_WR) != nil {
				continue
			}
			cs.linger = lingerAtStop
			cs.drainDeadline = 0
			cs.closePending = 0
			if cs.closeSince == 0 {
				cs.closeSince = now
				cs.closeAckedKnown = false
				cs.closeSampled = 0
			}
		}
		held = append(held, cs)
	}
	end, bounded := l.lingerShutdownEnd(start, drainStart)
	var fds []unix.PollFd
	for len(held) > 0 {
		now = mono.Now()
		next := int64(0)
		keep := held[:0]
		for _, cs := range held {
			done, at := l.lingerStep(cs, now)
			if done {
				continue
			}
			keep = append(keep, cs)
			if next == 0 || at < next {
				next = at
			}
		}
		clear(held[len(keep):])
		held = keep
		if len(held) == 0 {
			return
		}
		wait := time.Duration(next - now)
		if bounded {
			left := time.Until(end)
			if left <= 0 {
				return
			}
			wait = min(wait, left)
		} else if l.lingerBudgetDone() {
			return
		}
		wait = max(min(wait, shutdownSendDrainPoll), time.Millisecond)
		fds = fds[:0]
		for _, cs := range held {
			if cs.closePending >= lingerMaxBytes {
				// Read no more: its unread bytes, and a FIN behind them, would
				// wake the poll at once and spin it. It is looked at at its next
				// look (wait), which lingerStep returned.
				continue
			}
			fds = append(fds, unix.PollFd{Fd: int32(cs.fd), Events: unix.POLLIN | unix.POLLRDHUP})
		}
		// With no fd the poll is a sleep until the next look.
		if _, err := unix.Poll(fds, int(wait/time.Millisecond)); err != nil && err != unix.EINTR {
			return
		}
	}
}

// lingerShutdownEnd is when the shutdown's linger stage must end, begun at
// start: what is left of the budget the last Engine.Shutdown handed over
// (drainBudget), its ctx's deadline, capped by WriteTimeout from drainStart,
// the start of the send drain, when that is set: the cap the send drain has
// (sendDrainWait), not a second one. A budget already spent or cancelled
// (the send drain used it) leaves nothing: Shutdown must still return at its
// ShutdownTimeout (celeris#1573). With no budget handed over (a loop that
// stops alone) the stage gets lingerTime. bounded false: a live budget with no
// deadline, which the stage waits on until it is done (lingerBudgetDone), each
// conn still ending by its own bounds.
func (l *Loop) lingerShutdownEnd(start, drainStart time.Time) (end time.Time, bounded bool) {
	if l.drainBudget == nil {
		return start.Add(lingerTime), true
	}
	p := l.drainBudget.Load()
	if p == nil {
		return start.Add(lingerTime), true
	}
	if (*p).Err() != nil {
		return start, true
	}
	ext, ok := (*p).Deadline()
	if wt := l.cfg.WriteTimeout; wt > 0 && (!ok || drainStart.Add(wt).Before(ext)) {
		ext, ok = drainStart.Add(wt), true
	}
	return ext, ok
}

// lingerBudgetDone reports whether the shutdown budget with no deadline that
// the linger stage waits on is done.
func (l *Loop) lingerBudgetDone() bool {
	if l.drainBudget == nil {
		return true
	}
	p := l.drainBudget.Load()
	return p == nil || (*p).Err() != nil
}
