//go:build linux

package epoll

import (
	"errors"
	"net"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// What Engine.Abandon needs to reach a loop's listener without reading the
// loop's epoll set (celeris#1573). Loop.listenFD is the loop thread's own: it is
// written and closed there with no lock, and PauseAccept/ResumeAccept replace
// it, so another goroutine cannot read it. The loop publishes, when it creates
// its listener, the descriptor number AND the socket's inode in one atomic
// pointer. Abandon uses the pair as the abandon package uses a listing of an
// epoll set: it duplicates the number and shuts the duplicate down only if the
// duplicate names the published inode (abandon.Shutdown), so a number the loop
// has closed (and the process has reissued to another file, or to a socket with
// another inode) is left alone, and a number that is still the loop's listener
// is reached whatever the loop does next. A listener the loop re-creates after
// a pause is not published again (that is runLoop's accept-resume step, which
// this does not touch): it is reached by Abandon's walk of the epoll set.
// errAbandonedStart1573 is what a loop reports as its ready when an Abandon
// ran before it bound: Listen then returns nil, as it does for an Abandon that
// ran before its port hold.
var errAbandonedStart1573 = errors.New("epoll: abandoned before the listener was bound")

type listenRef struct {
	fd   int
	ino  uint64
	port int // the port the listener is bound to (getsockname at publication)
}

// publishListenRef records fd, the loop's new listener, for Abandon. Loop
// thread, once per loop, at its start. A failed fstat publishes nothing: the
// walk of the epoll set reaches the listener instead.
func (l *Loop) publishListenRef(fd int) {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return
	}
	port := 0
	switch a := mustSockname(fd).(type) {
	case *unix.SockaddrInet4:
		port = a.Port
	case *unix.SockaddrInet6:
		port = a.Port
	}
	l.listenRef.Store(&listenRef{fd: fd, ino: st.Ino, port: port})
}

// mustSockname is Getsockname with the error dropped: a failure leaves the port
// 0, and the ref then serves no port (Abandon falls back to the address Listen
// published, or to the walk).
func mustSockname(fd int) unix.Sockaddr {
	sa, _ := unix.Getsockname(fd)
	return sa
}

// abandonPort is the port Engine.Abandon works on: the address Listen has
// published, or, in the gap between the loops' ready and that publication, the
// port of a listener a loop has already published (listenRef). 0 means nothing
// listens yet that Abandon could reach; Listen's own check after it publishes
// (abandonAfterPublish) covers that case.
func (e *Engine) abandonPort() int {
	if tcp, ok := e.Addr().(*net.TCPAddr); ok && tcp.Port != 0 {
		return tcp.Port
	}
	for _, l := range e.loopSnapshot() {
		if l == nil {
			continue
		}
		if r := l.listenRef.Load(); r != nil && r.port != 0 {
			return r.port
		}
	}
	return 0
}

// testHookBeforeAddrStore, when set, is called by Listen after every loop is
// ready and before it publishes the address: a test that blocks in it makes an
// Abandon run in that gap (celeris#1573). Tests only; one atomic load on the
// start path, once per Listen.
var testHookBeforeAddrStore atomic.Pointer[func()]

// testHookMarked, when set, is called by the marked shutdown paths with the
// site that shut connections down ("drain" for drainQueueAtShutdown's accept
// pass, "sweep" for the loop's walk of its table, "pause" for the pause's
// accept pass, "adopt" for an adoption) and how many it shut. Tests
// only; loaded only on a marked path, which is the shutdown path, so it costs
// nothing anywhere else.
var testHookMarked atomic.Pointer[func(site string, n int)]

// testHookAbandonMarked, when set, is called by Engine.Abandon right after it
// has raised the mark and before it shuts anything down. Tests only; one
// atomic load per Abandon.
var testHookAbandonMarked atomic.Pointer[func()]

// shutdownConnsMarked is the marked loop's sweep (celeris#1573): once it has
// seen the cancel and the mark, a loop serves nothing more, so it shuts down
// every connection in its table, not only the ones its own drain accept pass
// took. A connection registered after Abandon read the epoll set is in no set
// Abandon will shut down, and the loop would read it and answer it.
//
// The sockets are shut down (SHUT_RDWR), not closed, as Abandon's walk does: a
// write a handler makes meanwhile is refused (EPIPE) and cannot reach a socket
// that was given the same number. The loop does not go back to epoll_wait for
// them: poolWaitSettled answers true for a swept loop, so the same pass runs
// shutdown, which closes them (its phase 0 and phase 3), and nothing reads a
// socket or dispatches a handler after the sweep. A request already read, whose
// handler is running or queued behind one, may finish: its writes are refused
// and its connection ends. A request still in the kernel's receive queue is not
// read at all. Hijacked conns are skipped: the descriptor is the caller's, and
// may be closed.
//
// driverMu is held (shared) across the walk. hijackConn clears a conn's slot
// under it before it closes the descriptor, so a conn whose slot is still its
// own has an open descriptor that only this thread closes; the check and the
// shutdown cannot straddle a close. Loop thread, once.
func (l *Loop) shutdownConnsMarked(site string) {
	n := 0
	l.driverMu.RLock()
	for _, cs := range l.liveConns {
		fd := cs.fd
		if fd < 0 || fd >= len(l.conns) || l.conns[fd] != cs || cs.hijacked.Load() {
			continue
		}
		if unix.Shutdown(fd, unix.SHUT_RDWR) == nil {
			n++
		}
	}
	l.driverMu.RUnlock()
	if h := testHookMarked.Load(); h != nil {
		(*h)(site, n)
	}
}

// abandonedUp reports whether Engine.Abandon has run. A method of its own, not
// inlined, so that the loops' cold call sites hold one call and no body.
//
//go:noinline
func (l *Loop) abandonedUp() bool {
	a := l.abandoned
	return a != nil && a.Load()
}

// listenerUp is what a loop does after it has bound a listener, at its start
// (start true) or when a resume re-created it (start false): it publishes the
// pair for Abandon's direct step, then reads the mark, the other half of the
// pair with Abandon (Abandon raises the mark, then reads the published
// listeners; the loop publishes, then reads the mark: one sees the other). If
// the mark is up, no listener of an abandoned engine may stay open: at the
// start the listener, the epoll descriptor are closed and the loop reports
// errAbandonedStart1573 as its ready; after a resume the listener is closed
// (closeListenerNow). It reports whether the mark was up. Not inlined, so
// that runLoop holds one call at each of its two sites.
//
//go:noinline
func (l *Loop) listenerUp(fd int, start bool) bool {
	l.publishListenRef(fd)
	if !l.abandonedUp() {
		return false
	}
	if start {
		_ = unix.Close(fd)
		l.listenFD = -1
		l.closeEpollFD()
		l.ready <- errAbandonedStart1573
		return true
	}
	l.closeListenerNow()
	return true
}
