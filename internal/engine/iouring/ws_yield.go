//go:build linux

package iouring

import (
	"net"
	"runtime"
	"sync/atomic"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/mono"
)

// testHookWSYield, when set, runs for every batch that asked for the yield,
// on the worker's goroutine, before the bound decides whether this one yields or
// skips (engine.WSYieldBackoff), with the address the worker listens on, so that
// a test counts the asks of its own server and no other. A test seam: a load
// and a nil test per ask, in production nil. It counts the asks, not the calls
// to runtime.Gosched: TestYieldAfterWSBatchGivesUpTheProcessor pins the call,
// and TestYieldBoundEngagesAndReleases the skipping. It is not a counter every
// worker shares: that would be a locked add on one cache line from every worker,
// once per ask.
var testHookWSYield atomic.Pointer[func(listenAddr net.Addr)]

// wrapWSDelivery wraps the WebSocket delivery callback of the connection cs,
// which the upgrade installed before the connection detached, so that a recv
// it takes can ask for the worker's yield (yieldAfterWSBatch). The wrapper
// delivers first, so the reader is already woken when the flag is set.
//
// It runs where the callback runs: on the worker thread, inside ProcessH1, for
// a connection the worker serves inline. A connection promoted to its dispatch
// goroutine (a route marked async) is fed by that goroutine; the wrapper
// leaves Worker state alone for it, so such a connection never yields, which
// also keeps wsPending to the worker thread. The yield is the worker's, made
// after the batch, once, and never for a frame a dispatch goroutine delivered.
//
// The wrapper keeps the worker for the life of the connection, as the guarded
// write and the pause and resume callbacks installed beside it do: a detached
// connection never leaves its worker (transplant refuses it).
//
// Which deliveries ask is the frame tracker's decision (engine.WSFrameTracker):
// a delivery that completes a small message, one that fits in a read buffer
// (Config.BufferSize, the size of the per-connection recv buffer and of a
// provided buffer of the ring), asks; a delivery that completes no message, or
// belongs to a larger message, does not, and the yield is still one per batch
// however many deliveries ask. The tracker lives in the closure, so connState
// has no field for it. A promoted connection switches it off for good: its
// bytes are no longer all seen here in order. The flag is set from engine.WSYieldAsk, true except in the
// placement control of a measurement build (-tags yieldoff).
func (w *Worker) wrapWSDelivery(cs *connState, deliver func([]byte)) func([]byte) {
	var ft engine.WSFrameTracker
	return func(data []byte) {
		deliver(data)
		if cs.asyncPromoted.Load() {
			ft.Off()
			return
		}
		if ft.Note(data, w.resolved.BufferSize) {
			w.wsPending = engine.WSYieldAsk
		}
	}
}

// yieldAfterWSBatch is the worker's one runtime.Gosched, made just before it
// waits again, when a recv of the batch that ended was handed to a WebSocket
// reader that asked for it (wrapWSDelivery). The worker goroutine is locked to
// its thread, so Gosched stops the thread and hands the processor, with the
// reader just woken in its run-next slot, to another thread at once; the
// worker resumes when a processor takes it from the global queue. Worker
// thread only.
//
// The SQEs the batch queued (the re-arm of the recv, and a SEND when the
// reply was staged) are submitted first, with their own io_uring_enter, so
// the yield never holds anything back: the combined submit-and-wait the loop
// makes next would otherwise run after it. That is the one extra syscall a
// yielding batch costs, and the wait that follows is then the timed one
// (nothing is pending). That is one extra io_uring_enter per yielding batch,
// made with GETEVENTS and no minimum number of completions (Ring.SubmitRun):
// it submits, runs the ring's deferred task work and does not wait. That work
// exists on a DEFER_TASKRUN ring (kernel 6.1 and later, the default tier): the
// completions of the recvs armed on sockets that had no data come from it, and
// only an enter with GETEVENTS runs it. After a plain submit the loop sees
// completions ready and nothing pending and skips its wait, so a worker that
// kept yielding for connections whose data was already there never ran that
// work, and the other connections' recvs waited (10 s and more in
// TestBackpressurePauseDoesNotCancelInflightSend). On a COOP_TASKRUN ring or
// the base tier any syscall already runs the deferred work, and a plain submit
// would do. A submit that fails skips the yield and leaves the error to the
// wait below, which meets it again.
// SQPOLL needs no submit: the kernel thread takes the SQEs.
//
// The flag is cleared here, so one batch yields at most once, and a batch with
// no such recv never sets it.
//
// The yield is bounded (engine.WSYieldBackoff): the worker reads the monotonic
// clock before and after runtime.Gosched, and a yield that took longer than
// engine.WSYieldBound, the worker having waited behind a long run queue, makes
// the next batches that ask skip it (1, then 2, 4, up to engine.WSYieldCap),
// after which the worker yields once again to look; a yield within the bound
// ends the skipping. A skipped batch makes no early submit and goes on to the
// combined submit-and-wait, as a build without the yield does. The test hook
// runs for every batch that asked, skipped or not, so that it counts what the
// frames asked for.
func (w *Worker) yieldAfterWSBatch() {
	w.wsPending = false
	if h := testHookWSYield.Load(); h != nil {
		(*h)(w.listenAddr)
	}
	if w.wsBackoff.Skip() {
		return
	}
	if !w.sqpoll && w.ring != nil && w.ring.Pending() > 0 {
		if _, err := w.ring.SubmitRun(); err != nil {
			return
		}
	}
	t0 := mono.Now()
	runtime.Gosched()
	w.wsBackoff.Took(mono.Now() - t0)
}
