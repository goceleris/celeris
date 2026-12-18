//go:build linux

package iouring

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// errWorkersGapNotReached is what the start in TestMetricsWorkersDuringTheListenGap
// reports when Listen neither failed nor reached the gap in time.
var errWorkersGapNotReached = errors.New("listen neither failed nor reached the gap within 10s")

// TestMetricsWorkersDuringTheListenGap pins the start-up window in which a
// server answers requests while Metrics().Workers read 0 on io_uring. The
// first worker to be ready serves at once, but Listen publishes e.workers
// (and then the address) only after EVERY worker is ready and a few start-up
// steps have run. Measured once in 40 starts, EngineInfo().Metrics.Workers read
// 0 in that window. Metrics now takes the count from the workers Listen has
// created (starting), which it stores before any worker runs.
//
// The window is held open with listenGapSeam: Listen blocks after every worker
// is ready and before it writes e.workers and the address, while the workers
// serve. The port is fixed, so a client can dial it before the address is
// published. Asserted:
//   - the premise: Addr() and NumWorkers() (which still follows e.workers) are
//     still the unpublished ones at every response, so the test fails loudly if
//     the gap is not there;
//   - at every response served inside the gap, Metrics().Workers >= 1;
//   - a goroutine calls Metrics() in a loop from the gap until the address is
//     published, for the race detector (Listen's write of e.workers against the
//     new read of starting), and the count it reads never goes down;
//   - once the gap is released, Workers == NumWorkers().
//
// On main's Metrics the count reads 0 in the gap and the first assertion fails.
// The count it ends at is the resolved one: at tier base or under a memlock cap
// of one worker it is 1, and the assertions hold (>= 1, then == NumWorkers()).
//
// Run it on linux with
//
//	go test -race -count=20 -run TestMetricsWorkersDuringTheListenGap ./internal/engine/iouring/
func TestMetricsWorkersDuringTheListenGap(t *testing.T) {
	addr := freeAddr639(t) // a fixed port: the client knows where to dial before Addr() is published
	inGap := make(chan struct{})
	releaseGap := make(chan struct{})
	var inGapOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseGap) }) }
	seam := func() {
		inGapOnce.Do(func() { close(inGap) })
		<-releaseGap
	}
	listenGapSeam.Store(&seam)
	t.Cleanup(func() { listenGapSeam.Store(nil) })

	var run *engineRun896
	_, _, err := retryRingENOMEM(func() error {
		e, err := New(resource.Config{
			Addr:      addr,
			Engine:    engine.IOUring,
			Protocol:  engine.HTTP1,
			Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
			Resources: resource.Resources{Workers: 4},
		}, respondingHandler{})
		if err != nil {
			skipOrFail656(t, "New: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done, returned := listenAsync896(ctx, e)
		select {
		case <-inGap:
			run = &engineRun896{e: e, cancel: cancel, done: done, returned: returned}
			return nil
		case lerr := <-done:
			cancel()
			if lerr == nil {
				lerr = errors.New("listen returned nil before the gap")
			}
			return lerr
		case <-time.After(10 * time.Second):
			cancel()
			release()
			select {
			case <-returned:
			case <-time.After(10 * time.Second):
			}
			return errWorkersGapNotReached
		}
	})
	if err != nil {
		if ioUringUnavailable639(err) {
			skipUnlessIOUringUnusable(t, err)
		}
		t.Fatalf("engine start on %s: %v", addr, err)
	}
	run.reapAtCleanup(t, release)
	e := run.e

	// Listen is inside the gap: every worker is ready, e.workers and the
	// address are not published.
	if e.Addr() != nil || e.NumWorkers() != 0 {
		t.Fatalf("not exercised: the engine is not in the gap (Addr %v, NumWorkers %d)", e.Addr(), e.NumWorkers())
	}

	// From the gap until the address is published, Metrics in a loop: the
	// race detector sees Listen's write of e.workers against it, and the
	// count may not go down once seen.
	var stop atomic.Bool
	var wentDown atomic.Int64
	hammerEnded := make(chan struct{})
	go func() {
		defer close(hammerEnded)
		prev := 0
		for !stop.Load() {
			w := e.Metrics().Workers
			if w < prev {
				wentDown.Add(1)
			}
			prev = w
			runtime.Gosched()
		}
	}()
	stopHammer := func() {
		stop.Store(true)
		<-hammerEnded
	}
	defer stopHammer()

	// Requests are answered inside the gap. The kernel spreads the
	// connections over the workers' listeners, and each worker serves from the
	// moment it is ready.
	const conns, perConn = 4, 4
	served := 0
	for c := range conns {
		nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatalf("not exercised: dial %d: %v", c, err)
		}
		defer func() { _ = nc.Close() }()
		br := bufio.NewReader(nc)
		for r := range perConn {
			req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/ping", nil)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
			if err := req.Write(nc); err != nil {
				t.Fatalf("not exercised: write %d/%d: %v", c, r, err)
			}
			resp, err := http.ReadResponse(br, req)
			if err != nil {
				t.Fatalf("not exercised: no response %d/%d inside the gap: %v", c, r, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("response %d/%d: status %d", c, r, resp.StatusCode)
			}
			// The response came from a worker; the gap must still be held.
			if e.Addr() != nil || e.NumWorkers() != 0 {
				t.Fatalf("not exercised: the gap ended before response %d/%d (Addr %v, NumWorkers %d)",
					c, r, e.Addr(), e.NumWorkers())
			}
			served++
			if w := e.Metrics().Workers; w < 1 {
				t.Errorf("a response was served (%d/%d) while Metrics().Workers = %d: the count is not published when a worker can answer",
					c, r, w)
			}
		}
	}

	// The gap ends: the count is the number of workers published.
	release()
	deadline := time.Now().Add(10 * time.Second)
	for e.Addr() == nil {
		select {
		case lerr := <-run.done:
			t.Fatalf("Listen returned %v after the gap", lerr)
		case <-time.After(time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the address was not published within 10s of the gap's end")
		}
	}
	stopHammer()
	if n := wentDown.Load(); n != 0 {
		t.Errorf("Metrics().Workers went down %d time(s) between the gap and the published address", n)
	}
	n, w := e.NumWorkers(), e.Metrics().Workers
	t.Logf("%d responses served inside the gap; after it Workers = %d, NumWorkers = %d", served, w, n)
	if n < 1 || w != n {
		t.Errorf("after the gap Metrics().Workers = %d, NumWorkers() = %d: want them equal and at least 1", w, n)
	}
}
