//go:build linux

package iouring

// celeris#1381. An io_uring worker with nothing to serve wakes about 40 times a
// second: its idle ring wait is 100 ms, and the default ReadHeaderTimeout caps it
// at 25 ms. A longer wait for a worker that holds nothing was tried and removed:
// request latency comes before idle CPU, and the first request after an idle
// period is answered as in v1.5.11. These tests guard that an idle worker keeps
// the cap (TestIdleWorkerKeepsTheWaitCap1381, which reads the wait tier through
// ringWaitSeam on the worker's own thread, with no clock) and that what an idle
// worker must see (the first connection, a context cancel) is seen promptly.

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// settleShort1381 is enough for a worker to have left its 1 ms and 5 ms rounds for a test that
// does not measure the wait itself.
const settleShort1381 = 700 * time.Millisecond

func ok1381(t *testing.T, addr string) time.Duration {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	t0 := time.Now()
	if _, err := fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	return time.Since(t0)
}

// ringWaits1381 counts the ring waits each worker of the process makes, and keeps
// the wait tier (Worker.baseTimeout) of the last one and the longest tier among
// those that ended after more than 100 empty rounds, through ringWaitSeam: the
// seam passes each wait's own result through, and runs on the worker's thread, so
// it reads what the worker owns. Counting the voluntary context switches of the
// worker's thread instead reads the loop's waits plus what the Go runtime adds
// besides (celeris#1484).
type ringWaits1381 struct{ m sync.Map } // *Worker to *waitStat1381

type waitStat1381 struct {
	n    atomic.Int64 // ring waits that ended
	base atomic.Int64 // baseTimeout when the last one ended, in nanoseconds

	idleWaits atomic.Int64 // waits that ended with more than 100 empty rounds behind them
	idleMax   atomic.Int64 // the longest baseTimeout among those, in nanoseconds
}

func (rw *ringWaits1381) stat(w *Worker) *waitStat1381 {
	if v, ok := rw.m.Load(w); ok {
		return v.(*waitStat1381)
	}
	v, _ := rw.m.LoadOrStore(w, &waitStat1381{})
	return v.(*waitStat1381)
}

// countRingWaits1381 installs the counting seam for the test. Call it before the
// engine starts: the engine's own cleanup (registered later, run first) stops its
// workers before the seam is put back.
func countRingWaits1381(t *testing.T) *ringWaits1381 {
	t.Helper()
	rw := &ringWaits1381{}
	fn := func(w *Worker, _ ringWaitMode, err error) error {
		s := rw.stat(w)
		s.n.Add(1)
		b := int64(w.baseTimeout())
		s.base.Store(b)
		if w.emptyIters > 100 { // the worker's idle rounds, read on its own thread
			s.idleWaits.Add(1)
			if b > s.idleMax.Load() {
				s.idleMax.Store(b)
			}
		}
		return err
	}
	old := ringWaitSeam.Load()
	ringWaitSeam.Store(&fn)
	t.Cleanup(func() { ringWaitSeam.Store(old) })
	return rw
}

// idleWaitCap1381 is the longest wait tier (Worker.baseTimeout) an idle worker
// with the default ReadHeaderTimeout takes: the 25 ms cap of v1.5.11.
const idleWaitCap1381 = 25 * time.Millisecond

// TestIdleWorkerKeepsTheWaitCap1381 fails on a worker that takes a longer ring
// wait than v1.5.11's once it has been idle for a while: with the default
// ReadHeaderTimeout, every worker's ring waits that end with more than 100 empty
// rounds behind them (idleWaitsWanted1381 of them each) have a wait tier of at
// most idleWaitCap1381. The tier is read through ringWaitSeam on the worker's
// own thread, so the test counts no wake-ups and measures no time.
func TestIdleWorkerKeepsTheWaitCap1381(t *testing.T) {
	const idleWaitsWanted1381 = 10
	rw := countRingWaits1381(t)
	r := startPause886(t, 2, 0)
	r.e.mu.Lock()
	ws := slices.Clone(r.e.workers)
	r.e.mu.Unlock()
	enough := func() bool {
		for _, w := range ws {
			if rw.stat(w).idleWaits.Load() < idleWaitsWanted1381 {
				return false
			}
		}
		return true
	}
	// A poll for that state, bounded in time, not a sleep.
	settleBy := time.Now().Add(20 * time.Second)
	for !enough() && time.Now().Before(settleBy) {
		time.Sleep(10 * time.Millisecond) // a poll interval, not a synchronisation
	}
	for i, w := range ws {
		s := rw.stat(w)
		t.Logf("celeris1381 WAIT-CAP worker %d: %d ring waits after 100 empty rounds, the longest wait tier %v (cap %v)",
			i, s.idleWaits.Load(), time.Duration(s.idleMax.Load()), idleWaitCap1381)
		if s.idleWaits.Load() < idleWaitsWanted1381 {
			t.Errorf("worker %d made %d ring waits after 100 empty rounds in 20 s, want %d: the premise (an idle worker) did not hold", i, s.idleWaits.Load(), idleWaitsWanted1381)
		}
		if m := time.Duration(s.idleMax.Load()); m > idleWaitCap1381 {
			t.Errorf("worker %d waited on its ring with a tier of %v while idle, want at most %v: it waits longer than v1.5.11 with nothing to serve", i, m, idleWaitCap1381)
		}
	}
}

func TestFirstRequestAfterIdleIsNotStalled1381(t *testing.T) {
	r := startPause886(t, 2, 0)
	addr := r.e.Addr().String()
	var lat []time.Duration
	for range 3 {
		time.Sleep(settleShort1381)
		lat = append(lat, ok1381(t, addr))
	}
	s := slices.Clone(lat)
	slices.Sort(s)
	t.Logf("celeris1381 FIRST-REQUEST after idle: %v, median %v", lat, s[len(s)/2])
	if m := s[len(s)/2]; m > 40*time.Millisecond {
		t.Errorf("the first request after an idle took a median of %v, want at most 40ms", m)
	}
}

// A cancelled context ends an idle engine at once: the engine signals each
// worker's wake eventfd, whose poll the ring keeps armed.
func TestIdleShutdownIsPrompt1381(t *testing.T) {
	var lags []time.Duration
	for range 3 {
		r := startPause886(t, 2, 0)
		time.Sleep(settleShort1381)
		t0 := time.Now()
		if err := r.stop(t); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		lags = append(lags, time.Since(t0))
	}
	s := slices.Clone(lags)
	slices.Sort(s)
	t.Logf("celeris1381 IDLE-SHUTDOWN (cancel to Listen returning): %v, median %v", lags, s[len(s)/2])
	if m := s[len(s)/2]; m > 30*time.Millisecond {
		t.Errorf("an idle engine took a median of %v to stop, want at most 30ms", m)
	}
}
