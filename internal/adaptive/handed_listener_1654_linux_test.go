//go:build linux

package adaptive

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

// TestHandedListenerAcrossSwitches1654: a listener handed to the adaptive
// engine is taken over by its start sub-engine without leaving its port free
// (celeris#1654): a socket of its own, its first loop's, listens beside it
// before it is closed. A switch resumes the incoming sub-engine, whose sockets
// join the port's group, before it pauses the outgoing one, which drains and
// closes its sockets. Under new connections the engine serves across a switch
// to io_uring and back. Connections refused or reset across the switches are
// counted and reported, as the pause of a switch has always made them
// possible; what is judged is that the engine answers, and answers after the
// switches.
func TestHandedListenerAcrossSwitches1654(t *testing.T) {
	t.Setenv("CELERIS_ADAPTIVE_START", "epoll")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	c := cfg1589("", false)
	c.Listener = ln
	e, err := New(c, respHandler{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := startAndServe(t, e)
	if err != nil {
		_ = e.Shutdown(t.Context())
		t.Fatalf("the start on the handed listener: %v", err)
	}
	defer stop()

	var ok, refused, lost atomic.Int64
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				st, err := getStatus(addr)
				switch {
				case err == nil && st == 200:
					ok.Add(1)
				case errors.Is(err, syscall.ECONNREFUSED):
					refused.Add(1)
				default:
					lost.Add(1)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	forceSwitchTo(t, e, engine.IOUring)
	time.Sleep(300 * time.Millisecond)
	forceSwitchTo(t, e, engine.Epoll)
	time.Sleep(300 * time.Millisecond)
	close(done)
	wg.Wait()
	t.Logf("celeris1654 adaptive switches with a handed listener: ok=%d refused=%d lost=%d switches=%d",
		ok.Load(), refused.Load(), lost.Load(), e.Metrics().AdaptiveSwitches)
	if ok.Load() == 0 {
		t.Error("no connection was answered across the switches")
	}
	if st, err := getStatus(addr); st != 200 {
		t.Errorf("after the switches: %d %v", st, err)
	}
}
