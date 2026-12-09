//go:build linux

package iouring

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// TestAbandonWhileCancelAcceptHoldsAWorker1573 forces the order of the
// reader's R4.2 on io_uring: a worker that is not stuck reaches stopAccepting
// (here because an HTTP/2 stream handler is still running on the worker pool,
// celeris#896) and is held at the entry of cancelAccept (cancelAcceptSeam); a
// client connects and sends its request meanwhile, so that at the base tier,
// where nothing defers the task work, the kernel completes the worker's armed
// accept and the new socket's completion sits unreaped in the CQ ring;
// Engine.Abandon runs in that state (it walks the conn table, which the new
// connection is not in, and shuts the listener down, which does nothing to a
// socket already accepted); the worker is released. cancelAccept's loop then
// dispatches every completion but its own through processCQE: the accept
// registers the connection, its recv is submitted by the next enter, its
// handler runs, and the response is sent on a socket Abandon never reached.
//
// The client's side is asserted: zero bytes, and the connection ends (a reset
// or a close, not a hang). At the high tier (DEFER_TASKRUN) the accept is not
// completed while the worker is held, the connection is still in the
// listener's queue, and the listener's shutdown resets it: that arm passes
// without the engine change, and says so in its log line.
func TestAbandonWhileCancelAcceptHoldsAWorker1573(t *testing.T) {
	addr := freeAddr639(t)
	h := newHoldHandler896(false)
	run := startHold896(t, addr, 2, 0, h)
	defer run.reap(t)

	// An HTTP/2 stream handler running on the worker pool: the worker that
	// owns the connection waits for it, and stops accepting first.
	c := h2Request896(t, addr, "/hold")
	defer func() { _ = c.Close() }()
	select {
	case <-h.started:
	case <-time.After(5 * time.Second):
		t.Fatal("not exercised: the /hold handler never ran")
	}

	inSeam := make(chan struct{})
	releaseSeam := make(chan struct{})
	var once sync.Once
	setCancelAcceptSeam1229(t, func(_ *Worker, _ int) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(inSeam)
			<-releaseSeam
		}
	})
	run.cancel()
	select {
	case <-inSeam:
	case <-time.After(5 * time.Second):
		close(releaseSeam)
		h.unblock()
		t.Fatal("not exercised: the shutdown never reached cancelAccept")
	}
	// The other worker has no HTTP/2 stream to wait for and has left its
	// listener group; the held worker's listener is the only one open.
	time.Sleep(100 * time.Millisecond)

	x, err := net.Dial("tcp", addr)
	if err != nil {
		close(releaseSeam)
		h.unblock()
		t.Fatalf("not exercised: the connection while the worker is held: %v", err)
	}
	defer func() { _ = x.Close() }()
	if _, err := x.Write([]byte("GET /plain HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		close(releaseSeam)
		h.unblock()
		t.Fatalf("not exercised: %v", err)
	}
	time.Sleep(200 * time.Millisecond) // the kernel completes the armed accept (base tier)

	run.e.Abandon()
	close(releaseSeam)

	_ = x.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, rerr := io.ReadAll(x)
	t.Logf("%s: client X read %d bytes %q (err %v)", describeEngine896(run.e), len(got), got, rerr)
	h.unblock()
	if _, err := run.stopped(); err != nil {
		t.Errorf("Listen returned %v", err)
	}
	if len(got) != 0 {
		t.Errorf("%d bytes reached the client of a connection accepted while the worker was held in cancelAccept and Abandon ran: %q", len(got), got)
	}
	if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
		t.Errorf("the connection accepted while the worker was held was left open: no end of stream or reset within 3 s")
	}
}
