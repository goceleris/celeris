//go:build linux

package iouring

import (
	"time"

	"golang.org/x/sys/unix"
)

// What the worker's shutdown does for the Abandon whose walk it has stopped
// (celeris#1573, H3).
//
// shutdown raises connsClosing first, and from then on Engine.Abandon's walk
// (abandonConns) leaves the table alone: the close loop below leaves the slots
// set after it closes the descriptors, so a set slot no longer says open. The
// loop closes the connections from the top index down and, for an async
// connection, takes its detachMu first, which runAsyncHandler holds for the
// whole handler: a worker that began its shutdown before the Abandon waits there
// on a stuck handler, and the connections below it in the loop, which owe the
// kernel no op (endOwedOpsAtShutdown shuts down only those that do), were
// neither shut nor closed until the handler returned.
//
// Shutting them early whenever a handler is running would cut the responses of
// handlers that finish while the worker waits, which a worker in a shutdown of
// its own (the drain's floor with no budget, the drain's end, a ring error)
// lets them do. So the wait stays what it was (the same blocking Lock), and the
// connections are shut down only once the abandoned mark (Worker.abandoned, set
// first by Engine.Abandon) is up: a watcher started with the wait shuts down every
// connection the loop has not closed the first time it sees the mark. Nothing here is on the accept or
// serving path.

// shutLiveConns shuts down (SHUT_RDWR) the connections of liveConns[0..upTo]:
// the ones shutdown's close loop has not closed yet (it goes from the top index
// down and the table is left as it is). Not a fixed-file connection (its slot
// is an index, not a descriptor); a hijacked connection is not in the table.
// Worker thread.
func (w *Worker) shutLiveConns(upTo int) {
	for i := min(upTo, len(w.liveConns)-1); i >= 0; i-- {
		fd := w.liveConns[i]
		cs := w.conns[fd]
		if cs == nil || cs.fixedFile {
			continue
		}
		_ = unix.Shutdown(fd, unix.SHUT_RDWR)
	}
}

// lockDetachAtShutdown is cs.detachMu.Lock() for shutdown's close loop at
// index i. With no handler running it is the same lock. With one running the
// worker blocks in the same Lock as before (a graceful wait is unchanged), and a
// watcher goroutine, started only then, waits for the abandoned mark: the first
// time it sees it up it shuts down (SHUT_RDWR) the connections of liveConns[0..i]
// whose numbers it copied before the worker blocked. They are the ones the loop
// has not closed, and the worker closes none of them until the Lock returns and
// the watcher has been joined (stop, then done), so a number is shut only while
// it is still this worker's open connection; a hijacked connection is not in the
// table, and a dispatch goroutine closes nothing itself. Worker thread.
func (w *Worker) lockDetachAtShutdown(cs *connState, i int) {
	if cs.detachMu.TryLock() {
		return
	}
	fds := make([]int, 0, i+1)
	for j := min(i, len(w.liveConns)-1); j >= 0; j-- {
		fd := w.liveConns[j]
		if c := w.conns[fd]; c != nil && !c.fixedFile {
			fds = append(fds, fd)
		}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			if w.abandoned.Load() {
				for _, fd := range fds {
					select {
					case <-stop:
						return
					default:
					}
					_ = unix.Shutdown(fd, unix.SHUT_RDWR)
				}
				return
			}
		}
	}()
	cs.detachMu.Lock()
	close(stop)
	<-done
}
