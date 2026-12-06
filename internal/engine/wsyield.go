package engine

// The event loops' WebSocket yield.
//
// An epoll loop or an io_uring worker that handed WebSocket data to a reader
// during a batch of events calls runtime.Gosched once, on its own thread, just
// before it waits for the next batch (epoll.Loop.yieldAfterWSBatch,
// iouring.Worker.yieldAfterWSBatch). The loop goroutine is locked to its
// thread, so the call stops the thread and hands its processor, with the woken
// reader in the run-next slot, to another thread at once, instead of leaving
// the reader behind a thread that is about to sleep in the kernel. The loop
// resumes when a processor takes it from the global run queue.
//
// What counts as a batch that delivered is decided where the data is handed
// over: the engine wraps the connection's WSDataDelivery callback when the
// connection detaches (OnDetach), so a read that is not delivered to a
// WebSocket reader, every HTTP request among them, runs the engine's read path
// unchanged. The wrapper runs on the thread that delivers. With
// AsyncHandlers, a connection whose handler was promoted to its dispatch
// goroutine is fed by that goroutine, not by the loop, and the wrapper does
// nothing for it: the yield is made by the loop, after a batch in which the
// loop itself delivered a frame, and never for a frame a dispatch goroutine
// delivered. A route that is not marked async is served inline even when
// AsyncHandlers is set, as is its upgrade, so that connection yields.
//
// A message larger than the read buffer arrives in several reads, and a reader
// that is woken for each of them has nothing to run on a handed-off processor
// until the message is whole. WSBigRead keeps those reads from yielding.

// WSBigReadDiv sets what counts as a big read: a read of at least
// 1/WSBigReadDiv of the read buffer (half of it). Such a read is, or is a part
// of, a message at least as large as that, and it does not yield.
const WSBigReadDiv = 2

// WSYieldRead is the connection's state for deciding which delivered reads
// yield (rule: a big read does not yield and marks the connection; the next
// read that is not big clears the mark and does not yield either; any other
// read yields). A message of more than half a buffer ends in a small read,
// the tail, which this skips, so a message that spans reads never yields; a
// frame that is small, which is the case the yield serves, always does. The
// zero value is a connection with no mark. Loop thread only.
type WSYieldRead struct {
	big bool
}

// Big reports whether the connection's last delivered read was big.
func (r *WSYieldRead) Big() bool { return r.big }

// Note records a delivered read of n bytes into a read buffer of bufSize
// bytes and reports whether the loop should yield after the batch it is in.
func (r *WSYieldRead) Note(n, bufSize int) bool {
	if n*WSBigReadDiv >= bufSize {
		r.big = true
		return false
	}
	if r.big {
		r.big = false
		return false
	}
	return true
}
