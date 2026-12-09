//go:build linux

package epoll

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// celeris#1573: an Abandon that runs after Listen took the port 0 hold but
// before Listen published it (portHold) must still leave the port free: the
// hold is never held once Abandon has returned, it is closed exactly once, and
// Listen returns without serving. The server publishes the engine before the
// goroutine that calls Listen starts, so a shutdown whose deadline has already
// passed can call Abandon in that window; portHoldStoreHook holds Listen there.
func TestAbandonBeforePortHoldStore1573(t *testing.T) {
	owned := newOwnedSockets1104()
	reached := make(chan string, 1)
	release := make(chan struct{})
	storeHook := func(addr string) {
		owned.notePort(addr) // the hold is open here: name it by inode
		reached <- addr
		<-release
	}
	portHoldStoreHook.Store(&storeHook)
	var heldAfterAbandon atomic.Value
	portHoldHook = func(addr string) {
		// Runs right after the store. Reached after the abandon only when
		// Listen went on to start: the port must be free already.
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			heldAfterAbandon.Store(err.Error())
			return
		}
		_ = ln.Close()
	}
	t.Cleanup(func() { portHoldStoreHook.Store(nil); portHoldHook = nil })

	e := newPort0Engine895(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- e.Listen(ctx) }()
	var addr string
	select {
	case addr = <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("Listen never took the port 0 hold")
	}
	// Server.shutdown's order: cancel Listen's ctx, then, the deadline gone,
	// Abandon; a second call is harmless.
	cancel()
	e.Abandon()
	e.Abandon()
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Listen did not return after the abandon and the cancel")
	}
	if msg, _ := heldAfterAbandon.Load().(string); msg != "" {
		t.Fatalf("the port was held after Abandon had returned: %s", msg)
	}
	if left := owned.stillOpen(); len(left) != 0 {
		t.Fatalf("sockets the engine opened are still open: %s", strings.Join(left, "; "))
	}
	if f := e.portHold.Load(); f != nil && f != abandonedHold {
		t.Fatalf("portHold still holds %v after Listen returned", f)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("net.Listen on %s after Listen returned: %v", addr, err)
	}
	_ = ln.Close()
}
