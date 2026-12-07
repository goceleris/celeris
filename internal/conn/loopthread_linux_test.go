//go:build linux

package conn

import (
	"runtime"
	"testing"
)

func TestOnLoopThread(t *testing.T) {
	if OnLoopThread() {
		t.Fatal("a test goroutine is not on an event loop")
	}
	res := make(chan [3]bool, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		before := OnLoopThread()
		unregister := RegisterLoopThread()
		on := OnLoopThread()
		unregister()
		res <- [3]bool{before, on, OnLoopThread()}
	}()
	if r := <-res; r != [3]bool{false, true, false} {
		t.Fatalf("before, registered, after = %v, want false, true, false", r)
	}
	// Another goroutine, on its own thread, is never reported on the loop.
	other := make(chan bool, 1)
	stop := make(chan struct{})
	ready := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer RegisterLoopThread()()
		close(ready)
		<-stop
	}()
	<-ready
	go func() { other <- OnLoopThread() }()
	if <-other {
		t.Fatal("a goroutine that is not the loop was reported on it")
	}
	close(stop)
}
