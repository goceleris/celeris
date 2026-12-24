//go:build linux

package iouring

import (
	"slices"
	"testing"
	"time"
)

// TestListenerCountDropsBeforeThePausedListenerIsReleased1794: with the
// outgoing engine's workers held at the start of their close, the engine counts
// no listener while the kernel still lists every one of them; once the workers
// say they closed, none of them is left, with no wait (celeris#1794).
func TestListenerCountDropsBeforeThePausedListenerIsReleased1794(t *testing.T) {
	fds0 := openFDs98(t)
	addr := pickAddr98(t)
	x := startOn98(t, addr, true)
	y := startOn98(t, addr, true)
	xs := workers662(x.e)
	nx, ny := len(xs), len(workers662(y.e))

	entered := make(chan struct{}, nx)
	release := make(chan struct{})
	released := false
	hold := func(w *Worker, _ int) {
		if slices.Contains(xs, w) {
			entered <- struct{}{}
			<-release
		}
	}
	cancelAcceptSeam.Store(&hold)
	t.Cleanup(func() {
		cancelAcceptSeam.Store(nil)
		if !released {
			close(release)
		}
	})

	x.e.SetCloseGate(y.e.LacksListener)
	t.Logf("CLOSEGATE98 ENTRY: %s", leaveBySwitch98(x.e))
	for range nx {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("premise: the outgoing workers did not reach their close")
		}
	}
	if got := x.e.ListenerCount(); got != 0 {
		t.Errorf("outgoing ListenerCount during the close = %d, want 0", got)
	}
	if n := listenersOn98(t, addr); n != nx+ny {
		t.Errorf("LISTEN sockets on the port while the outgoing workers are closing = %d, want %d", n, nx+ny)
	}
	if closed98(x.e) {
		t.Error("the outgoing workers say they closed while their listeners still listen")
	}
	// Still listening, but out of the draw: a connection made now is the
	// incoming engine's (the held workers would not answer it). With one loop
	// per engine there is no group to steer within.
	for i := 0; nx >= 2 && i < 10; i++ {
		if !getOK98(addr) {
			t.Errorf("connection %d made while the outgoing workers are closing was not served", i)
			break
		}
	}

	released = true
	close(release)
	if !eventually98(5*time.Second, func() bool { return closed98(x.e) }) {
		t.Fatal("the outgoing workers did not finish their close")
	}
	if n := listenersOn98(t, addr); n != ny {
		t.Errorf("LISTEN sockets on the port once the outgoing workers closed = %d, want %d", n, ny)
	}
	cancelAcceptSeam.Store(nil)
	x.stop(t)
	y.stop(t)
	if !eventually98(3*time.Second, func() bool { return openFDs98(t) <= fds0 }) {
		t.Errorf("descriptors %d after both engines ended, %d before", openFDs98(t), fds0)
	}
}
