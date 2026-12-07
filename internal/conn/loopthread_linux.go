//go:build linux

package conn

import (
	"sync"
	"syscall"
)

// loopThreads holds the OS threads of the engines' event loops, by thread id.
// A loop locks its goroutine to its thread for as long as it runs
// (runtime.LockOSThread), so no other goroutine runs on that thread: a caller
// whose thread is in the set is the loop itself, running a handler inline.
var loopThreads sync.Map

// RegisterLoopThread records the calling goroutine's OS thread as an event
// loop's. The goroutine must be locked to its thread. The returned function
// removes the record and is to be called when the loop ends.
func RegisterLoopThread() (unregister func()) {
	tid := syscall.Gettid()
	loopThreads.Store(tid, struct{}{})
	return func() { loopThreads.Delete(tid) }
}

// OnLoopThread reports whether the caller is running on an event loop's
// thread, one of the loops of the native engines. A syscall: it is for the
// rare calls that must refuse to block there, not for a path taken per
// request.
func OnLoopThread() bool {
	_, ok := loopThreads.Load(syscall.Gettid())
	return ok
}
