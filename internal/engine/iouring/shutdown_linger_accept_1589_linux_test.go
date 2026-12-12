//go:build linux

package iouring

import (
	"bufio"
	"context"
	"net"
	"net/http"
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
// their memlock funds (the test is written for one or two). The rig test below
// needs one ring only and runs in all of them. The step of celeris#1589 (root
// package and internal/portcheck) does not run this package.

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
//     look and before the drain: cancelAcceptSeam dials, writes B's request and
//     waits until the kernel shows B (the accept queue, or an accept completion
//     posted). Which of the two the kernel shows is not chosen by the test: B is
//     accepted by drainQueueAtShutdown or by cancelAccept's handling of the
//     completion, both of which the fix covers.
//   - the drain's clock is held, so the 250 ms floor cannot run out and the gate's
//     first pass (which would mark B itself, past the floor) cannot rescue it.
//
// B must be answered, 200 with Connection: close. At the head celeris#1698
// merged (31f74b49) B's request is read and dropped, and B reads EOF: the test
// fails there at the read of B's response.
func TestShutdownAnswersAConnTheDrainAcceptsWhileALingerHolds1589(t *testing.T) {
	if !lingerOn {
		t.Skip("the lingering close is off in this build (celeris_nolinger)")
	}
	clk := holdDrainClock1229(t)
	var (
		premise  atomic.Value // string: why the scenario did not happen
		lingered atomic.Pointer[Worker]
		addr     = freeAddr639(t)
		bCh      = make(chan net.Conn, 1)
	)
	failPremise := func(s string) {
		premise.CompareAndSwap(nil, s)
	}

	// Each worker's first drain pass: the worker that holds A puts it into the
	// linger (the other has no conn and does nothing).
	hook := func(w *Worker) {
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

	// Inside stopAccepting of the worker that holds A, before the drain: B
	// arrives with its request. The engine has two workers when the runner funds
	// them (this test runs in a step with memlock raised), each with a listener
	// in the same SO_REUSEPORT group, and the kernel picks B's: a dial whose
	// request does not show on this worker's listener went to the other one and
	// is closed, and the next one is made. With one worker the first dial shows.
	setCancelAcceptSeam1229(t, func(w *Worker, lfd int) {
		if lingered.Load() != w {
			return // the worker that holds no conn: not the branch under test
		}
		for range 100 {
			c, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				failPremise("dial B: " + err.Error())
				return
			}
			if _, err := c.Write([]byte(req1589)); err != nil {
				_ = c.Close()
				failPremise("write B's request: " + err.Error())
				return
			}
			for dl := time.Now().Add(50 * time.Millisecond); time.Now().Before(dl); time.Sleep(100 * time.Microsecond) {
				if portcheck.AcceptQueueLen(lfd) > 0 || acceptPosted1589(w) {
					bCh <- c
					return
				}
			}
			_ = c.Close() // the other worker's listener took it
		}
		failPremise("no dial of B reached this worker's listener (queue or accept completion) in 100 tries")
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

	budget, cancelBudget := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelBudget()
	_ = run.e.Shutdown(budget)
	clk.freeze()
	run.cancel()

	var cb net.Conn
	select {
	case cb = <-bCh:
		t.Cleanup(func() { _ = cb.Close() })
	case <-time.After(10 * time.Second):
		if s, _ := premise.Load().(string); s != "" {
			t.Fatalf("premise: %s", s)
		}
		t.Fatal("premise: the shutdown never reached cancelAccept 10 s after Listen's context was cancelled")
	}
	_ = cb.SetReadDeadline(time.Now().Add(10 * time.Second))
	respB, err := http.ReadResponse(bufio.NewReader(cb), nil)
	if s, _ := premise.Load().(string); s != "" {
		t.Fatalf("premise: %s (B's read: %v)", s, err)
	}
	if lingered.Load() == nil {
		t.Fatalf("premise: A was not lingering when the worker was done (B's read: %v)", err)
	}
	if err != nil {
		t.Fatalf("celeris#1589: B was accepted by the shutdown while a linger held it, with its request in the kernel, and was not answered: %v", err)
	}
	defer func() { _ = respB.Body.Close() }()
	if respB.StatusCode != 200 || !respB.Close {
		t.Errorf("B's answer: status %d, Connection: close %v, want 200 and close", respB.StatusCode, respB.Close)
	}
}

// acceptPosted1589 reports whether the completion queue holds an accept
// completion that has not been reaped. Worker thread.
func acceptPosted1589(w *Worker) bool {
	head, tail := w.ring.BeginCQ()
	for ; head != tail; head++ {
		if w.ring.cqeAt(head).UserData&udMask == udAccept {
			return true
		}
	}
	return false
}

// TestReadOnWhatTheDrainTookMarksTheConnsHoldingARequest1589 pins the mark the
// branch makes after the listener's close, on a rig with no timing in it: a conn
// with a request in the kernel at afterShutdownDrain's snapshot is read on
// (gateReadsOn says yes under refuseRecv, which is what handleRecv asks), a conn
// with none is not, a closing (lingering) conn is not asked, and a worker whose
// shutdown is not graceful, whose marks are not a fresh snapshot, marks nothing.
func TestReadOnWhatTheDrainTookMarksTheConnsHoldingARequest1589(t *testing.T) {
	rig := func(t *testing.T, graceful bool) (*Worker, []*connState, []int) {
		w, css, peers := gateRig884(t, 3)
		w.shutdownDrainStart = 5_000_000_000
		if graceful {
			w.drainBudget = &atomic.Pointer[context.Context]{}
			ctx := context.Background()
			w.drainBudget.Store(&ctx)
		}
		// 0: a request in the kernel. 1: nothing. 2: a request, and the conn is
		// lingering (closing), so it is not asked.
		for _, i := range []int{0, 2} {
			if _, err := unix.Write(peers[i], []byte(req1589)); err != nil {
				t.Fatal(err)
			}
		}
		css[2].closing = true
		css[2].linger = lingerActive
		return w, css, peers
	}
	t.Run("graceful", func(t *testing.T) {
		w, css, _ := rig(t, true)
		w.afterShutdownDrain(1, 1, 0) // the snapshot stopAccepting takes at the listener's close
		w.readOnWhatTheDrainTook()
		w.refuseRecv = true // the refusal that goes up right after
		if !css[0].gateRead || !w.gateReadsOn(css[0]) {
			t.Errorf("a conn with a request in the kernel is not read on under the refusal (gateRead %v): its recv would be dropped", css[0].gateRead)
		}
		if css[1].gateRead || w.gateReadsOn(css[1]) {
			t.Errorf("a conn with nothing in the kernel is read on (gateRead %v)", css[1].gateRead)
		}
		if css[2].gateRead {
			t.Errorf("a lingering conn is marked to be read on")
		}
		if !w.h1RequestInProgress() {
			t.Errorf("h1RequestInProgress is false with a conn marked to be read on: the worker would be done before the request is answered")
		}
	})
	t.Run("not graceful", func(t *testing.T) {
		w, css, _ := rig(t, false)
		css[0].shutdownUnread = true // a stale mark of the first snapshot
		w.readOnWhatTheDrainTook()
		for i, cs := range css {
			if cs.gateRead {
				t.Errorf("conn %d is marked to be read on by a shutdown that is not graceful (its marks are not a fresh snapshot)", i)
			}
		}
	})
}
