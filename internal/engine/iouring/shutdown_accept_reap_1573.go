//go:build linux

package iouring

import (
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// What the worker's shutdown does for an accept completion it never reaped
// (celeris#1573, H3: no connection is left open by a worker that can run).
//
// endOwedOpsAtShutdown closes the descriptor an accept completion carries only
// for a completion its drain reaps. The drain does not reap in two states: it
// is skipped when the cancel of the listen socket's accept found no room in the
// SQ ring (queueListenAcceptCancel gives up) and no connection is owed, and it
// stops on a ring error that is not retryable before it reaches its reap. A
// completion already in the CQ ring then carries a descriptor that no table
// holds: nothing closes it, and its client sees a connection that stays open
// with no answer for as long as the process lives.
//
// closeAcceptsInCQ is the last step of endOwedOpsAtShutdown: it shuts the listen
// socket down for reading, then looks once at the CQ ring, closing the descriptor of every accept completion in it. It reads the
// ring and does not consume it (no EndCQ), so a completion the drain did reap is
// not there to be closed twice, and one it did not is closed once; nothing reads
// the ring after this (shutdown only closes). It costs one load of the CQ tail
// per worker shutdown, and the loop only when the ring holds something.

// closeAcceptsInCQ closes the descriptors of the accept completions still in
// the CQ ring. Worker thread, shutdown only; not under SQPOLL (the drain is not
// run there either) and not with fixed files (the completion names a table slot,
// which the ring's teardown releases).
func (w *Worker) closeAcceptsInCQ() {
	if w.ring == nil || w.sqpoll || w.fixedFiles {
		return
	}
	// The listen socket stops listening first (SHUT_RD unhashes it from the
	// SO_REUSEPORT group at once, whatever file references remain, such as an
	// accept still armed when the drain was skipped): no connection completes an
	// accept after the look below. One call, only when the socket is still open.
	if w.listenFD >= 0 {
		_ = unix.Shutdown(w.listenFD, unix.SHUT_RD)
	}
	head, tail := w.ring.BeginCQ()
	for ; head != tail; head++ {
		c := w.ring.cqeAt(head)
		// A poll of the limited accept (decodeGen != 0) reports a readiness
		// mask, not a descriptor.
		if c.UserData&udMask == udAccept && c.Res >= 0 && decodeGen(c.UserData) == 0 {
			closeFD(int(c.Res))
		}
	}
}

// The test seam of the shutdown drain's two give-up states (celeris#1573):
// drainFaultSeam, when set, is called with the worker and the site, and
// reports whether to force the failure there. Nil outside tests; read on the
// shutdown path only.
const (
	drainFaultSQFull  = 1 // queueListenAcceptCancel: the SQ ring has no room
	drainFaultRingErr = 2 // the drain's wait: a ring error that is not retryable
)

var drainFaultSeam atomic.Pointer[func(w *Worker, site int) bool]

func drainFault(w *Worker, site int) bool {
	h := drainFaultSeam.Load()
	return h != nil && (*h)(w, site)
}
