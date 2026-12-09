//go:build linux

package epoll

import (
	"context"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/portcheck"
)

// drainQueueAtShutdown empties the listener's accept queue once, right before
// a graceful shutdown closes the listener (stopAccepting, celeris#1589). The
// close used to reset every connection still in that queue: connections whose
// handshake the kernel had completed, and which on a port another process
// shares (a restart with Config.ReusePort) that process would have served. A
// listener's close takes it out of the SO_REUSEPORT group, so from then on
// the kernel hands new connections to the group's other listeners, or refuses
// them when there are none.
//
// Each connection accepted here is registered as acceptAll registers any, and
// its request is read and dispatched at once (drainRead): the shutdown that
// follows closes a connection it has read nothing from. Its response says
// Connection: close (shutdownBegun), and the normal graceful path closes it.
// With TCP_DEFER_ACCEPT on (the default) every queued connection has its
// first bytes in the kernel; one TCP_DEFER_ACCEPT still holds back is not in
// the queue, and a silent one the kernel handed over at the option's timeout
// is accepted and closed with nothing to answer.
//
// The drain does not wait for arrivals to stop. Its cap is one pass of the
// queue as it is when the drain begins: the queue's length is read once
// (portcheck.AcceptQueueLen), and the drain takes at most that many
// connections, in acceptAll's batches (at most one batch, acceptAllCap, more
// under a flood), ending at the first empty read (EAGAIN). A count, not a
// clock: it covers exactly the connections queued before the shutdown,
// whatever the machine's speed or the race detector does to the time a pass
// takes, and connections that keep arriving cannot extend it, because they
// are not in the count. The queue is at most the listen backlog, so the pass
// is bounded by that many accepts, a few milliseconds. What remains is the
// kernel's own window: a handshake still in progress, or a connection whose
// first bytes arrive, between the last accept and the close; the close
// resets it, and the loop logs at Debug how many it left.
//
// It closes the listener itself (closeListenerNow) right after the accept
// pass and before it reads the drained connections' requests, so that the
// time their handlers take does not widen that window.
//
// An Engine.Abandon that has run (Engine.abandoned) ends the drain at the
// accept pass (celeris#1573): the connections the pass accepted are not read
// or answered. Abandon reads each loop's epoll set once and shuts down what
// that set listed, so a connection registered after the read is in no set it
// will shut down, and answering it would send bytes to a client after the
// abandon. The mark is read after the pass, which registered the connections,
// and Abandon sets it before it reads any set: a connection registered before
// the read is shut down by Abandon and one registered after it finds the mark.
// The drain shuts its own connections down (shutdown, not close: the loop
// closes them as it does any conn), so their peers see the end of the stream.
//
// Loop thread, with the listener open.
func (l *Loop) drainQueueAtShutdown() {
	queued := portcheck.AcceptQueueLen(l.listenFD)
	var fds []int
	if queued > 0 {
		first := len(l.liveConns)
		ctx := context.Background()
		for range queued/acceptAllCap + 1 {
			if l.acceptAll(ctx, mono.Now()) != acceptCapped {
				break
			}
		}
		// The descriptors, before any request is read: a request read below
		// can close its conn, which takes it out of liveConns.
		for _, cs := range l.liveConns[first:] {
			fds = append(fds, cs.fd)
		}
	}
	left := portcheck.AcceptQueueLen(l.listenFD)
	l.closeListenerNow()
	if a := l.abandoned; a != nil && len(fds) > 0 && a.Load() {
		shut := 0
		for _, fd := range fds {
			if l.conns[fd] != nil && unix.Shutdown(fd, unix.SHUT_RDWR) == nil {
				shut++
			}
		}
		if h := testHookMarked.Load(); h != nil {
			(*h)("drain", shut)
		}
		return
	}
	now := mono.Now()
	for _, fd := range fds {
		if l.conns[fd] != nil {
			l.drainRead(fd, now)
		}
	}
	if (len(fds) > 0 || left > 0) && l.logger != nil {
		l.logger.Debug("epoll: shutdown drained the listener's accept queue before its close",
			"loop", l.id, "queued", queued, "accepted", len(fds), "left_at_close", left)
	}
}
