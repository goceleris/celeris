//go:build linux

package epoll

import (
	"net"
	"runtime"
	"sync/atomic"

	"github.com/goceleris/celeris/internal/engine"
)

// testHookWSYield, when set, runs at every yield, on the loop's goroutine
// just before runtime.Gosched, with the address the loop listens on, so that
// a test counts the yields of its own server and no other. A test seam: a load
// and a nil test per yield, in production nil. It counts the decision to
// yield; TestYieldAfterWSBatchGivesUpTheProcessor pins the call to
// runtime.Gosched. It is not a counter every loop shares: that would be a
// locked add on one cache line from every loop, once per yield.
var testHookWSYield atomic.Pointer[func(listenAddr net.Addr)]

// wrapWSDelivery wraps the WebSocket delivery callback of the connection cs,
// which the upgrade installed before the connection detached, so that a read
// it takes can ask for the loop's yield (yieldAfterWSBatch). The wrapper
// delivers first, so the reader is already woken when the flag is set.
//
// It runs where the callback runs: on the loop thread, inside ProcessH1, for a
// connection the loop serves inline. A connection promoted to its dispatch
// goroutine (a route marked async) is fed by that goroutine; the wrapper
// leaves Loop state alone for it, so such a connection never yields, which
// also keeps wsPending to the loop thread. The yield is the loop's, made after
// the batch, once, and never for a frame a dispatch goroutine delivered.
//
// The wrapper keeps the loop for the life of the connection, as the guarded
// write and the pause and resume callbacks installed beside it do: a detached
// connection never leaves its loop (transplant refuses it).
//
// Which deliveries ask is the frame tracker's decision (engine.WSFrameTracker):
// a delivery that completes a small message, one that fits in a read buffer,
// asks; a delivery that completes no message, or belongs to a larger message,
// does not, and the yield is still one per batch however many deliveries ask.
// The tracker lives in the closure, so connState has no field for it. A
// promoted connection switches it off for good: its bytes are no longer all
// seen here in order. The flag is set from engine.WSYieldAsk, true except in the
// placement control of a measurement build (-tags yieldoff).
func (l *Loop) wrapWSDelivery(cs *connState, deliver func([]byte)) func([]byte) {
	var ft engine.WSFrameTracker
	return func(data []byte) {
		deliver(data)
		if cs.asyncPromoted.Load() {
			ft.Off()
			return
		}
		if ft.Note(data, l.resolved.BufferSize) {
			l.wsPending = engine.WSYieldAsk
		}
	}
}

// yieldAfterWSBatch is the loop's one runtime.Gosched, made just before it
// waits again, when a read of the batch that ended was handed to a WebSocket
// reader that asked for it (wrapWSDelivery). The loop goroutine is locked to
// its thread, so Gosched stops the thread and hands the processor, with the
// reader just woken in its run-next slot, to another thread at once; the loop
// resumes when a processor takes it from the global queue. Loop thread only.
//
// The flag is cleared here, so one batch yields at most once, and a batch with
// no such read never sets it.
func (l *Loop) yieldAfterWSBatch() {
	l.wsPending = false
	if h := testHookWSYield.Load(); h != nil {
		(*h)(l.listenAddr)
	}
	runtime.Gosched()
}
