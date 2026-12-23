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
// its listener, the descriptor number, the socket's inode and its port in one
// atomic pointer. Abandon uses the pair as the abandon package uses a listing of an
// epoll set: it duplicates the number and shuts the duplicate down only if the
// duplicate names the published inode (abandon.Shutdown), so a number the loop
// has closed (and the process has reissued to another file, or to a socket with
// another inode) is left alone, and a number that is still the loop's listener
// is reached whatever the loop does next. A listener the loop re-creates after
// a pause is published again, by recreateListenSocket, before it is registered;
// one whose publication failed (fstat) is reached by Abandon's walk of the epoll
// set.

// errAbandonedStart1573 is what a loop reports as its ready when an Abandon
// ran before it bound: Listen then returns nil, as it does for an Abandon that
// ran before its port hold.
var errAbandonedStart1573 = errors.New("epoll: abandoned before the listener was bound")

// listenRef is a loop's published listener, as described above.
type listenRef struct {
	fd   int
	ino  uint64
	port int // the port the listener is bound to (getsockname at publication)
}

// publishListenRef records fd, the loop's new listener, for Abandon. Loop
// thread, at its start and after each re-creation of its listener. A failed
// fstat publishes nothing: the walk of the epoll set reaches the listener instead.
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
// seen the mark (and, at the sweep site, the cancel), a loop shuts down
// every connection in its table, not only the ones its own drain accept pass
// took. A connection registered after Abandon read the epoll set is in no set
// Abandon will shut down, and the loop would read it and answer it.
//
// The sockets are shut down (SHUT_RDWR), not closed, as Abandon's walk does: a
// write a handler makes meanwhile is refused (EPIPE) and cannot reach a socket
// that was given the same number. Two sites call it, and what follows differs.
//
// Site "sweep" (stopAccepting, the context cancelled): the loop does not go
// back to epoll_wait for them: poolWaitSettled answers true for a swept loop,
// so the same pass runs shutdown, which closes them (its phase 0 and phase 3),
// and nothing reads a socket or dispatches a handler after the sweep. A
// request already read, whose handler is running or queued behind one, may
// finish: its writes are refused and its connection ends. A request still in
// the kernel's receive queue is not read at all.
//
// Site "pause-table" (closeListenerAfterDrain, reached when the loop top found
// the context live): the same iteration goes on to epoll_wait, since the
// context is read only at the top, and the conns stay registered. Linux still
// returns a request already queued on a socket that was shut down, so the loop
// reads it and a handler may start, with its writes refused (EPIPE); the conn
// then ends. This is the soft window of celeris#1573: the request arrived before
// the listeners were shut. A conn the pause pass itself took is closed before
// this call and starts no handler.
//
// Hijacked conns are skipped: the descriptor is the caller's, and may be
// closed.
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

// recreateListenSocket is createListenSocket for a loop that re-creates its
// listener after a resume (celeris#1573): with the mark up it creates nothing
// (the engine is given up) and the error ends the loop as any failure to
// re-create does; otherwise it publishes the new listener for Abandon's direct
// step and reads the mark again, the other half of the pair with Abandon, and
// closes the socket if the mark came up meanwhile. A Server cancels Listen's
// context before it abandons, and the branch that calls this is not entered
// then, so the refusal is reached only by an Abandon called with a live
// context. Not inlined, and the only call in runLoop that changes: runLoop's
// text keeps its shape.
//
//go:noinline
func (l *Loop) recreateListenSocket() (int, error) {
	if l.abandonedUp() {
		l.closePrebound() // a socket PrepareResume left: nothing will listen on it
		return -1, errAbandonedStart1573
	}
	fd, err := l.createResumeListener()
	if err != nil {
		return fd, err
	}
	l.publishListenRef(fd)
	if l.abandonedUp() {
		_ = unix.Close(fd)
		return -1, errAbandonedStart1573
	}
	return fd, nil
}
