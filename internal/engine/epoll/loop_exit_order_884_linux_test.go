//go:build linux

package epoll

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/deferlinger"
)

// celeris#884 item 71 (PR #1020 review r2), the epoll half. No test checked
// that a loop whose goroutine ended without returning has left the
// SO_REUSEPORT group BEFORE it is marked exited and the pause notified: the
// tests of loop_exit_pause_lifecycle pass if closeListenerNow moves after the
// flags and the notify in reportLoopExit, because abnormalLoopExits is counted
// first and a pause's own wait hides the rest. The io_uring half is
// worker_exit_order_884_linux_test.go.
//
// This is the one test of that order in this package. It watches the kernel,
// not listenFDClosed: reportLoopExit stores listenFDClosed in a statement of
// its own after closeListenerNow, so a move of the close alone leaves the flag
// true. Linux only (build tag linux, epoll); no ring, no engine, no child
// process, so it runs wherever the other epoll tests do.

// sockID884 names a socket by its device and inode, which a closed number that
// another open takes does not keep.
type sockID884 struct{ dev, ino uint64 }

func sockIdentity884(t *testing.T, fd int) sockID884 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatalf("fstat(%d): %v", fd, err)
	}
	return sockID884{st.Dev, st.Ino}
}

// listening reports whether fd still names the socket and that socket is in the
// LISTEN state (SO_ACCEPTCONN), which is what keeps it in the group. Safe
// against a close that lands between the two reads: a number that stopped
// being a socket, or names another file, is not listening.
func (id sockID884) listening(fd int) bool {
	acc, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
	if err != nil || acc == 0 {
		return false
	}
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && st.Dev == id.dev && st.Ino == id.ino
}

// TestReportLoopExitLeavesTheGroupBeforeTheFlag884: reportLoopExit on a loop
// that holds a listening socket in its epoll set, with one goroutine spinning on
// exited and one parked on the pause's notify. Each reads at once whether the
// listener still LISTENs; either finding it so is a loop marked exited, and a
// pause notified, before it left the group. Red with closeListenerNow moved
// after l.exited.Store or l.pause.Notify in reportLoopExit (the listener then
// still LISTENs when the flag is seen). Green on the order as it is, by
// construction: the close precedes the flag in the same goroutine.
//
// HOW RELIABLE (stated, not measured): this is a race between a watcher and one
// close(2). close takes the descriptor number out of the table first, and a
// watcher that reads after that gets EBADF, which counts as "left"; the window
// the mutant opens between the flag and the close is on the order of
// microseconds. The spinner (started before the call, no yielding) can land in
// it; the parked notify watcher almost never does. So the epoll order is
// guarded probabilistically, more reliably with more than one CPU, and a miss
// is a missed detection, never a false red. The io_uring half is more reliable
// because its ring stays open through the shutdown. A deterministic guard
// would need a test seam inside reportLoopExit (a production-file edit), which
// this change does not make.
func TestReportLoopExitLeavesTheGroupBeforeTheFlag884(t *testing.T) {
	const rounds, queued = 60, 48
	epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(epfd) })
	e := &Engine{}
	early := 0
	for round := range rounds {
		lfd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Bind(lfd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			_ = unix.Close(lfd)
			t.Fatal(err)
		}
		if err := unix.Listen(lfd, 128); err != nil {
			_ = unix.Close(lfd)
			t.Fatal(err)
		}
		if err := unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, lfd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(lfd)}); err != nil {
			_ = unix.Close(lfd)
			t.Fatal(err)
		}
		sa, _ := unix.Getsockname(lfd)
		var clients []int
		closeClients := func() {
			for _, fd := range clients {
				_ = unix.Close(fd)
			}
			clients = nil
		}
		for range queued {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				closeClients()
				_ = unix.Close(lfd)
				t.Fatalf("queue client socket: %v", err)
			}
			clients = append(clients, fd)
			if err := unix.Connect(fd, sa.(*unix.SockaddrInet4)); err != nil {
				closeClients()
				_ = unix.Close(lfd)
				t.Fatalf("queue client connect: %v", err)
			}
		}
		id := sockIdentity884(t, lfd)
		l := &Loop{id: round, epollFD: epfd, listenFD: lfd, pause: &deferlinger.PauseState{}}
		changed := l.pause.Changed()
		saw := make(chan bool, 1)
		started := make(chan struct{})
		go func() {
			close(started)
			for !l.exited.Load() {
				// A bare spin: a yield here would let the call finish first.
			}
			saw <- id.listening(lfd)
		}()
		notified := make(chan bool, 1)
		go func() {
			<-changed
			notified <- id.listening(lfd)
		}()
		<-started
		// Let the notify watcher park and the spinner reach its loop.
		time.Sleep(time.Millisecond)
		e.reportLoopExit(l)
		if <-saw {
			early++
		}
		if <-notified {
			early++
		}
		closeClients()
		if l.listenFD != -1 || id.listening(lfd) {
			if id.listening(lfd) {
				_ = unix.Close(lfd)
			}
			t.Fatalf("round %d: reportLoopExit returned with the listener open", round)
		}
	}
	if early > 0 {
		t.Errorf("%d of %d observations (the flag, the notify) found the loop's listener still LISTENing: the loop is marked exited and the pause notified before it left the SO_REUSEPORT group", early, 2*rounds)
	}
	if got := e.abnormalLoopExits.Load(); got != rounds {
		t.Errorf("PREMISE: abnormalLoopExits = %d, want %d", got, rounds)
	}
}
