//go:build linux

package iouring

import (
	"runtime"
	"sync/atomic"
)

// wsYields counts the yields every worker has made (an experiment's counter,
// bumped only when a yield happens; tests read it through the export file).
var wsYields atomic.Uint64

// yieldAfterWSBatch is the worker's one runtime.Gosched, made just before it
// waits again, when the batch that ended handed a websocket frame to a reader
// (CELERIS_WS_YIELD=1; see engine.WSYieldEnv). The worker goroutine is locked
// to its thread, so Gosched stops the thread and hands the processor, with the
// reader just woken in its run-next slot, to another thread at once; the worker
// resumes when a processor takes it from the global queue. Worker thread only.
//
// The SQEs the batch queued (the reply's SEND) are submitted first, with their
// own io_uring_enter, so the yield never holds a reply back: the combined
// submit-and-wait the loop makes next would otherwise run after it. That is
// the one extra syscall a yielding batch costs, and the wait that follows is
// then the timed one (nothing is pending). A submit that fails skips the yield
// and leaves the error to the wait below, which meets it again.
// SQPOLL needs no submit: the kernel thread takes the SQEs.
//
// The flag is cleared here, so one batch yields at most once, and a batch with
// no websocket delivery never sets it. With the switch off the flag is never
// set (the set sites test wsYield first) and the caller's one test of it is
// the whole cost; the wsYield test here makes that true for a caller that sets
// the flag on its own.
func (w *Worker) yieldAfterWSBatch() {
	w.wsPending = false
	if !w.wsYield {
		return
	}
	if !w.sqpoll && w.ring != nil && w.ring.Pending() > 0 {
		if _, err := w.ring.Submit(); err != nil {
			return
		}
	}
	wsYields.Add(1)
	runtime.Gosched()
}
