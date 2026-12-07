//go:build linux

package iouring

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/mono"
)

// The bound engages under a long run queue and releases when the queue is
// gone. (A bare Worker has no ring: the submit that precedes the yield on a
// real one is skipped here.) The worker goroutine is locked to its thread, as
// a worker is, and the process has one processor. With eight goroutines that spin (always
// runnable, each holds the processor for a scheduler slice of about 10 ms
// before it is preempted), a yield waits behind several of their slices, tens
// of milliseconds against a bound of one slice, and the worker skips the
// following asks: 1, 2, 4, ... Once the spinners have ended, a yield is short
// again, the back-off ends and every ask yields.
//
// It reads the worker's own back-off state between calls, on the goroutine that
// makes them (as the worker thread would): Pending() > 0 before a call means the
// call skips. The scheduler may resume the yielder first about once in 61
// ticks (it then takes from the global queue first), so a long phase can have
// a short yield in it; the counts below have room for that.
func TestYieldBoundEngagesAndReleases(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	l := &Worker{}
	ask := func() (yielded bool, took time.Duration) {
		pending := l.wsBackoff.Pending()
		l.wsPending = true
		t0 := time.Now()
		l.yieldAfterWSBatch()
		took = time.Since(t0)
		if pending > 0 {
			if got := l.wsBackoff.Pending(); got != pending-1 {
				t.Fatalf("a skipped ask left %d to skip, want %d", got, pending-1)
			}
			return false, took
		}
		return true, took
	}

	// A long run queue.
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			spins := 0
			for !stop.Load() {
				spins++
			}
			_ = spins
		}()
	}
	const longAsks = 60
	yields, longest, maxRun, run := 0, time.Duration(0), 0, 0
	for range longAsks {
		y, d := ask()
		if y {
			yields++
			longest = max(longest, d)
			run = 0
		} else {
			run++
			maxRun = max(maxRun, run)
		}
	}
	engagedAtEnd := l.wsBackoff.Engaged()
	stop.Store(true)
	wg.Wait() // the spinners run (this goroutine blocks) and end
	t.Logf("long queue: %d of %d asks yielded, longest yield %v, longest run of skips %d, engaged at the end %v", yields, longAsks, longest, maxRun, engagedAtEnd)
	if longest <= engine.WSYieldBound*time.Nanosecond {
		t.Fatalf("no yield took longer than the bound (%v) beside 8 spinners: the test did not make a long run queue", time.Duration(engine.WSYieldBound))
	}
	// With every yield long: 1, 2, 4, 8, 16 skips, 6 yields in 60 asks. A
	// short yield among them restarts the runs; 20 is far above that.
	if yields > 20 {
		t.Fatalf("under a long run queue %d of %d asks yielded: the bound did not engage", yields, longAsks)
	}
	if maxRun < 8 {
		t.Fatalf("under a long run queue the longest run of skipped asks was %d, want at least 8: the back-off did not double", maxRun)
	}

	// The queue is gone: within the run that was pending the back-off ends,
	// and the asks yield again.
	released := -1
	for i := range engine.WSYieldCap + 2 {
		ask()
		if !l.wsBackoff.Engaged() {
			released = i
			break
		}
	}
	if released < 0 {
		t.Fatalf("the back-off did not end within %d asks after the run queue was gone (pending %d)", engine.WSYieldCap+2, l.wsBackoff.Pending())
	}
	const after = 200
	yields = 0
	for range after {
		if y, _ := ask(); y {
			yields++
		}
	}
	t.Logf("queue gone: released after %d asks; then %d of %d asks yielded", released+1, yields, after)
	// A slow machine can make a yield long now and then (a run of 1 or 2
	// skips each time); half is far below what a release gives.
	if yields < after/2 {
		t.Fatalf("after the run queue was gone only %d of %d asks yielded: the back-off did not release", yields, after)
	}
}

// wsBackoff sits in the padding after wsPending, which sits in the padding
// after sendsPending: h2Conns, the field after them, is where it was without
// either (TestWSPendingSitsInWorkerPadding checks that too). wsBackoff is
// 2-byte aligned, so it starts one byte after wsPending ends.
func TestWSBackoffSitsInWorkerPadding(t *testing.T) {
	var w Worker
	if got, want := unsafe.Offsetof(w.wsBackoff), unsafe.Offsetof(w.wsPending)+2; got != want {
		t.Fatalf("wsBackoff is at offset %d, want %d (the next 2-byte boundary after wsPending)", got, want)
	}
	if end, next := unsafe.Offsetof(w.wsBackoff)+unsafe.Sizeof(w.wsBackoff), unsafe.Offsetof(w.h2Conns); end > next || next != unsafe.Offsetof(w.sendsPending)+7 {
		t.Fatalf("wsBackoff ends at %d and h2Conns is at %d, want h2Conns at %d: the back-off does not fit the padding", end, next, unsafe.Offsetof(w.sendsPending)+7)
	}
}

// The bound through the clock it reads, with no scheduler timing in the
// result: mono's test seam moves the clock by step at every read, so each
// yield measures exactly one step. Steps above engine.WSYieldBound engage the
// back-off and double its runs of skipped asks, 1, 2, 4, up to
// engine.WSYieldCap; the bound itself and anything under it end the back-off,
// and from then on every ask yields. The worker really yields (runtime.Gosched)
// on every ask that is not skipped; only the measured time is the seam's.
// (The seam is process-wide: a read by another worker in between adds a step,
// which keeps a long step long, and the short step is a fiftieth of the bound.)
func TestYieldBoundClockSeam(t *testing.T) {
	var clock, step atomic.Int64
	clock.Store(1 << 40)
	t.Cleanup(mono.SetSeam(func() mono.Reading {
		return mono.Reading{Mono: clock.Add(step.Load())}
	}))
	w := &Worker{}
	// ask makes one ask and reports whether it yielded (the back-off had
	// nothing pending).
	ask := func() bool {
		pending := w.wsBackoff.Pending()
		w.wsPending = true
		w.yieldAfterWSBatch()
		return pending == 0
	}
	// runs returns the run of skipped asks after each yield, for n asks.
	runs := func(n int) []int {
		var out []int
		for range n {
			if ask() {
				out = append(out, 0)
			} else if len(out) > 0 {
				out[len(out)-1]++
			}
		}
		return out
	}

	step.Store(engine.WSYieldBound + 1)
	// One yield before each run of skips: 1, 2, 4, ..., engine.WSYieldCap,
	// then three more runs at the cap.
	var want []int
	for r := 1; r < engine.WSYieldCap; r *= 2 {
		want = append(want, r)
	}
	want = append(want, engine.WSYieldCap, engine.WSYieldCap, engine.WSYieldCap, engine.WSYieldCap)
	total := 0
	for _, r := range want {
		total += 1 + r
	}
	got := runs(total)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("long yields: runs of skipped asks %v, want %v", got, want)
	}
	if !w.wsBackoff.Engaged() || w.wsBackoff.Pending() != 0 {
		t.Fatalf("after the last run: engaged %v, pending %d; want engaged with nothing pending", w.wsBackoff.Engaged(), w.wsBackoff.Pending())
	}

	// The next yield measures the bound itself: short. The back-off ends.
	step.Store(engine.WSYieldBound)
	if !ask() {
		t.Fatal("the ask after a finished run skipped")
	}
	if w.wsBackoff.Engaged() {
		t.Fatal("a yield of exactly the bound left the back-off on")
	}

	// Long again: the runs start over from 1. The run pending when the queue
	// drains is skipped to its end (a skipped ask reads no clock), and the
	// yield after it, short, ends the back-off.
	step.Store(engine.WSYieldBound + 1)
	got = runs(1 + 1 + 1 + 2 + 1)
	if want := []int{1, 2, 0}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("long again: runs %v, want %v", got, want)
	}
	if p := w.wsBackoff.Pending(); p != 4 {
		t.Fatalf("after the third long yield %d asks pending, want 4", p)
	}
	step.Store(engine.WSYieldBound / 50)
	for i := range 4 {
		if ask() {
			t.Fatalf("ask %d of the pending run yielded", i)
		}
	}
	if !ask() || w.wsBackoff.Engaged() {
		t.Fatal("the short yield after the run did not end the back-off")
	}
	for i := range 1000 {
		if !ask() {
			t.Fatalf("ask %d after the release skipped", i)
		}
	}
}

// yieldUntimed is the yield path of the unbounded form (4f48d0ed): the flag,
// the hook's load and runtime.Gosched, for the benchmark to set beside the
// bounded path.
//
//go:noinline
func yieldUntimed(w *Worker) {
	w.wsPending = false
	if h := testHookWSYield.Load(); h != nil {
		(*h)(w.listenAddr)
	}
	runtime.Gosched()
}

var benchSink int64

// BenchmarkWSYieldPath sets the cost of the bound's two clock reads beside the
// yield's own, on a thread-locked goroutine as the loop is, with nothing else
// runnable (the short run queue):
//   - untimed: the unbounded yield path (yieldUntimed);
//   - bounded: yieldAfterWSBatch, its back-off reset before each call, so every
//     call yields and reads the clock twice;
//   - clockpair: the two clock reads alone (mono.Now twice);
//   - skip: an ask that the back-off skips (no Gosched, no clock read).
func BenchmarkWSYieldPath(b *testing.B) {
	b.Run("untimed", func(b *testing.B) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		w := &Worker{}
		for range b.N {
			w.wsPending = true
			yieldUntimed(w)
		}
	})
	b.Run("bounded", func(b *testing.B) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		w := &Worker{}
		for range b.N {
			w.wsBackoff = engine.WSYieldBackoff{}
			w.wsPending = true
			w.yieldAfterWSBatch()
		}
	})
	b.Run("clockpair", func(b *testing.B) {
		var s int64
		for range b.N {
			t0 := mono.Now()
			s += mono.Now() - t0
		}
		benchSink = s
	})
	b.Run("skip", func(b *testing.B) {
		w := &Worker{}
		for range b.N {
			if w.wsBackoff.Pending() == 0 {
				w.wsBackoff.Took(engine.WSYieldBound + 1)
			}
			w.wsPending = true
			w.yieldAfterWSBatch()
		}
	})
}
