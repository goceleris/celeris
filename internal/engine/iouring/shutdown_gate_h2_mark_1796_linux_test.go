//go:build linux

package iouring

import (
	"testing"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/drainclock"
	"github.com/goceleris/celeris/internal/engine"
)

// celeris#1796: the shutdown gate's mark (cs.gateRead) says that a conn holds a
// request that reached the kernel and is read on and answered. It can sit on an
// HTTP/2 conn: holdPostedRecvs places it on every conn with a recv completion
// posted and not reaped, and a conn marked before its protocol was known can
// turn out to be HTTP/2. Nothing clears it while the conn lives, and the send
// drain counted it whatever the protocol, so the drain was not done until the
// client closed: a client that waits for the server to close (after the GOAWAY)
// held Shutdown for its whole budget, and the worker never reached the linger
// stage. No clock and no timing here: the rig's completion is posted before the
// pass runs.

// drainDone1796 is the question the send drain asks, past its floor, of a
// worker whose conns have nothing left to send.
func drainDone1796(w *Worker) bool {
	now := drainclock.Now()
	w.shutdownDrainStart = now - shutdownSendDrainNanos - 1
	done, _ := w.sendDrainDone(now)
	return done
}

func TestShutdownGateMarkDoesNotHoldAnHTTP2Conn1796(t *testing.T) {
	// An HTTP/2 PING frame.
	const ping = "\x00\x00\x08\x06\x00\x00\x00\x00\x00abcdefgh"

	t.Run("an HTTP/2 conn with a recv CQE posted at the gate's first pass", func(t *testing.T) {
		w, css, peers := gateRig884(t, 1)
		cs := css[0]
		cs.protocol.Store(int32(engine.H2C))
		cs.h1State = nil
		armPostedRecv1104(t, w, cs, peers[0], ping)
		w.closeIdleH1()
		if !cs.gateRead {
			t.Fatal("premise: the pass did not mark the HTTP/2 conn")
		}
		if w.conns[cs.fd] != cs || cs.closing {
			t.Fatal("premise: the gate closed an HTTP/2 conn")
		}
		if w.h1RequestInProgress() {
			t.Error("h1RequestInProgress: true for an HTTP/2 conn")
		}
		if !drainDone1796(w) {
			t.Error("the send drain is not done: an HTTP/2 conn with nothing to send holds it")
		}
	})

	t.Run("an HTTP/1 conn keeps the mark's wait until it upgrades to h2c", func(t *testing.T) {
		w, css, peers := gateRig884(t, 1)
		cs := css[0]
		armPostedRecv1104(t, w, cs, peers[0], "GET /x HTTP/1.1\r\nHost: x\r\n\r\n")
		w.closeIdleH1()
		if !cs.gateRead {
			t.Fatal("premise: the pass did not mark the conn")
		}
		if !w.h1RequestInProgress() || drainDone1796(w) {
			t.Fatal("a marked HTTP/1 conn does not hold the drain: its request would be cut")
		}
		cs.protocol.Store(int32(engine.H2C)) // the request is an Upgrade: h2c
		cs.h1State = nil
		if w.h1RequestInProgress() || !drainDone1796(w) {
			t.Error("the mark placed on an HTTP/1 conn holds the drain after its upgrade to HTTP/2")
		}
	})

	t.Run("an undecided conn keeps the mark's wait until it turns out to be h2c", func(t *testing.T) {
		w, css, peers := gateRig884(t, 1)
		cs := css[0]
		cs.detected, cs.h1State = false, nil
		// A conn whose protocol is not decided yet stores none.
		cs.protocol.Store(0)
		if _, err := unix.Write(peers[0], []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		w.closeIdleH1()
		if !cs.gateRead {
			t.Fatal("premise: the pass did not mark the conn")
		}
		if !w.h1RequestInProgress() || drainDone1796(w) {
			t.Fatal("a marked undecided conn does not hold the drain: its request would be cut")
		}
		cs.detected = true
		cs.protocol.Store(int32(engine.H2C))
		if w.h1RequestInProgress() || !drainDone1796(w) {
			t.Error("the mark placed on an undecided conn holds the drain once it is HTTP/2")
		}
	})
}
