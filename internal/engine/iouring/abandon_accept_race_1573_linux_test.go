//go:build linux

package iouring

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// lateStartHandler1573 is holdHandler896 with a second async route (/async)
// that answers at once, and a count of the handlers that start after the
// test says Engine.Abandon has returned (late). /hold, the HTTP/2 stream that
// keeps a worker in stopAccepting, is not counted.
type lateStartHandler1573 struct {
	*holdHandler896
	returned *atomic.Bool  // set by the test once Abandon has returned
	late     *atomic.Int64 // handlers (not /hold) that started after that
}

func (h lateStartHandler1573) HandleStream(ctx context.Context, s *stream.Stream) error {
	if s.Path != "" && s.Path != "/hold" && h.returned.Load() {
		h.late.Add(1)
	}
	return h.holdHandler896.HandleStream(ctx, s)
}

func (h lateStartHandler1573) RouteAsync(_, path string) bool {
	return path == "/hold" || path == "/async"
}

// TestAbandonWhileCancelAcceptHoldsAWorker1573 forces the order of the
// reader's R4.2 on io_uring: a worker that is not stuck reaches stopAccepting
// (here because an HTTP/2 stream handler is still running on the worker pool,
// celeris#896) and is held at the entry of cancelAccept (cancelAcceptSeam); a
// client connects and sends a complete request meanwhile, so that at the base
// tier, where nothing defers the task work, the kernel completes the worker's
// armed accept and the new socket's completion sits unreaped in the CQ ring;
// Engine.Abandon runs in that state (it walks the conn table, which the new
// connection is not in, and shuts the listener down, which does nothing to a
// socket already accepted); the worker is released.
//
// Without the stop path's check of the abandoned mark, what happened (read
// from a trace of this test at the base tier; the accept is the CQ ring's first
// entry when the worker is released) was:
// cancelAccept's loop dispatches the accept through processCQE, which
// registers the connection and places its recv; the loop ends in the same
// pass (the cancel answered that nothing is armed), and stopAccepting returns
// to the iteration it was called in, whose wait submits that recv. The
// request is complete in the socket, so the recv completes at once and the
// handler runs, after Abandon has returned. On an inline route its response is
// only placed (a SEND SQE, not yet submitted): the next iteration's top sees
// the abandoned mark and runs shutdown, whose endOwedOpsAtShutdown shuts the
// socket down both ways before the SEND is submitted, so the client reads
// nothing and an orderly end of stream. On an async route the handler runs on
// its dispatch goroutine, which writes with unix.Write: if it gets there
// before that shutdown reaches the socket, its bytes reach the client.
//
// Now cancelAccept's loop reads the mark before it dispatches a completion
// (processCQEUnlessMarked): the accept's descriptor is closed and never
// registered, so no recv is placed and no handler starts; the client's
// connection is reset (its request was never read).
//
// The two cells are the two routes. Each asserts what the abandon promises:
// no handler starts after Abandon has returned (the inline cell fails on this
// alone, every run, without the engine change), zero bytes reach the client
// (the async cell can fail on this: it is a race of microseconds, so a pass of
// that cell says less than a fail), and the connection ends, not hangs.
//
// At the high tier (DEFER_TASKRUN) the accept is not completed while the
// worker is held, the connection is still in the listener's queue, and the
// listener's shutdown resets it: that arm passes without the engine change,
// and says so in its log line (tier=high).
func TestAbandonWhileCancelAcceptHoldsAWorker1573(t *testing.T) {
	for _, c := range []struct{ name, path string }{
		{"inline", "/plain"},
		{"async", "/async"},
	} {
		t.Run(c.name, func(t *testing.T) { abandonWhileCancelAcceptHolds1573(t, c.path) })
	}
}

func abandonWhileCancelAcceptHolds1573(t *testing.T, path string) {
	addr := freeAddr639(t)
	hh := newHoldHandler896(false)
	var returned atomic.Bool
	var late atomic.Int64
	h := lateStartHandler1573{holdHandler896: hh, returned: &returned, late: &late}
	run := startHold896(t, addr, 2, 0, h)
	defer run.reap(t)
	defer hh.unblock() // runs before the reap: the /hold handler must end for Listen to return

	// An HTTP/2 stream handler running on the worker pool: the worker that
	// owns the connection waits for it, and stops accepting first.
	c := h2Request896(t, addr, "/hold")
	defer func() { _ = c.Close() }()
	select {
	case <-hh.started:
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
		t.Fatal("not exercised: the shutdown never reached cancelAccept")
	}
	// The other worker has no HTTP/2 stream to wait for and has left its
	// listener group; the held worker's listener is the only one open.
	time.Sleep(100 * time.Millisecond)

	x, err := net.Dial("tcp", addr)
	if err != nil {
		close(releaseSeam)
		t.Fatalf("not exercised: the connection while the worker is held: %v", err)
	}
	defer func() { _ = x.Close() }()
	if _, err := x.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		close(releaseSeam)
		t.Fatalf("not exercised: %v", err)
	}
	time.Sleep(200 * time.Millisecond) // the kernel completes the armed accept (base tier)

	run.e.Abandon()
	returned.Store(true)
	close(releaseSeam)

	_ = x.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, rerr := io.ReadAll(x)
	hh.unblock()
	if _, err := run.stopped(); err != nil {
		t.Errorf("Listen returned %v", err)
	}
	// Read after Listen returned: the dispatch goroutines of an async route
	// are joined by then.
	t.Logf("%s route=%s: client X read %d bytes %q (err %v); %d handler(s) started after Abandon returned",
		describeEngine896(run.e), path, len(got), got, rerr, late.Load())
	if n := late.Load(); n != 0 {
		t.Errorf("%d handler(s) started for a connection accepted while the worker was held in cancelAccept and Abandon ran, after Abandon had returned", n)
	}
	if len(got) != 0 {
		t.Errorf("%d bytes reached the client of a connection accepted while the worker was held in cancelAccept and Abandon ran: %q", len(got), got)
	}
	if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
		t.Errorf("the connection accepted while the worker was held was left open: no end of stream or reset within 3 s")
	}
}
