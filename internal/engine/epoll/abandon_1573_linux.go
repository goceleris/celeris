//go:build linux

package epoll

import (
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
type listenRef struct {
	fd  int
	ino uint64
}

// publishListenRef records fd, the loop's new listener, for Abandon. Loop
// thread, once per loop, at its start. A failed fstat publishes nothing: the
// walk of the epoll set reaches the listener instead.
func (l *Loop) publishListenRef(fd int) {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil {
		l.listenRef.Store(&listenRef{fd: fd, ino: st.Ino})
	}
}

// testHookMarked, when set, is called by the marked shutdown paths with the
// site that shut connections down ("drain" for drainQueueAtShutdown's accept
// pass, "sweep" for the loop's walk of its table) and how many it shut. Tests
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
func (l *Loop) shutdownConnsMarked() {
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
		(*h)("sweep", n)
	}
}
