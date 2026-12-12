//go:build linux

package iouring

import (
	"context"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
)

// In its own file: the engine test of shutdown_linger_accept_1589_linux_test.go
// calls nothing this change adds, so it compiles, and fails at its assertion,
// at the head celeris#1698 merged (31f74b49); this one calls readOnWhatTheDrainTook
// and does not compile there. CI step: "internal/engine/iouring, race tests at
// the runner's memlock (every skip accounted for)" and the base-tier and
// Coverage jobs; it needs one ring and no worker.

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
	// With no Engine.Shutdown there is no snapshot: the caller raises the refusal
	// first and cancelAccept closes a posted accept completion unregistered (the
	// engine test's "cancel only" arm), so there is nothing to read on, and a
	// stale mark of the first snapshot must not hold the worker.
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
