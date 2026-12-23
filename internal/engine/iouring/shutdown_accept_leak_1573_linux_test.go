//go:build linux

package iouring

import (
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The two states in which a worker's shutdown used to leave an accepted
// descriptor open (celeris#1573, H3): its drain skipped because the cancel of
// the listen socket's accept found no room in the SQ ring and no connection is
// owed, and its drain stopping on a ring error before the reap. Both leave an
// accept completion in the CQ ring that nothing reaps, with a descriptor no table
// holds: the client's connection stays open, with no answer, after the worker has
// ended.
//
// The rig: the Listen context is cancelled and the first worker to reach its
// shutdown drain is held there (sendDrainSeam), so the connection X that
// connects meanwhile is accepted by the kernel into the worker's armed
// single-shot accept (the base tier: nothing defers the completion) and its
// completion sits unreaped in the CQ ring. The worker is released with nothing
// to send and nothing to read, so it shuts down; the seam (drainFaultSeam) makes
// the drain give up the way a full SQ ring or a ring error does. X sent its
// request, so a closed descriptor ends its connection at once (a reset, as its
// request was unread) and a leaked one leaves the client waiting.
//
// At the high tier (DEFER_TASKRUN) the accept is not completed while the worker
// is held, X is still in the listener's queue and its close resets it: the cell
// logs that and passes there.
func TestShutdownLeaksNoAcceptedDescriptor1573(t *testing.T) {
	for _, c := range []struct {
		name string
		site int
		idle int // idle keep-alive connections: a conn is owed an op, so the drain runs
	}{
		{"sq-full", drainFaultSQFull, 0},
		{"ring-error", drainFaultRingErr, 8},
	} {
		t.Run(c.name, func(t *testing.T) { shutdownLeakCell1573(t, c.site, c.idle) })
	}
}

func shutdownLeakCell1573(t *testing.T, site, idle int) {
	addr := freeAddr639(t)
	h := &pauseRouteHandler1573{}

	var held atomic.Pointer[Worker]
	inHold := make(chan struct{})
	releaseHold := make(chan struct{})
	var holdOnce, releaseOnce sync.Once
	hold := func(w *Worker) {
		first := false
		holdOnce.Do(func() { first = true })
		if first {
			held.Store(w)
			close(inHold)
			<-releaseHold
		}
	}
	sendDrainSeam.Store(&hold)
	t.Cleanup(func() { sendDrainSeam.Store(nil) })
	var faulted atomic.Bool
	fault := func(w *Worker, s int) bool {
		return s == site && w == held.Load() && faulted.CompareAndSwap(false, true)
	}
	drainFaultSeam.Store(&fault)
	t.Cleanup(func() { drainFaultSeam.Store(nil) })

	release := func() { releaseOnce.Do(func() { close(releaseHold) }) }
	run := startRig1573(t, addr, h, rigOpts1573{waitAddr: true}, release)
	defer release()

	// Idle keep-alive connections, each answered once: the worker that owns one
	// owes the kernel its armed recv.
	for i := 0; i < idle; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("not exercised: dial idle %d: %v", i, err)
		}
		defer func() { _ = c.Close() }()
		if _, err := c.Write([]byte("GET /idle HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatalf("not exercised: write idle %d: %v", i, err)
		}
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		var got []byte
		buf := make([]byte, 512)
		for !strings.Contains(string(got), "served") {
			n, err := c.Read(buf)
			got = append(got, buf[:n]...)
			if err != nil {
				t.Fatalf("not exercised: idle %d not answered: %v", i, err)
			}
		}
	}

	run.cancel()
	select {
	case <-inHold:
	case <-time.After(5 * time.Second):
		t.Fatal("not exercised: no worker reached its shutdown drain")
	}
	time.Sleep(100 * time.Millisecond) // the other worker has left the listener group

	x, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("not exercised: dial X: %v", err)
	}
	defer func() { _ = x.Close() }()
	if _, err := x.Write([]byte("GET /x HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatalf("not exercised: write X: %v", err)
	}
	time.Sleep(200 * time.Millisecond) // the kernel completes the armed accept (base tier)

	release()
	_ = x.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, rerr := io.ReadAll(x)
	if _, err := run.stopped(); err != nil {
		t.Errorf("Listen returned %v", err)
	}
	tier := describeEngine896(run.e)
	t.Logf("%s: fault forced %v; client X read %d bytes %q (err %v)", tier, faulted.Load(), len(got), got, rerr)
	if !strings.HasPrefix(tier, "tier=base") {
		t.Logf("%s: the accept is not completed while the worker is held: not exercised at this tier", tier)
		return
	}
	if !faulted.Load() {
		t.Fatal("not exercised: the drain never reached the forced give-up")
	}
	if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
		t.Errorf("the connection accepted while the worker was held was left open after the worker ended: no end of stream or reset within 3 s (its descriptor leaked)")
	}
	if len(got) != 0 {
		t.Errorf("%d bytes reached the client of a connection accepted while the worker shut down: %q", len(got), got)
	}
}
