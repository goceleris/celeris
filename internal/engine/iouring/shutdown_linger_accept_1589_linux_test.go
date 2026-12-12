//go:build linux

package iouring

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/portcheck"
)

// celeris#1589 after celeris#1698: the shutdown's linger stage (celeris#1695)
// holds the worker, once its send drain is done, while a conn lingers. It used
// to raise refuseRecv before stopAccepting. What stopAccepting then accepted (a
// connection that reached the accept queue after leaveOwedAtDone's look, or an
// accept completion that cancelAccept handles) had its first recv armed, and
// that recv's bytes were read and dropped by the refusal: the conn was closed
// with an empty receive queue, a FIN and the client's EOF for a request the
// worker had accepted the connection for. Before celeris#1698 the worker shut
// down at once there, and the kernel reset a connection in that window, which
// restart_1589_linux_test.go counts as never accepted and allows.
//
// CI steps. The engine test starts two workers (Workers 1 is refused by the
// config's validation), so it runs in the step "celeris#1589 shutdown linger
// accept (memlock raised, skipping forbidden)" of the unit job: memlock raised,
// CELERIS_REQUIRE_IOURING_WORKERS=1, `-run` by name, one top-level PASS and no
// SKIP line demanded. The step "internal/engine/iouring, race tests at the
// runner's memlock (every skip accounted for)" (8 MiB, one worker) skips it by
// name, because an unlisted SKIP fails that step. The base-tier job and the
// Coverage job run the whole package and so run it too, with the one worker
// their memlock funds (the test is written for one or two). The step of
// celeris#1589 (root package and internal/portcheck) does not run this package.
//
// Total time of one arm, at the most: the seam's dials 100 x (50 ms + a dial),
// 10 s for the seam to hand B over, 10 s for B's read, then the engine's stop
// (the clock is thawed, A's linger ends in about 0.5 s): about 30 s, on a
// premise that does not hold the test fails (t.Fatal) as soon as the seam says
// so; nothing waits for the package timeout.

const req1589 = "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"

// TestShutdownAnswersAConnTheDrainAcceptsWhileALingerHolds1589 runs the window
// on a real engine, with every step of it fixed by a seam instead of the clock:
//
//   - conn A is a keep-alive conn the worker has answered. At the worker's first
//     drain pass (sendDrainSeam) it is put into the state the linger stage puts a
//     conn that owes output in (the same two lines as lingerAtShutdown: linger =
//     lingerOwed, closeConn). The test cannot make a real loopback socket owe
//     output reliably, so the stage's own check (socketOwesOutput) is replaced
//     by this; what follows is the production code. The same pass finds the
//     worker done (nothing to send, nothing unread, nothing queued), so it takes
//     the branch of a worker held by a lingering conn.
//   - conn B reaches the listener inside that branch, after leaveOwedAtDone's
//     look and before the drain: cancelAcceptSeam, of that worker only, dials,
//     writes B's request and waits until B shows on THIS worker's listener (its
//     accept queue, or an accept completion in its ring whose peer port is B's
//     local port). A dial that went to the other worker's listener does not
//     show and is closed: B is then redialled, so B is on the worker under test
//     or the test fails (premise); a hit is never taken on the other worker.
//   - the drain's clock is held, so the 250 ms floor cannot run out and the gate's
//     first pass (which would mark B itself, past the floor) cannot rescue it.
//
// Two arms. "graceful" (Engine.Shutdown, then the cancel): B must be answered,
// 200 with Connection: close. The test does not choose whether B is accepted by
// drainQueueAtShutdown or by cancelAccept's handling of the completion; both
// are covered by the fix. "cancel only" (Listen's context cancelled with no
// Engine.Shutdown): there is no drain of the queue, and the accept completion
// is made to be posted before the cancel (the seam enters the ring until it
// shows). A connection the worker has registered, read the request of and then
// closed unanswered is the defect; B must be either answered, or never
// registered, which is what the fix does (the descriptor is closed with no
// conn made, the client is reset): the hook, which sees the worker's conns on
// every pass, must never find B among them unless B was answered.
//
// At the head celeris#1698 merged (31f74b49), and at the first head of this
// change, B's request is read and dropped, B stays registered until the worker
// exits and then reads EOF: both arms fail at their assertion on B.
func TestShutdownAnswersAConnTheDrainAcceptsWhileALingerHolds1589(t *testing.T) {
	if !lingerOn {
		t.Skip("the lingering close is off in this build (celeris_nolinger)")
	}
	t.Run("graceful", func(t *testing.T) { shutdownLingerAccept1589(t, true) })
	t.Run("cancel only", func(t *testing.T) { shutdownLingerAccept1589(t, false) })
}

func shutdownLingerAccept1589(t *testing.T, graceful bool) {
	clk := holdDrainClock1229(t)
	var (
		lingered atomic.Pointer[Worker]
		bPort    atomic.Int64 // B's local port, once dialled
		bSeen    atomic.Bool  // a worker's conns held B
		addr     = freeAddr639(t)
		bCh      = make(chan net.Conn, 1)
		failed   = make(chan string, 1)
	)
	failPremise := func(s string) {
		select {
		case failed <- s:
		default:
		}
	}

	// Each worker's drain passes: the worker that holds A puts it into the
	// linger (the other has no conn and does nothing); once B is dialled, every
	// pass looks for it among the worker's conns.
	hook := func(w *Worker) {
		if p := bPort.Load(); p != 0 {
			suffix := ":" + strconv.FormatInt(p, 10)
			for _, fd := range w.liveConns {
				if cs := w.conns[fd]; cs != nil && strings.HasSuffix(cs.remoteAddr, suffix) {
					bSeen.Store(true)
				}
			}
		}
		// A response of A's still in flight defers its close (closeConn), and the
		// conn would linger later, not here: try again on the next pass, which the
		// worker makes while a send is pending. B is dialled only once A lingers,
		// so this never touches B.
		if lingered.Load() != nil || len(w.liveConns) == 0 || w.hasPendingSends() {
			return
		}
		for _, fd := range append([]int(nil), w.liveConns...) {
			cs := w.conns[fd]
			if cs == nil || cs.closing {
				continue
			}
			cs.linger = lingerOwed
			w.closeConn(fd)
			if w.conns[fd] == cs && cs.linger == lingerActive {
				cs.linger = lingerAtStop
				lingered.Store(w)
			}
		}
	}
	sendDrainSeam.Store(&hook)
	t.Cleanup(func() { sendDrainSeam.Store(nil) })

	// Inside stopAccepting of the worker that holds A, before anything else: B
	// arrives with its request. The engine has two workers when the runner funds
	// them (this test runs in a step with memlock raised), each with a listener
	// in the same SO_REUSEPORT group, and the kernel picks B's.
	setCancelAcceptSeam1229(t, func(w *Worker, lfd int) {
		if lingered.Load() != w {
			return // the other worker, or a call before A lingers: not the branch under test
		}
		for range 100 {
			c, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				failPremise("dial B: " + err.Error())
				return
			}
			port := c.LocalAddr().(*net.TCPAddr).Port
			if _, err := c.Write([]byte(req1589)); err != nil {
				_ = c.Close()
				failPremise("write B's request: " + err.Error())
				return
			}
			for dl := time.Now().Add(50 * time.Millisecond); time.Now().Before(dl); time.Sleep(100 * time.Microsecond) {
				if !graceful {
					// Make the kernel post the accept completion now (a DEFER_TASKRUN
					// ring runs its task work at an enter): the door under test.
					_ = shutdownRingWait(w.ring, time.Millisecond)
				}
				if (graceful && portcheck.AcceptQueueLen(lfd) > 0) || acceptPostedFor1589(w, port) {
					bPort.Store(int64(port))
					select {
					case bCh <- c:
					default:
						_ = c.Close()
						failPremise("the seam handed B over twice")
					}
					return
				}
			}
			_ = c.Close() // the other worker's listener took it
		}
		failPremise("no dial of B showed on this worker's listener in 100 tries")
	})

	run := start896(t, addr, 2)
	t.Cleanup(clk.thaw)

	// A: a keep-alive conn, answered once.
	ca, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial A: %v", err)
	}
	t.Cleanup(func() { _ = ca.Close() })
	_ = ca.SetDeadline(time.Now().Add(10 * time.Second))
	bra := bufio.NewReader(ca)
	if _, err := ca.Write([]byte(req1589)); err != nil {
		t.Fatalf("write A's request: %v", err)
	}
	resp, err := http.ReadResponse(bra, nil)
	if err != nil {
		t.Fatalf("read A's response: %v", err)
	}
	_ = resp.Body.Close()

	if graceful {
		budget, cancelBudget := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelBudget()
		_ = run.e.Shutdown(budget)
	}
	clk.freeze()
	run.cancel()

	var cb net.Conn
	select {
	case cb = <-bCh:
		t.Cleanup(func() { _ = cb.Close() })
	case s := <-failed:
		t.Fatalf("premise: %s", s)
	case <-time.After(10 * time.Second):
		t.Fatal("premise: the shutdown never reached cancelAccept of a worker holding a lingering conn, 10 s after Listen's context was cancelled")
	}
	_ = cb.SetReadDeadline(time.Now().Add(10 * time.Second))
	respB, err := http.ReadResponse(bufio.NewReader(cb), nil)
	select {
	case s := <-failed:
		t.Fatalf("premise: %s (B's read: %v)", s, err)
	default:
	}
	if lingered.Load() == nil {
		t.Fatalf("premise: A was not lingering when the worker was done (B's read: %v)", err)
	}
	if err == nil {
		defer func() { _ = respB.Body.Close() }()
		if respB.StatusCode != 200 || !respB.Close {
			t.Errorf("B's answer: status %d, Connection: close %v, want 200 and close", respB.StatusCode, respB.Close)
		}
		return
	}
	// B was not answered. With an Engine.Shutdown that is the defect (accepted by
	// the shutdown, request in the kernel, not answered). Without one it is the
	// right outcome only if the worker never registered B: reset, never accepted.
	if graceful {
		t.Fatalf("celeris#1589: B was accepted by the shutdown while a linger held it, with its request in the kernel, and was not answered: %v", err)
	}
	if bSeen.Load() {
		t.Fatalf("celeris#1589: B was registered by a worker (its conns held it), its request dropped, and it was closed unanswered: %v", err)
	}
}

// acceptPostedFor1589 reports whether the completion queue holds an accept
// completion, not reaped, of the connection whose peer port is port (the
// accepted descriptor is asked for its peer: nothing is consumed). Worker
// thread.
func acceptPostedFor1589(w *Worker, port int) bool {
	head, tail := w.ring.BeginCQ()
	for ; head != tail; head++ {
		c := w.ring.cqeAt(head)
		if c.UserData&udMask != udAccept || c.Res < 0 || decodeGen(c.UserData) != 0 {
			continue
		}
		switch sa := mustPeer1589(int(c.Res)).(type) {
		case *unix.SockaddrInet4:
			if sa.Port == port {
				return true
			}
		case *unix.SockaddrInet6:
			if sa.Port == port {
				return true
			}
		}
	}
	return false
}

func mustPeer1589(fd int) unix.Sockaddr {
	sa, err := unix.Getpeername(fd)
	if err != nil {
		return nil
	}
	return sa
}
