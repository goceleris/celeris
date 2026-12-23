//go:build linux

package iouring

import (
	"errors"
	"net"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/deferlinger"
)

// celeris#884 item 71 (PR #1020 review r2): no test checked that a worker whose
// goroutine ended without returning has left the SO_REUSEPORT group BEFORE it
// is marked exited and the pause notified (reportWorkerExit), nor that
// leaveGroupAfterExit closes the ring. The tests of worker_exit_pause_lifecycle
// pass if the shutdown(SHUT_RD) and the close move after the flag and the
// notify, because abnormalWorkerExits is counted first and a pause's own
// wait hides the rest. The epoll half of the item (stopAccepting against the
// flags and the notify) is left to that engine's lane.

// TestLeaveGroupAfterExitClosesTheRingAndTheListener884 is the unit half: after
// leaveGroupAfterExit the listen socket is out of the group (a connect is
// refused, which the shutdown(SHUT_RD) alone brings about at once, before any
// close), its descriptor and the ring's are closed, and the worker says so
// (listenFDClosed, which PauseAccept waits on). Red with the ring's Close
// removed, or with the listener's.
func TestLeaveGroupAfterExitClosesTheRingAndTheListener884(t *testing.T) {
	tr := installFDTrap1242(t)
	t.Cleanup(func() { tr.verdict(t) })
	ring, err := NewRing(64, 0, 0)
	if err != nil {
		skipOrFail656(t, "io_uring unavailable: %v", err)
	}
	ringFD := ring.fd
	lfd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.SetsockoptInt(lfd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
		t.Fatal(err)
	}
	if err := unix.Bind(lfd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(lfd, 8); err != nil {
		t.Fatal(err)
	}
	sa, _ := unix.Getsockname(lfd)
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sa.(*unix.SockaddrInet4).Port}
	// What leaveGroupAfterExit has closed is not closed again here: the
	// numbers are free the moment it returns, and whatever opens next in the
	// process gets one (celeris#1242).
	var w *Worker
	lfdID, ringID := fdIdentity1242(t, lfd), fdIdentity1242(t, ringFD)
	ringOpen := func() bool { return ringNamed1242(ringID, ringFD) }
	t.Cleanup(func() {
		if lfdID.names(lfd) && (w == nil || w.listenFD >= 0) {
			closeFD(lfd)
		}
		// By the worker's own word, not by what the number names: rings may
		// share one inode.
		if w == nil || w.ring != nil {
			_ = ring.Close()
		}
	})
	// The control: the listener takes a connection before.
	if c, err := net.DialTimeout("tcp", addr.String(), time.Second); err != nil {
		t.Fatalf("setup: the listener refused a connection: %v", err)
	} else {
		_ = c.Close()
	}

	w = &Worker{id: 3, ring: ring, listenFD: lfd, handoffLoss: &handoffLossStats{}}
	w.leaveGroupAfterExit()

	if _, err := net.DialTimeout("tcp", addr.String(), time.Second); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("a connect after leaveGroupAfterExit gave %v, want connection refused: the listener is still in the group", err)
	}
	if w.ring != nil || ringOpen() {
		t.Errorf("the ring is not closed after leaveGroupAfterExit: w.ring=%v fd open=%v", w.ring != nil, ringOpen())
	}
	if w.listenFD != -1 || lfdID.names(lfd) {
		t.Errorf("the listener is not closed after leaveGroupAfterExit: listenFD=%d fd open=%v", w.listenFD, lfdID.names(lfd))
	}
	if !w.listenFDClosed.Load() {
		t.Error("listenFDClosed is not set after leaveGroupAfterExit: a pause would wait for it")
	}
}

// (Not a guard on its own: under the order mutant it was red 3 runs of 5, the
// watcher racing the worker; TestReportWorkerExitLeavesTheGroupBeforeTheFlag884
// below is the deterministic detector, red 5 of 5.)
// TestGoexitedWorkerLeavesTheGroupBeforeItIsMarkedExited884 is the engine half,
// in the child process every test that kills a worker runs in. A watcher per
// worker spins on exited; at the instant it sees it set, the listener must
// already be closed (listenFDClosed is stored by leaveGroupAfterExit after its
// shutdown(SHUT_RD) and its closes), which is what lets PauseAccept, woken by
// the notify that follows the flag, promise the group has shed the worker. Red
// with reportWorkerExit's leaveGroupAfterExit moved after its exited.Store.
func TestGoexitedWorkerLeavesTheGroupBeforeItIsMarkedExited884(t *testing.T) {
	if !child848(t) {
		return
	}
	e, _, cancel, done := start848(t, "127.0.0.1:0", true)
	addr := e.Addr().String()
	e.mu.Lock()
	ws := append([]*Worker(nil), e.workers...)
	e.mu.Unlock()

	type seen struct {
		w            *Worker
		listenClosed bool
		at           time.Time
	}
	results := make(chan seen, len(ws))
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for _, w := range ws {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !w.exited.Load() {
				select {
				case <-stop:
					return
				default:
				}
				runtime.Gosched()
			}
			results <- seen{w, w.listenFDClosed.Load(), time.Now()}
		}()
	}
	// The worker that serves this connection runs the handler that calls
	// runtime.Goexit.
	boom, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = boom.Close() }()
	_, _ = boom.Write([]byte("GET /boom HTTP/1.1\r\nHost: x\r\n\r\n"))
	var got seen
	select {
	case got = <-results:
	case <-time.After(5 * time.Second):
		close(stop)
		t.Fatal("PREMISE: no worker was marked exited within 5s of the Goexit")
	}
	close(stop)
	wg.Wait()
	if !got.listenClosed {
		t.Errorf("worker %d was seen marked exited with its listener not closed: the worker left the SO_REUSEPORT group after the flag and the notify a PauseAccept waits on, not before", got.w.id)
	}
	if e.abnormalWorkerExits.Load() != 1 {
		t.Errorf("PREMISE: abnormalWorkerExits = %d, want 1", e.abnormalWorkerExits.Load())
	}
	stop848(t, cancel, done)
	t.Logf("celeris848 RESULT iouring-exit-order worker=%d listener_closed_at_exited=%v", got.w.id, got.listenClosed)
}

// TestReportWorkerExitLeavesTheGroupBeforeTheFlag884 is the same order at the
// function, many times over (a watcher that sees the flag set between the flag
// and the end of the group's shedding is a race the engine arm catches once in
// a few runs): reportWorkerExit on a worker holding a listening socket, with a
// goroutine spinning on exited; whenever it sees the flag, listenFDClosed, which
// leaveGroupAfterExit stores after its shutdown(SHUT_RD) and its closes, must
// be set; and a goroutine told by the pause's channel (the notify) must find it
// set too. Red with leaveGroupAfterExit moved after the flag and the notify.
func TestReportWorkerExitLeavesTheGroupBeforeTheFlag884(t *testing.T) {
	tr := installFDTrap1242(t)
	t.Cleanup(func() { tr.verdict(t) })
	const rounds = 400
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
		if err := unix.Listen(lfd, 1); err != nil {
			_ = unix.Close(lfd)
			t.Fatal(err)
		}
		lfdID := fdIdentity1242(t, lfd)
		w := &Worker{id: round, listenFD: lfd, handoffLoss: &handoffLossStats{}, pause: &deferlinger.PauseState{}}
		changed := w.pause.Changed()
		saw := make(chan bool, 1)
		go func() {
			for !w.exited.Load() {
				runtime.Gosched()
			}
			saw <- w.listenFDClosed.Load()
		}()
		notified := make(chan bool, 1)
		go func() {
			<-changed
			notified <- w.listenFDClosed.Load()
		}()
		e.reportWorkerExit(w)
		if !<-saw {
			early++
		}
		if !<-notified {
			early++
		}
		if w.listenFD != -1 || lfdID.names(lfd) {
			// Only a number that still names the listener: a closed one was
			// taken by the next open in the process (celeris#1242).
			if lfdID.names(lfd) {
				closeFD(lfd)
			}
			t.Fatalf("round %d: reportWorkerExit returned with the listener open", round)
		}
	}
	if early > 0 {
		t.Errorf("%d of %d observations (the flag, the notify) found the worker's listener not yet closed: the worker is marked exited and the pause notified before it has left the SO_REUSEPORT group", early, 2*rounds)
	}
}

// celeris#884 item 71, the two gaps the tests above leave. They watch
// listenFDClosed, a proxy: leaveGroupAfterExit stores it after its
// shutdown(SHUT_RD) and its closes, and a watcher that reads it learns nothing
// about the kernel's state if the order inside the exit path changes. The first
// test below shows the SHUT_RD, which nothing armed hides behind the close. The
// second looks at the kernel instead: the socket (is it still LISTENing) and
// the ring (does its number still name the ring), read at the instant the
// watcher sees exited or the pause is notified.

// queueConns884 connects n clients to addr and leaves them waiting in the
// listener's accept queue (nothing accepts). Closing a listener with a full
// queue makes the kernel reset every queued connection, which lengthens the
// close and the shutdown(SHUT_RD) from microseconds to a window a spinning
// watcher can land in; the queue changes nothing else the tests judge. The
// returned function closes the clients.
func queueConns884(t *testing.T, addr *unix.SockaddrInet4, n int) (closeAll func()) {
	t.Helper()
	fds := make([]int, 0, n)
	closeAll = func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
		fds = nil
	}
	for range n {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			closeAll()
			t.Fatalf("queue client socket: %v", err)
		}
		fds = append(fds, fd)
		if err := unix.Connect(fd, addr); err != nil {
			closeAll()
			t.Fatalf("queue client connect: %v", err)
		}
	}
	return closeAll
}

// TestLeaveGroupAfterExitUnhashesAnArmedListenerAtOnce884 is the SHUT_RD half
// of the unit test above, which arms no accept: with nothing armed the close
// alone releases the socket before it returns, so a connect is refused whether
// or not the shutdown(SHUT_RD) ran. With the multishot accept armed (the
// serving state of every worker) the accept holds a reference to the socket's
// file, and the ring's teardown, which drops it, runs on a work queue after the
// ring's close has returned (celeris#896, TestArmedAcceptHoldsTheClosedListenSocket896),
// so only the shutdown keeps the socket from taking connections in that gap.
// The first connect after leaveGroupAfterExit must be refused. Red with both
// shutdown(SHUT_RD) calls removed from leaveGroupAfterExit (it needs the
// accept armed). Linux only, a real ring, the three tiers' ring kinds.
func TestLeaveGroupAfterExitUnhashesAnArmedListenerAtOnce884(t *testing.T) {
	const rounds = 8
	for _, tc := range tiers896 {
		t.Run(tc.name, func(t *testing.T) {
			connected := 0
			for round := range rounds {
				r := newAcceptRig896(t, tc.tier(), true)
				w := r.w
				w.pause = &deferlinger.PauseState{}
				e := &Engine{}
				e.reportWorkerExit(w)
				r.ringClosed = true // reportWorkerExit's leaveGroupAfterExit closed it
				c, err := net.DialTimeout("tcp", r.addr, time.Second)
				switch {
				case err == nil:
					_ = c.Close()
					connected++
				case !errors.Is(err, syscall.ECONNREFUSED):
					t.Fatalf("round %d: connect after the exit gave %v, want connection refused", round, err)
				}
			}
			if connected > 0 {
				t.Errorf("%d of %d connects right after the worker left were accepted by its listener: "+
					"with the accept armed, only shutdown(SHUT_RD) takes the socket out of the group before the ring's teardown", connected, rounds)
			}
		})
	}
}

// TestReportWorkerExitLeavesTheKernelGroupBeforeTheFlag884 is
// TestReportWorkerExitLeavesTheGroupBeforeTheFlag884 with the kernel's word in
// place of listenFDClosed. A goroutine spinning on exited, and one woken by the
// pause's notify, each read at once whether the listener still LISTENs
// (SO_ACCEPTCONN, with the number still naming the socket the test took) and
// whether the ring's number still names the ring; either is a worker marked
// exited, and a pause notified, before it left the group. The listener holds
// 48 queued connections, so its shutdown and close take long enough for the
// watcher to be in time. Red with the shutdown and the closes moved after
// exited.Store or pause.Notify (leaveGroupAfterExit called after them). Not
// red with only listenFDClosed moved up inside leaveGroupAfterExit: exited is
// stored after that function returns, so the kernel is already shed when a
// watcher can see it. A watcher that has to
// win a race against the close is a probabilistic detector when the process
// has one CPU; the queued connections make a miss unlikely, not impossible.
func TestReportWorkerExitLeavesTheKernelGroupBeforeTheFlag884(t *testing.T) {
	tr := installFDTrap1242(t)
	t.Cleanup(func() { tr.verdict(t) })
	const rounds, queued = 60, 48
	e := &Engine{}
	var socketEarly, ringEarly int
	for round := range rounds {
		ring, err := NewRing(64, 0, 0)
		if err != nil {
			if round > 0 {
				// A ring that failed after the first round is an environment fault (memlock
				// shared with another test binary), not "io_uring unavailable": a SKIP line
				// here would be an unlisted skip in a CI step that fails on one.
				t.Fatalf("round %d: NewRing: %v", round, err)
			}
			skipOrFail656(t, "io_uring unavailable: %v", err)
		}
		ringFD := ring.fd
		lfd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			_ = ring.Close()
			t.Fatal(err)
		}
		if err := unix.Bind(lfd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			_ = unix.Close(lfd)
			_ = ring.Close()
			t.Fatal(err)
		}
		if err := unix.Listen(lfd, 128); err != nil {
			_ = unix.Close(lfd)
			_ = ring.Close()
			t.Fatal(err)
		}
		sa, _ := unix.Getsockname(lfd)
		closeClients := queueConns884(t, sa.(*unix.SockaddrInet4), queued)
		lfdID, ringID := fdIdentity1242(t, lfd), fdIdentity1242(t, ringFD)
		// What each watcher reads. A number that no longer names a socket was
		// closed (the trap holds it, so nothing else takes it): left. The
		// kernel call comes before the identity check so that a close between
		// the two reads as left, never as still listening.
		left := func() (sock, ringGone bool) {
			acc, err := unix.GetsockoptInt(lfd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
			sock = err != nil || acc == 0 || !lfdID.names(lfd)
			return sock, !ringNamed1242(ringID, ringFD)
		}
		w := &Worker{id: round, ring: ring, listenFD: lfd, handoffLoss: &handoffLossStats{}, pause: &deferlinger.PauseState{}}
		changed := w.pause.Changed()
		type view struct{ sock, ring bool }
		saw := make(chan view, 1)
		go func() {
			for !w.exited.Load() {
				runtime.Gosched()
			}
			s, r := left()
			saw <- view{s, r}
		}()
		notified := make(chan view, 1)
		go func() {
			<-changed
			s, r := left()
			notified <- view{s, r}
		}()
		e.reportWorkerExit(w)
		for _, v := range []view{<-saw, <-notified} {
			if !v.sock {
				socketEarly++
			}
			if !v.ring {
				ringEarly++
			}
		}
		closeClients()
		if w.listenFD != -1 || w.ring != nil {
			t.Fatalf("round %d: reportWorkerExit returned with the listener (%d) or the ring (%v) open", round, w.listenFD, w.ring != nil)
		}
	}
	if socketEarly > 0 {
		t.Errorf("%d of %d observations (the flag, the notify) found the worker's listener still LISTENing: the worker is marked exited and the pause notified before shutdown(SHUT_RD) and the close", socketEarly, 2*rounds)
	}
	if ringEarly > 0 {
		t.Errorf("%d of %d observations (the flag, the notify) found the worker's ring still open: the worker is marked exited and the pause notified before the ring's close", ringEarly, 2*rounds)
	}
}
