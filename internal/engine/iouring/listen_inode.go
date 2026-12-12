//go:build linux

package iouring

import (
	"sync"
	"weak"

	"golang.org/x/sys/unix"
)

// A worker's listener is named, for Engine.Abandon, by its descriptor number
// AND its inode, published together in one atomic pointer (listenRef): the
// number alone is the worker's, which closes it on its own schedule and which
// the process then reissues, and the worker's own field for it is written by
// the worker thread with no lock (the loop reads it on every accept). Abandon
// duplicates the number and shuts the duplicate down only if it names the
// published inode (abandon.Shutdown), so a number the worker has closed and the
// process has reissued is left alone, and one that is still the worker's
// listener is reached whatever the worker does next. The pair is recorded where
// the socket is created, by createListenSocket, so neither the event loop
// (Worker.run) nor the accept path carries a line for it.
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

// listenRef is a worker's listener as Engine.Abandon needs it.
type listenRef struct {
	fd   int
	ino  uint64
	port int // the socket's own local port, for abandon.Shutdown before Engine.Addr is published
}

// noteListenSocket records the descriptor and the inode of the listen socket
// fd, just created on the calling thread, as its worker's listener
// (Worker.listenRef), and reports whether Engine.Abandon has marked the worker. A
// failed fstat publishes nothing and reports false.
func noteListenSocket(fd int) (abandoned bool) {
	v, ok := listenSinks.Load(unix.Gettid())
	if !ok {
		return false
	}
	w := v.(weak.Pointer[Worker]).Value()
	if w == nil {
		return false
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return false
	}
	port := 0
	switch sa := func() unix.Sockaddr { sa, _ := unix.Getsockname(fd); return sa }().(type) {
	case *unix.SockaddrInet4:
		port = sa.Port
	case *unix.SockaddrInet6:
		port = sa.Port
	}
	w.listenRef.Store(&listenRef{fd: fd, ino: st.Ino, port: port})
	// After the publication: Abandon stores its mark and then reads the
	// published listener, so one of the two sees the other (celeris#1573).
	return w.abandoned.Load()
}
