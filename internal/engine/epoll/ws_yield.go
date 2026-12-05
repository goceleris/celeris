//go:build linux

package epoll

import (
	"runtime"
	"sync/atomic"
)

// wsYields counts the yields every loop has made (an experiment's counter,
// bumped only when a yield happens; tests read it through the export file).
var wsYields atomic.Uint64

// yieldAfterWSBatch is the loop's one runtime.Gosched, made just before it
// waits again, when the batch that ended handed a websocket frame to a reader
// (CELERIS_WS_YIELD=1; see engine.WSYieldEnv). The loop goroutine is locked to
// its thread, so Gosched stops the thread and hands the processor, with the
// reader just woken in its run-next slot, to another thread at once; the loop
// resumes when a processor takes it from the global queue. Loop thread only.
//
// The flag is cleared here, so one batch yields at most once, and a batch with
// no websocket delivery never sets it. With the switch off the flag is never
// set (the set site tests wsYield first) and the caller's one test of it is
// the whole cost; the wsYield test here makes that true for a caller that sets
// the flag on its own.
func (l *Loop) yieldAfterWSBatch() {
	l.wsPending = false
	if !l.wsYield {
		return
	}
	wsYields.Add(1)
	runtime.Gosched()
}
