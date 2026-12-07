//go:build linux

package iouring

import (
	"sync"
	"weak"

	"golang.org/x/sys/unix"
)

// A worker's listener is named, for Engine.Abandon, by its inode, and not by
// its descriptor number: the number is the worker's, which closes it on its own
// schedule and which the process then reissues, and the worker's own field for
// it is written by the worker thread with no lock (the loop reads it on every
// accept). The inode is recorded where the socket is created, by
// createListenSocket, so neither the event loop (Worker.run) nor the accept
// path carries a line for it.
//
// createListenSocket does not know its worker, but it runs on the worker's own
// locked OS thread (Worker.run locks it before anything else, and a listener
// is created only from there: at start, and again when a paused worker
// resumes), and Worker.pinOwnThread, which runs first on that thread, records
// which worker owns it. A thread that no worker registered (a probe, a test)
// has no sink and records nothing.

// listenSinks maps the OS thread id of a worker thread to its worker, weakly: a
// worker whose start failed before shutdown ran is not kept alive by the entry.
var listenSinks sync.Map // int -> weak.Pointer[Worker]

// registerListenSink makes w the owner of the calling (locked) thread's
// listeners. Worker thread, once, from pinOwnThread.
func (w *Worker) registerListenSink() {
	listenSinks.Store(unix.Gettid(), weak.Make(w))
}

// unregisterListenSink forgets the calling thread. Worker thread, at the end of
// shutdown, after which the thread is terminated with its goroutine (the loop
// never unlocks it) and its id may be reissued to a thread that is no worker's.
func (w *Worker) unregisterListenSink() {
	listenSinks.CompareAndDelete(unix.Gettid(), weak.Make(w))
}

// noteListenSocket records the inode of the listen socket fd, just created on
// the calling thread, as its worker's listener (Worker.listenIno).
func noteListenSocket(fd int) {
	v, ok := listenSinks.Load(unix.Gettid())
	if !ok {
		return
	}
	w := v.(weak.Pointer[Worker]).Value()
	if w == nil {
		return
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil {
		w.listenIno.Store(st.Ino)
	}
}
