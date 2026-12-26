//go:build linux

package celeris

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/adaptive"
	"github.com/goceleris/celeris/internal/engine/iouring"
	"github.com/goceleris/celeris/middleware/store"
)

// ---- from adaptive_settled_retime_bar_886_linux_test.go ----

// pinObs592 builds the observation of a promoted route (settled arm) or of an
// all-async control with `samples` post-promotion /ping samples, in which the
// probe was found stalled (100 ms outstanding) `captures` times and the
// event-loop goroutines were parked on a mutex at `parked` of those. The rig
// itself (TestAdaptiveSettledRouteRetime592/iouring/...) measures the numbers;
// the tables pin the verdict on numbers it measured. captures < 0 builds an
// observation with no stack tally at all.
func pinObs592(engine string, mode stall589Mode, samples, captures, parked int) stall589Obs {
	o := stall589Obs{
		engine: engine, mode: mode.String(), kvConns: 8,
		promotedInBound: true, promotedAfter: true, asyncPromotedConns: 8,
		samples:        samples,
		refSamples:     0, // no reference window: the epoll ratio is skipped, so only the pin assertion is under test
		kvSamples:      0, // likewise for the controls' ratio
		queuedTimeFrac: 0.5,
	}
	if captures >= 0 {
		o.stacks = &stackTally589{captures: captures, parked: parked, loops: 2 * captures} // two workers, as in every capture measured
	}
	return o
}

// noLoops592 is an observation whose stack captures found no event-loop
// goroutine at all, as if isLoopGoroutine589 no longer matched the engine.
func noLoops592(o stall589Obs) stall589Obs {
	o.stacks.loops = 0
	return o
}

// TestSettledRetimedIOUringBar592 pins the io_uring settled arm's judgement
// (celeris#886 item 1) at the level of the assertion, with no engine.
//
// The observable is the pin itself, not a latency. Every latency statistic of
// the post-promotion /ping samples was measured on the fixed tree and on the
// celeris#593 TryLock reverted, idle and under celeris#628's load (--cpus 4, 28
// busy loops, two cold-cache builds) and under twice that (--cpus 2, 56 busy
// loops, three builds): the fraction of samples over D/2 is 0.114-0.270 pinned
// against 0.000-0.158 free, the share of the window spent in them 0.506-0.903
// against 0.000-0.448, and a starved free worker is as slow as a pinned one for
// as long as the box starves it. What a free worker never does is wait on a
// mutex: in 370 stalled-probe stack captures of the fixed tree (90 arms, idle and
// under both loads) not one event-loop goroutine was parked on one, and the
// pinned worker is parked on one at 0.625-1.000 of the captures.
func TestSettledRetimedIOUringBar592(t *testing.T) {
	cases := []struct {
		name    string
		o       stall589Obs
		wantErr string // "" = the arm passes
	}{
		{"io_uring, the fixed tree, idle (no stalled probe, so no capture)", pinObs592("iouring", stall589Settled, 950, 0, 0), ""},
		{"io_uring, the fixed tree, starved (89 samples, 11 captures, none parked)", pinObs592("iouring", stall589Settled, 89, 11, 0), ""},
		{"io_uring, one stray capture on a mutex is below the floor", pinObs592("iouring", stall589Settled, 89, 11, 1), ""},
		{"io_uring, the celeris#593 TryLock reverted (33 captures, 30 parked)", pinObs592("iouring", stall589Settled, 135, 33, 30), "celeris#593"},
		{"io_uring, the celeris#593 TryLock reverted, at the floor (3 of 3)", pinObs592("iouring", stall589Settled, 100, 3, 3), "celeris#593"},
		{"io_uring, the celeris#593 TryLock reverted, at a half of the captures (10 of 20)", pinObs592("iouring", stall589Settled, 100, 20, 10), "celeris#593"},
		{"io_uring, parked at a small minority of the captures is not the pin (3 of 20)", pinObs592("iouring", stall589Settled, 100, 20, 3), ""},
		{"io_uring, the celeris#593 TryLock reverted, the lowest share of 75 arms (10 of 16)", pinObs592("iouring", stall589Settled, 71, 16, 10), "celeris#593"},
		{"io_uring, at a quarter of the captures (5 of 20)", pinObs592("iouring", stall589Settled, 100, 20, 5), "celeris#593"},
		{"io_uring, just under a quarter of the captures (4 of 20)", pinObs592("iouring", stall589Settled, 100, 20, 4), ""},
		{"io_uring, no post-promotion samples at all is not a pass", pinObs592("iouring", stall589Settled, 0, 0, 0), "samples"},
		{"io_uring, too few samples to judge is not a pass", pinObs592("iouring", stall589Settled, 5, 0, 0), "samples"},
		{"io_uring, no stack tally at all is not a pass", pinObs592("iouring", stall589Settled, 950, -1, 0), "stack"},
		{"io_uring, stacks taken but none held an event-loop goroutine is not a pass", noLoops592(pinObs592("iouring", stall589Settled, 100, 5, 0)), "event-loop goroutine"},
		{"epoll with the same stacks is judged on its ratio, not on this", pinObs592("epoll", stall589Settled, 150, 33, 30), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := assertSettledRetimed592(tc.o)
			if (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("assertSettledRetimed592 = %v, want an error containing %q (\"\" = none)", err, tc.wantErr)
			}
		})
	}
}

// TestCtlWorkerFreeIOUringBar592: the control arms (every /kv conn
// async-dispatched, so the worker must be free) apply the same observable on
// io_uring. With the celeris#593 TryLock reverted both controls passed the
// median ratio while their worker was parked on the mutex.
func TestCtlWorkerFreeIOUringBar592(t *testing.T) {
	for _, tc := range []struct {
		name    string
		o       stall589Obs
		wantErr string
	}{
		{"io_uring, the fixed tree, idle", pinObs592("iouring", stall589ExplicitAsync, 950, 0, 0), ""},
		{"io_uring, the fixed tree, starved (4 captures, none parked)", pinObs592("iouring", stall589Learning, 82, 4, 0), ""},
		{"io_uring, the celeris#593 TryLock reverted (33 captures, 28 parked)", pinObs592("iouring", stall589Learning, 158, 33, 28), "celeris#593"},
		{"io_uring, the celeris#593 TryLock reverted, async control (33 captures, 31 parked)", pinObs592("iouring", stall589ExplicitAsync, 133, 33, 31), "celeris#593"},
		{"io_uring, too few samples to judge is not a pass", pinObs592("iouring", stall589ExplicitAsync, 5, 0, 0), "samples"},
		{"io_uring, no stack tally at all is not a pass", pinObs592("iouring", stall589ExplicitAsync, 950, -1, 0), "stack"},
		{"io_uring, stacks taken but none held an event-loop goroutine is not a pass", noLoops592(pinObs592("iouring", stall589ExplicitAsync, 100, 5, 0)), "event-loop goroutine"},
		{"epoll with the same stacks is judged on its ratio", pinObs592("epoll", stall589ExplicitAsync, 150, 33, 30), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := assertCtlWorkerFree628(tc.o)
			if (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("assertCtlWorkerFree628 = %v, want an error containing %q (\"\" = none)", err, tc.wantErr)
			}
		})
	}
}

// TestClassifyLoopStack589 pins the classifier the io_uring arms' pin
// observable stands on, on the goroutine dumps it reads. Without this a rename
// of checkTimeouts, or a Go release that prints a parked mutex differently,
// would turn the assertion into one that can never fire.
func TestClassifyLoopStack589(t *testing.T) {
	// Verbatim from a run (golang:1.27.1, linux/arm64; camp/logs/m-quiet.log and
	// fixed-c628x-stack.log): the first goroutine found parked on a mutex with the
	// celeris#593 TryLock reverted, and the first one found in the kernel wait.
	const pinned = `goroutine 77 [sync.Mutex.Lock, locked to thread]:
internal/sync.runtime_SemacquireMutex(0x76401763daa8?, 0x54?, 0x1aa?)
	/usr/local/go/src/runtime/sema.go:95 +0x28
internal/sync.(*Mutex).lockSlow(0x764017dce178)
	/usr/local/go/src/internal/sync/mutex.go:149 +0x174
internal/sync.(*Mutex).Lock(...)
	/usr/local/go/src/internal/sync/mutex.go:70
sync.(*Mutex).Lock(...)
	/usr/local/go/src/sync/mutex.go:46
github.com/goceleris/celeris/internal/engine/iouring.snapshotH1Deadlines(0x764017dd8b08)
	/src/internal/engine/iouring/worker.go:6852 +0x90
github.com/goceleris/celeris/internal/engine/iouring.(*Worker).checkTimeouts(0x7640175f2608)
	/src/internal/engine/iouring/worker.go:6999 +0x3a4
github.com/goceleris/celeris/internal/engine/iouring.(*Worker).run(0x7640175f2608, {0xdd3928, 0x764017628870})
	/src/internal/engine/iouring/worker.go:1756 +0x1688
github.com/goceleris/celeris/internal/engine/iouring.(*Engine).runWatched(0x0?, {0xdd3928?, 0x764017628870?}, 0x0?)
	/src/internal/engine/iouring/worker_exit_848_linux.go:55 +0x58
github.com/goceleris/celeris/internal/engine/iouring.(*Engine).Listen.func2()
	/src/internal/engine/iouring/engine.go:421 +0x4c
created by github.com/goceleris/celeris/internal/engine/iouring.(*Engine).Listen in goroutine 73
	/src/internal/engine/iouring/engine.go:419 +0x820`
	const idle = `goroutine 34 [syscall, locked to thread]:
syscall.Syscall6(0x1aa, 0x7, 0x0, 0x1, 0x9, 0x36a96019b28, 0x18)
	/usr/local/go/src/syscall/syscall_linux.go:96 +0x2c
github.com/goceleris/celeris/internal/engine/iouring.(*Ring).SubmitAndWaitTimeout(0x36a960165a0, 0xffff61ef6230?)
	/src/internal/engine/iouring/ring.go:358 +0x94
github.com/goceleris/celeris/internal/engine/iouring.(*Worker).run(0x36a96012008, {0xdd1500, 0x36a95f24050})
	/src/internal/engine/iouring/worker.go:1498 +0xdc8
github.com/goceleris/celeris/internal/engine/iouring.(*Engine).runWatched(0x0?, {0xdd1500?, 0x36a95f24050?}, 0x0?)
	/src/internal/engine/iouring/worker_exit_848_linux.go:55 +0x58
github.com/goceleris/celeris/internal/engine/iouring.(*Engine).Listen.func2()
	/src/internal/engine/iouring/engine.go:421 +0x4c
created by github.com/goceleris/celeris/internal/engine/iouring.(*Engine).Listen in goroutine 9
	/src/internal/engine/iouring/engine.go:419 +0x820`
	for _, g := range []string{pinned, idle} {
		if !isLoopGoroutine589(g) {
			t.Fatalf("isLoopGoroutine589 does not recognise an io_uring worker goroutine:\n%s", g)
		}
	}
	if isLoopGoroutine589("goroutine 7 [sleep]:\ntime.Sleep(0x1)\n\t/usr/local/go/src/runtime/time.go:368 +0x150\ngithub.com/goceleris/celeris.(*gatedKV).Set(0x1)") {
		t.Fatal("isLoopGoroutine589 recognises a handler goroutine as an event loop")
	}
	for _, tc := range []struct {
		name, stack, want string
		parked            bool
	}{
		{"parked in checkTimeouts on detachMu", pinned, "checkTimeouts_detachMu_Lock", true},
		{"idle in the kernel wait", idle, "kernel_wait", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyLoopStack589(tc.stack)
			if got != tc.want || mutexParked589(got) != tc.parked {
				t.Fatalf("classifyLoopStack589 = %q (parked %v), want %q (parked %v)", got, mutexParked589(got), tc.want, tc.parked)
			}
		})
	}
}

// TestClassifyLoopStackReadsEveryMutexWait589 (celeris#886 item 27): the
// classifier counted only a sync.(*Mutex).Lock frame. A worker parked on an
// RWMutex, or one whose Lock frame is not in the dump but whose header carries
// the wait reason, is as parked as the verbatim celeris#593 one. The stacks are
// synthetic, built on the shape of that verbatim dump.
func TestClassifyLoopStackReadsEveryMutexWait589(t *testing.T) {
	loop := func(header, frames string) string {
		return header + "\n" + frames +
			"github.com/goceleris/celeris/internal/engine/epoll.(*Loop).run(0xc000123456, {0xdd3928, 0xc000628870})\n" +
			"\t/src/internal/engine/epoll/loop.go:100 +0x1688"
	}
	for _, tc := range []struct {
		name, stack, want string
	}{
		{"Mutex frame", loop("goroutine 7 [sync.Mutex.Lock]:", "sync.(*Mutex).Lock(...)\n\t/usr/local/go/src/sync/mutex.go:46\n"), "other_Mutex_Lock"},
		{"RWMutex write lock frame", loop("goroutine 7 [sync.RWMutex.Lock]:", "sync.(*RWMutex).Lock(0xc0001)\n\t/usr/local/go/src/sync/rwmutex.go:150 +0x40\n"), "other_Mutex_Lock"},
		{"RWMutex read lock frame", loop("goroutine 7 [sync.RWMutex.RLock]:", "sync.(*RWMutex).RLock(...)\n\t/usr/local/go/src/sync/rwmutex.go:70\n"), "other_Mutex_Lock"},
		{"wait reason in the header only", loop("goroutine 7 [sync.RWMutex.RLock, locked to thread]:", ""), "other_Mutex_Lock"},
		{"Mutex wait reason in the header only", loop("goroutine 7 [sync.Mutex.Lock, 3 minutes]:", ""), "other_Mutex_Lock"},
		{"checkTimeouts on an RWMutex", loop("goroutine 7 [sync.RWMutex.RLock]:", "sync.(*RWMutex).RLock(...)\ngithub.com/goceleris/celeris/internal/engine/epoll.(*Loop).checkTimeouts(0xc0001)\n"), "checkTimeouts_detachMu_Lock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !isLoopGoroutine589(tc.stack) {
				t.Fatalf("the synthetic stack is not an event loop to isLoopGoroutine589:\n%s", tc.stack)
			}
			got := classifyLoopStack589(tc.stack)
			if got != tc.want || !mutexParked589(got) {
				t.Errorf("classifyLoopStack589 = %q (parked %v), want %q (parked)", got, mutexParked589(got), tc.want)
			}
		})
	}
	running := loop("goroutine 7 [running]:", "")
	if got := classifyLoopStack589(running); mutexParked589(got) {
		t.Errorf("a running loop is classified %q, parked", got)
	}
}

// TestFullStackIsNotCutAtItsFirstBuffer589: capture used one fixed 1 MiB buffer
// and read what fitted. A process with enough goroutines to overflow it lost
// the tail of the dump. Park enough goroutines to need more than 1 MiB, and
// require every one of them in the dump.
func TestFullStackIsNotCutAtItsFirstBuffer589(t *testing.T) {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	const n = 20000
	for range n {
		wg.Add(1)
		go func() { defer wg.Done(); <-stop }()
	}
	defer func() { close(stop); wg.Wait() }()

	before := runtime.NumGoroutine()
	dump := fullStack589()
	after := runtime.NumGoroutine()
	if len(dump) <= 1<<20 {
		t.Fatalf("%d parked goroutines produced a %d byte dump, not over the 1 MiB first buffer: the test does not reach the growth", n, len(dump))
	}
	headers := strings.Count(string(dump), "\ngoroutine ") + 1
	// The lower bound is what the test is for. The upper one only says the
	// dump is a dump of this process, and goroutines left by an earlier test
	// can exit while it is taken, so it is read on both sides of the dump.
	if hi := max(before, after) + 50; headers < n || headers > hi {
		t.Errorf("the dump holds %d goroutines, want at least the %d parked ones and at most %d (%d before the dump, %d after)",
			headers, n, hi, before, after)
	}
}

// ---- from adaptive_settled_retime_linux_test.go ----

// stackDumped589 guards the one-shot full-stack dump of the CELERIS_589_STACK
// diagnostic; the per-stall tally (stackTally589) runs on every stalled sample.
var stackDumped589 atomic.Bool

// parkedDumped589 guards the one-shot full dump of the first event-loop
// goroutine found parked on a mutex: the verbatim stack TestClassifyLoopStack589
// is written from, and the evidence that the pin was the celeris#593 one.
var parkedDumped589 atomic.Bool

// stackTally589 classifies every engine event-loop goroutine at the moment a
// /ping sample has been outstanding for 100 ms, so the site that pins the
// worker is COUNTED across the window rather than named once. The io_uring
// worker is the goroutine running (*Worker).run; the epoll one (*Loop).run.
type stackTally589 struct {
	captures int            // stalled samples at which a stack was taken
	parked   int            // captures at which an event-loop goroutine was parked on a mutex (mutexParked589)
	loops    int            // event-loop goroutines seen across captures
	where    map[string]int // event-loop goroutine → blocking site
}

// mutexParked589 reports whether a classifyLoopStack589 class is an event-loop
// goroutine parked on a mutex. An engine worker is never supposed to wait for
// one while a /ping sits unanswered: the celeris#593 shape is exactly that,
// checkTimeouts blocked on a detachMu held across a slow async handler.
func mutexParked589(class string) bool {
	return class == "checkTimeouts_detachMu_Lock" || class == "other_Mutex_Lock"
}

// parkedOnMutex589 reports whether a goroutine dump is a goroutine waiting for
// a sync mutex: a frame in a Lock/RLock of sync.Mutex or sync.RWMutex, or the
// wait reason in the goroutine header ("[sync.Mutex.Lock", "[sync.RWMutex.Lock",
// "[sync.RWMutex.RLock"), which survives the inlining that can hide the Lock
// frame (celeris#886 item 27).
func parkedOnMutex589(g string) bool {
	for _, m := range [...]string{
		"sync.(*Mutex).Lock", "sync.(*RWMutex).Lock", "sync.(*RWMutex).RLock",
		"[sync.Mutex.Lock", "[sync.RWMutex.Lock", "[sync.RWMutex.RLock",
	} {
		if strings.Contains(g, m) {
			return true
		}
	}
	return false
}

func classifyLoopStack589(g string) string {
	switch {
	case strings.Contains(g, "checkTimeouts") && parkedOnMutex589(g):
		return "checkTimeouts_detachMu_Lock"
	case parkedOnMutex589(g):
		return "other_Mutex_Lock"
	case strings.Contains(g, "SubmitAndWait") || strings.Contains(g, "EpollWait"):
		return "kernel_wait" // io_uring_enter / epoll_wait: the loop is idle, not pinned
	case strings.Contains(g, "ProcessH1") || strings.Contains(g, "HandleStream"):
		return "inline_handler"
	}
	// Fallback: the first celeris frame's function name (package.Recv.Method).
	for _, ln := range strings.Split(g, "\n")[1:] {
		ln = strings.TrimSpace(ln)
		if !strings.HasPrefix(ln, "github.com/goceleris/celeris") {
			continue
		}
		if i := strings.Index(ln, "(0x"); i > 0 {
			return ln[:i]
		}
		if i := strings.Index(ln, "({"); i > 0 {
			return ln[:i]
		}
		return strings.TrimSuffix(ln, "()")
	}
	return "unclassified"
}

// isLoopGoroutine589 reports whether a goroutine's stack is an engine event
// loop: the io_uring worker runs (*Worker).run, the epoll one (*Loop).run.
func isLoopGoroutine589(g string) bool {
	return strings.Contains(g, "internal/engine/iouring.(*Worker).run(") || strings.Contains(g, "internal/engine/epoll.(*Loop).run(")
}

// fullStack589 is the stack of every goroutine. runtime.Stack truncates
// silently when the buffer is full, and a dump cut short could lose the stack of
// the pinned worker and read as not parked, so the buffer grows until the dump
// fits (celeris#886 item 27).
func fullStack589() []byte {
	buf := make([]byte, 1<<20)
	for {
		if n := runtime.Stack(buf, true); n < len(buf) {
			return buf[:n]
		}
		buf = make([]byte, 2*len(buf))
	}
}

func (st *stackTally589) capture(t *testing.T) {
	t.Helper()
	dump := fullStack589()
	st.captures++
	parkedHere := false
	for _, g := range strings.Split(string(dump), "\n\n") {
		if !isLoopGoroutine589(g) {
			continue
		}
		st.loops++
		if st.where == nil {
			st.where = map[string]int{}
		}
		class := classifyLoopStack589(g)
		st.where[class]++
		parkedHere = parkedHere || mutexParked589(class)
		if mutexParked589(class) && parkedDumped589.CompareAndSwap(false, true) {
			t.Logf("STACK589 first event-loop goroutine parked on a mutex (%s):\n%s", class, g)
		}
		if os.Getenv("CELERIS_589_STACK") != "" && stackDumped589.CompareAndSwap(false, true) {
			t.Logf("STACK589 first stalled sample, event-loop goroutine:\n%s", g)
		}
	}
	if parkedHere {
		st.parked++
	}
}

// stackCaptures and stackParked are the number of stalled /ping samples at
// which the event-loop goroutines were looked at, and the number of those at
// which one of them was parked on a mutex (0 when no stack was taken).
func (o stall589Obs) stackCaptures() int {
	if o.stacks == nil {
		return 0
	}
	return o.stacks.captures
}

func (o stall589Obs) stackParked() int {
	if o.stacks == nil {
		return 0
	}
	return o.stacks.parked
}

func (st *stackTally589) String() string {
	keys := make([]string, 0, len(st.where))
	for k := range st.where {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, st.where[k]))
	}
	return fmt.Sprintf("captures=%d loop_goroutines=%d %s", st.captures, st.loops, strings.Join(parts, " "))
}

// envInt589 reads a positive integer diagnostic override or returns def.
func envInt589(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// Regression rig for celeris#592 (the fix) — measurement rig for celeris#589
// (celeris#493 fix-plan item (4)), with the `settled` subtest INVERTED.
//
// Defect that was measured (celeris#589, 20 runs per engine on celeris ededb6c): an adaptive route (inherited AsyncHandlers=true, no
// explicit .Async()) that SETTLED as fast (adaptiveSettleStreak consecutive
// sub-300µs inline runs) is never re-timed — handler.go only times a route
// while router.adaptiveLearning() is true, and the only statement that removes
// a route from `settled` is an explicit .Async()/.Sync() at registration. So a
// store-backed handler that later turns slow keeps running inline on the
// engine worker thread for every request, and an unrelated fast request on the
// same worker (/ping) queues behind the blocked store call.
//
// The fix (celeris#592) makes settling non-terminal: a background re-opener
// clears the settled set every adaptiveSettleTTL, so the route is re-timed, the
// re-timed run is ~D (far over adaptiveBlockingThreshold) and it promotes. The
// `settled` subtest therefore asserts the INVERSE of the #589 claim:
//
//   - STATE (both engines): isPromoted("/kv") is true and
//     EngineMetrics.AsyncPromotedConns >= 1, reached within stall592PromoteBound
//     of the store turning slow;
//   - LATENCY (epoll only), celeris#622: the /ping median over the window AFTER
//     promotion is at least stall592MinSpeedup times lower than the median the
//     SAME sampler measured over the window BEFORE it, while the route was
//     still settled and inline. It is a ratio between two measurements of the
//     same run on the same box, not a number of milliseconds picked for a
//     particular one.
//
// io_uring is not judged on the epoll ratio (celeris#886 item 1): when this
// rig was written even the fully async control pinned the io_uring worker
// ~30 % of the samples through the celeris#593 timeout sweep (see the note
// below), a separate defect with its own fix, PR #604. The settled arm used to
// PRINT that and assert only state, so with the celeris#593 TryLock put back to
// a blocking Lock the io_uring half still passed (10/10). It is judged on the
// worker itself, not on a latency: ioUringPin592 fails when, while the /ping
// probe sat unanswered for 100 ms, an event-loop goroutine was parked on a
// mutex at a quarter or more of the stack captures. That holds in the settled arm
// and in both controls (assertCtlWorkerFree628: with the TryLock reverted they
// passed the ratio too). No latency statistic of the probe can do this job, and
// the const block below records the measurements that say so.
//
// The observable follows the two binding adversarial-review corrections on the
// issue: the PRIMARY assertion is the dispatch STATE after the route has turned
// slow (settled.Load, isPromoted, EngineMetrics.AsyncPromotedConns); the
// latency observable is taken over a window that starts only after every /kv
// connection has completed one slow run (so the unavoidable first post-hoc
// inline run per worker is excluded) and, in the settled mode, only after the
// route has been promoted, and the promotion TTL is pinned out of the picture
// with the existing nowNano test hook (frozen clock) so the promotion made
// during the run cannot expire. The re-opener runs off a real time.Ticker, so
// the frozen clock does not stall it. The interval between those two points —
// every /kv conn slow, route not yet promoted — is not dead time: it is
// sampled too, and it is the pinned-world reference the post-promotion window
// is divided by (celeris#622).
//
// Negative controls (the same rig, the same blocked Set):
//   - explicit .Async() on /kv (item (4)'s "store-backed middleware blocking by
//     default" flavour): the route is never adaptive, every /kv conn is handed
//     to the dispatch goroutine, the worker stays free;
//   - /kv still LEARNING (warmed with fewer than adaptiveSettleStreak runs): the
//     first slow inline run promotes the route immediately, later runs go async.
//     The learning state is ESTABLISHED, not hoped for (celeris#620 fault 2).
//
// Both controls' latency observable is RELATIVE too (celeris#628). They used
// to end on the same absolute 5 ms bar celeris#622 took off the settled arm —
// and it failed them 3 runs in 20 on a loaded box, at 8.56 ms and 5.43 ms,
// after their state assertions had already proven the worker free. They now
// divide what a blocked Set costs a client in the same window (the /kv
// hammer's own median) by the /ping median: assertCtlWorkerFree628.
//
// Every warm-up here runs against a FAST store, so a promotion during warm-up
// is runner jitter, never a property of the tree under test: handler.go calls
// promoteRouteImmediate on a SINGLE inline run over adaptiveBlockingThreshold,
// so one jittery request is enough, and because this rig freezes the promotion
// clock the TTL that would normally undo it never fires. That cost the
// learning control its precondition on run 34863046623 (`precondition: /kv
// must still be learning after 100 runs (settled=false promoted=true)`) before
// the control had tested anything, and it is worse in the settled arm, where
// the same promotion also clears the fast streak and takes the route off the
// timed path — the route can then never settle, and the warm loop burns its
// whole 20000-request bound before failing the same way.
//
// So both adaptive warm loops drive any such promotion back out through the
// engine's own de-promotion transition (depromote589, the body of isPromoted's
// expiry branch) and count it on the result line as warm_depromotions. The
// preconditions are still asserted afterwards — reaching one now means the
// de-promotion itself did not take, which is a real defect — and neither
// control's claims change: promoted after the flip, every /kv conn
// async-dispatched, a sub-5 ms /ping median, the #589 signature absent. They
// still have to invert.
//
// The #589 claim assertion (assertSettledStall589 — the DEFECT's signature)
// must now FAIL on all three modes, and the fixed-behaviour assertion
// (assertSettledRetimed592) must PASS on the settled rig; the two controls are
// unchanged from the measurement branch and still assert their inverse state.
// A test that passes on both trees proves nothing, so both directions are
// asserted explicitly: on origin/main the settled subtest FAILS because the
// route is never promoted.
//
// Latency observable per engine (measured while building this rig): on epoll
// the controls fully invert (0 of ~940 /ping samples above 5 ms). On io_uring
// they invert in the MEDIAN (sub-ms vs ≥ D) but NOT in the stalled fraction:
// the worker still blocks for ≈ D − 30 ms of every D cycle even though every
// /kv conn is on a dispatch goroutine. A goroutine stack captured mid-stall
// (CELERIS_589_STACK=1) shows both workers in sync.Mutex.Lock inside
// Worker.checkTimeouts (internal/engine/iouring/worker.go:4186, the celeris#548
// h1State snapshot under detachMu) while runAsyncHandler holds cs.detachMu
// across the whole ProcessH1 (worker.go:3307→3460). The epoll sweep takes no
// lock. That is a distinct io_uring defect — an async-dispatched HTTP/1 conn
// with a slow handler pins the worker in the timeout sweep — not the item (4)
// dispatch policy, so the controls assert the median and report the fraction,
// and log an ANOMALY589 line whenever a control's fraction exceeds 5 %.
//
// That paragraph is now HISTORY, and the two fixes compose. celeris#593 is
// fixed on main by PR #604 (checkTimeouts/handleHeaderTimer TryLock the
// h1State snapshot instead of blocking on detachMu), and re-measured on this
// rebased tree — 10 runs per engine, golang:1.27, --cpus 4,
// seccomp=unconfined, --ulimit memlock=128 MiB — every one of the 60 subtests
// passes with stalled_frac 0.000: io_uring settled 0/874-960 samples over 5 ms
// in 10/10 (ping_max 0.30-2.49 ms, previously ~0.30 of the window), epoll
// settled 0.000 in 10/10, and both controls 0.000 on both engines. The route
// promotes in 5415-5422 ms of the 8 s bound with AsyncPromotedConns=8 every
// run, and claim589_assert reports the #589 defect signature as absent in all
// 60. No ANOMALY589 line was emitted and no data race was reported.
//
// Portability: the io_uring half of the matrix needs stall589Workers real
// workers, and io_uring locks ~12 MiB per worker against RLIMIT_MEMLOCK, so on
// a memlock-capped host (a GitHub Actions runner is 8 MiB = one worker) it
// SKIPS via skipIfMemlockCaps589 instead of failing; the epoll half always
// runs. Without that pre-flight the capped runner does not merely under-fill
// the engine, it fails the readiness wait below (which holds out for the whole
// worker set) — the shape that failed CI on PR #603 (`server did not become
// ready (... Workers:1 ...), want 2 workers`, memlock_cur_bytes=8388608).
// Measured under the CI command line (`go test -race -count=1 -timeout=300s`)
// in golang:1.27, --cpus 4, seccomp=unconfined: with `--ulimit
// memlock=8388608` the three io_uring subtests SKIP with the memlock reason,
// epoll runs 3/3 and the package is ok; with 128 MiB all six run at workers=2.
//
// Diagnostics (env, test-only): CELERIS_589_STACK=1 tallies the event-loop
// goroutines' blocking site 100 ms into every stalled /ping (STACKTALLY589);
// CELERIS_589_DUMP=1 logs the /ping latency series; CELERIS_589_FRESH=1 samples
// on a fresh conn per request; CELERIS_589_DELAY_MS, CELERIS_589_WORKERS and
// CELERIS_589_KVCONNS override D, the worker count and the slow-conn count
// (KVCONNS=1 with 2 workers makes the stall bimodal across runs if — and only
// if — it is local to the worker that owns the sleeping async conn).
const (
	stall589Delay    = 300 * time.Millisecond // D: injected per-call Set latency (CELERIS_589_DELAY_MS overrides)
	stall589Workers  = 2                      // CELERIS_589_WORKERS overrides (diagnostic)
	stall589KVConnsX = 4                      // C = 4×Workers /kv conns; placement is the kernel's reuseport hash, so the probe's worker holds none in ~2^-8 of runs, which the settled arm CHECKS (celeris#790, refUnpinned790); CELERIS_589_KVCONNS overrides
	stall589Window   = 10 * time.Second
	stall589Spacing  = 10 * time.Millisecond
	stall589StallBar = 5 * time.Millisecond
	stall589WarmMax  = 20000 // bound on the warm-up loop (settle needs 256 CONSECUTIVE fast runs)
	stall589LearnReq = 100   // learning control: warm with fewer than adaptiveSettleStreak runs (jitter promotions are undone, see depromote589)

	// stall592PromoteBound is the design's detection bound for celeris#592,
	// measured from the store turning slow: adaptiveSettleTTL (5 s — the
	// re-opener's period, so worst case the gate flips just after a tick) plus
	// the re-timed run itself and the slow run already in flight (2xD) plus
	// 2 s of scheduling slack. Spelled as a literal, NOT as adaptiveSettleTTL,
	// so this exact file also compiles on origin/main for the negative control.
	stall592PromoteBound = 8 * time.Second

	// The settled arm's latency observable, celeris#622. It used to be "fewer
	// than 5 % of the post-promotion /ping samples exceed 5 ms", and 5 ms of
	// wall clock on a shared runner is a measurement of the runner: under
	// eight spinners plus a cold-cache build loop that arm failed 7 runs in 20
	// (stalled fraction 0.053-0.083) while passing 5/5 on the same tree idle,
	// and negctrl_async — where every /kv conn is async-dispatched from its
	// first request, so the worker is provably free — reached 0.094 on the same
	// box. A bar a provably-free worker exceeds is not measuring the engine.
	//
	// stall592MinSpeedup replaces it with a RATIO taken inside the run:
	// the post-promotion /ping median against the SAME RUN's pre-promotion
	// median, sampled by the same client loop, on the same box, seconds
	// earlier, against the same blocked store, while the route was still
	// settled and therefore still inline on the worker. That is the
	// "still-settled vs re-timed" comparison the arm is really claiming, and a
	// loaded runner inflates numerator and denominator together. Measured: the
	// ratio is 1.0 with the celeris#592 re-opener disabled, and 105x-13,027x
	// across 40 runs of the fixed tree under 14 spinners plus two cold-cache
	// build loops at GOMAXPROCS 4 (load average up to 41.9) — the 105x being
	// the single worst-starved run of the 40. 5x sits 21x clear of that worst
	// case and 5x clear of the defect. Paired against the old bar on the same
	// box, alternating binaries run by run: 14 of 20 loaded runs failed the
	// 5 ms bar, 0 of 20 failed this one, and on the last 20 runs of the final
	// tree the old bar — recomputed from the very same samples, which is why
	// stalled_frac is still on the result line — would have failed 18.
	//
	// A fraction-of-samples-over-a-bar assertion was tried in place of the old
	// one and REJECTED on measurement, which is why only the ratio is
	// asserted. Even with the bar derived from the rig's own injected delay
	// (stall589Delay/2 = 150 ms, far above any plausible scheduling blip),
	// that worst-starved run put 16 of its 110 samples over it — a queued
	// fraction of 0.145 on a worker the same run proves was NOT pinned, since
	// its median /ping was 18.95 ms against the pinned window's 1,994 ms. A
	// fraction bar is a tail statistic, and on a starved runner the tail is
	// the runner's. The fraction is still COMPUTED and printed (queued_frac,
	// with a QUEUED592 line above stall592QueuedNotice) because it is the
	// number to read when the ratio ever does fail; it just does not decide.
	//
	// stall592MinRefSamples is the reference-window floor. Promotion normally
	// lands ~5.4 s after the flip (one adaptiveSettleTTL) and a pinned /ping
	// costs ~0.6-2.1 s — it waits out the in-flight Set plus the other /kv
	// conns the worker serves inline before it — so the pinned window measures
	// a handful of samples, not hundreds (2-13 over those 40 runs). That is
	// enough: each one is a MAGNITUDE (~D or several D) rather than a point in
	// a tight distribution, and the median of an even count takes the upper
	// middle, so a final sample that straddles the promotion instant cannot
	// drag the reference down. Below the floor (a re-open tick landing just
	// after the flip can promote in a few hundred ms) there is no pinned
	// median to divide by: the ratio is skipped, ref_samples on the result
	// line says so, and the STATE assertions — which are the primary evidence
	// for celeris#592 and are unaffected by load — carry the arm.
	stall592MinSpeedup    = 5.0
	stall592QueuedNotice  = 0.05
	stall592MinRefSamples = 2

	// The io_uring arms' judgement (celeris#886 item 1, from celeris#739 item
	// 2) is a statement about the worker, not about the probe's latency:
	// ioUringPin592. It replaced a bar on the fraction of post-promotion /ping
	// samples over D/2 (0.20, provisional), which a review of this change
	// showed cannot separate the two worlds, and it is worth saying why, because
	// every latency statistic fails the same way.
	//
	// Measured (arm64, golang:1.27, memlock unlimited, lanes-20261009/ADTST/
	// camp/campaign*.sh, the whole latency series of every run kept in
	// camp/logs and read by camp/analyse.py), the fixed tree against the
	// celeris#593 TryLock reverted to a blocking Lock, 8-24 arms each:
	//
	//	load                              fixed: queued_frac / time share   pinned: queued_frac / time share
	//	idle                              0.000 / 0.000                     0.315-0.343 / 0.893-0.903
	//	celeris#628's (--cpus 4, 28       0.000-0.011 / 0.000-0.114         0.114-0.270 / 0.506-0.850
	//	busy loops, 2 cold builds)
	//	twice that (--cpus 2, 56 busy     0.008-0.158 / 0.061-0.448         0.098-0.353 / 0.301-0.812
	//	loops, 3 cold builds)
	//
	// queued_frac is the sample fraction over D/2 (the old bar's statistic);
	// the time share is the sum of those samples' latencies over the window,
	// which does not under-read a pin the way the sample fraction does (the
	// sampler is a closed loop, so a probe stuck behind a Set takes fewer
	// samples). Neither separates once the box is starved: a free worker's
	// samples reach 0.158 of the count and 0.448 of the window, above the
	// lowest pinned runs under that load (0.098 and 0.301), and an epoll free worker under the
	// same load reaches a time share of 0.514 (celeris#622's 0.145 sample
	// fraction on epoll was not an outlier of one engine). The time spent in
	// samples over 5 ms is worse: 0.42-0.86 of the window on the free fixed tree
	// under the harsh load, against 0.84-0.92 pinned.
	//
	// What does separate them is where the worker is. A starved free worker is
	// runnable or in the kernel wait; a pinned one is parked on the mutex that
	// checkTimeouts blocks on. The probe takes the event-loop goroutines'
	// stacks 100 ms into any unanswered /ping (stackTally589). Over 90 arms of
	// the fixed tree (idle, celeris#628's load, twice that, and -race at
	// celeris#628's load) those were 370 captures, and not one event-loop
	// goroutine was parked on a mutex at any of them. Over 75 arms of the tree
	// with the celeris#593 TryLock reverted the same load shapes found one
	// parked at 0.625 (10 of 16, the lowest) to 1.000 of the captures of every
	// arm, 8 or more parked captures each. So the arm fails at
	// stall592PinMinCaptures parked captures that are at least
	// stall592PinMinShare of all captures: 3 and a quarter sit far from 0 on the
	// one side and 8 and 0.625 on the other. The classifier is pinned on a
	// verbatim goroutine dump (TestClassifyLoopStack589).
	//
	// stall592MinPingSamples: a window with fewer samples than this cannot be
	// judged and fails (the fixed tree took 58-933 samples, the pinned one
	// 55-135): a probe that completed so few requests was waiting on the worker.
	stall592MinPingSamples = 20
	stall592PinMinCaptures = 3
	stall592PinMinShare    = 0.25

	// The CONTROL arms' latency observable, celeris#628. Both controls used
	// to end with `o.pingMed >= stall589StallBar` — the same absolute 5 ms of
	// wall clock celeris#622 removed from the settled arm, one level down.
	// Measured over 20 runs of this rig in CI's exact shape on a loaded box
	// (load average ~30), 3 failed and the two captured were this line:
	// io_uring negctrl_async at a /ping median of 8.56 ms and
	// negctrl_learning at 5.43 ms. Both arms had already proven the state
	// they exist to prove — route not adaptive/settled (or still learning),
	// every /kv conn async-dispatched — so the failures said nothing about
	// dispatch policy and everything about the runner. GitHub's hosted CI
	// skips the io_uring arms, so the bar never reddened a pull request; it
	// waits for the cluster.
	//
	// What a control claims is that the expected DIFFERENCE does not appear:
	// /ping did not queue behind a blocked Set. So it is now judged as a
	// comparison taken inside the run. The rig already has the pinned
	// magnitude to divide by — what a blocked Set costs a client on THIS box
	// under THIS load, measured by the /kv hammer over the very same window
	// the /ping samples come from, by the same kind of keep-alive client
	// against the same store. A worker that never waits for a Set answers
	// /ping in a small fraction of one; a pinned one answers it in about one
	// (the settled arm's pinned window measured 0.29-2.10 s of /ping against
	// a 300 ms D, because each worker serves its /kv conns serially before
	// the probe). stall592MinCtlSpeedup = 5 therefore says "/ping cost at
	// most a fifth of one blocked Set, so it cannot have waited for one",
	// and a loaded runner inflates both medians together.
	//
	// Measured, golang:1.27, --cpus 4, --ulimit memlock=128M, 28 spinners
	// plus two cold-cache `go build -a` loops in the same cgroup, load
	// average 1.3-39.7, 20 paired runs of CI's own command line alternating
	// this binary with main's: 80 control arms, ratio 161.1x-1981.3x, none
	// within an order of magnitude of the 5x bar. The same 80 arms put the
	// old bar's worst case at 1.87 ms against its 5 ms — 2.7x from failing,
	// where the ratio's worst case is 32.2x from failing. With async
	// dispatch disabled (the difference the control exists to exclude made
	// to appear) it collapses to 1.0-1.7x and all four arms fail.
	//
	// The legacy 5 ms median stays on the RESULT592 line (ping_med_ms) and
	// gets a CTL628 notice line, unasserted, so the historical series and
	// the old signal survive the change.
	//
	// stall592MinCtlRefSamples is the floor on the /kv window: below it there
	// is no measured cost-of-a-Set to divide by and the ratio is skipped, the
	// state assertions carrying the arm. Eight conns at ~D each over a 10 s
	// window normally give a few hundred.
	stall592MinCtlSpeedup    = 5.0
	stall592MinCtlRefSamples = 4
)

// gatedKV wraps a store.KV whose Set is fast until the gate flips and then
// sleeps stall589Delay on every call — the #493 shape ("the store got slow
// after the route settled"). slowCalls counts COMPLETED slow calls, so waiting
// for slowCalls ≥ C guarantees every /kv conn's first slow run has returned.
type gatedKV struct {
	store.KV
	slow      atomic.Bool
	delay     time.Duration
	slowCalls atomic.Int64
}

func (g *gatedKV) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if g.slow.Load() {
		time.Sleep(g.delay)
		g.slowCalls.Add(1)
	}
	return g.KV.Set(ctx, key, value, ttl)
}

// kvSample589 is one completed /kv request: how long it took and when it
// finished. The instant is what lets the control's reference median be taken
// over exactly the /ping window rather than over the whole hammer run
// (celeris#628).
type kvSample589 struct {
	done time.Time
	lat  time.Duration
}

type stall589Mode int

const (
	stall589Settled       stall589Mode = iota // the claim: /kv settled before the store turns slow
	stall589ExplicitAsync                     // control M1-a: /kv registered .Async()
	stall589Learning                          // control M1-b: /kv warmed <256 runs, still learning
)

func (m stall589Mode) String() string {
	switch m {
	case stall589Settled:
		return "settled"
	case stall589ExplicitAsync:
		return "negctrl_async"
	case stall589Learning:
		return "negctrl_learning"
	}
	return "?"
}

// stall589Obs is one run's observation set. Every field is final before the
// assertion reads it (the hammer goroutines are joined and the state is read
// after the window closes).
type stall589Obs struct {
	engine, mode       string
	workers            int
	kvConns            int
	gomaxprocs         int
	warmReqs           int
	depromotions       int  // learning control: jitter promotions undone during warm-up (celeris#620)
	settledBefore      bool // after warm-up, before the gate flips
	promotedBefore     bool
	adaptive           bool // router.adaptiveRoutes["/kv"]
	settledAfter       bool // after the slow window
	promotedAfter      bool
	asyncPromotedConns uint64
	slowCalls          int64
	kvReqs             int64
	settledAtFlip      bool          // settled at the instant the store turned slow
	promoteLatency     time.Duration // gate flip → isPromoted observed true
	promotedInBound    bool          // promotion seen within stall592PromoteBound
	preSample          time.Duration // gate flip → sampling start
	window             time.Duration
	samples            int
	stalled            int // /ping samples > stall589StallBar (REPORTED; see queued for the assertion)
	stalledFrac        float64
	stalledTime        time.Duration // sum of stalled sample latencies
	pingMin, pingMed   time.Duration
	pingMax            time.Duration

	// The pinned-world reference (settled mode only, celeris#622): the same
	// /ping sampler, running from the moment every /kv conn has completed one
	// slow call until the route is promoted — i.e. while the settled route is
	// still inline on the worker. It is the denominator the post-promotion
	// window is judged against, so both numbers carry the same runner.
	refSamples int
	refPingMed time.Duration
	refPingMax time.Duration
	refStalled int // reference samples > stall589StallBar (reported)
	refWindow  time.Duration
	speedup    float64       // refPingMed / pingMed; 0 when there is no reference
	queuedBar  time.Duration // "this /ping waited for a blocked Set" bar (stall589Delay/2)
	queued     int           // post-promotion samples > queuedBar
	queuedFrac float64
	queuedTime time.Duration // sum of the latencies of the post-promotion samples over queuedBar (REPORTED)
	// queuedTimeFrac is queuedTime / window, the share of the wall-clock window
	// spent waiting in samples over queuedBar (REPORTED, celeris#886 item 1:
	// under a starved box it overlaps the pinned worker's, so it decides nothing).
	queuedTimeFrac float64
	refQueued      int // reference samples > queuedBar (the pinned world's own rate, reported)
	refQueuedFr    float64

	// The controls' in-run reference (celeris#628): what one blocked Set
	// costs a keep-alive client on this box under this load, measured by the
	// /kv hammer over the SAME window the /ping samples were taken in. Only
	// requests that COMPLETED inside the window are counted, so the two
	// medians carry the same runner. ctlSpeedup is kvMed/pingMed — a free
	// worker answers /ping in a small fraction of a blocked Set, a pinned one
	// in about one of them.
	kvSamples  int
	kvMed      time.Duration
	kvMax      time.Duration
	ctlSpeedup float64

	stacks *stackTally589 // CELERIS_589_STACK diagnostic, nil otherwise
}

// assertSettledStall589 is the CLAIM: on current main a settled route that
// turns slow stays inline and pins the worker. It returns nil when the
// observation matches the claim and an error naming the first mismatch.
func assertSettledStall589(o stall589Obs) error {
	switch {
	case !o.settledAfter:
		return errors.New("/kv is not in router.settled after the slow window")
	case o.promotedAfter:
		return errors.New("/kv was promoted (isPromoted=true) after the slow window")
	case o.asyncPromotedConns != 0:
		return fmt.Errorf("AsyncPromotedConns=%d, expected 0 (a conn was handed to the dispatch goroutine)", o.asyncPromotedConns)
	case o.stalledFrac < 0.9:
		return fmt.Errorf("stalled fraction %.3f < 0.9 (%d/%d /ping samples > %v)", o.stalledFrac, o.stalled, o.samples, stall589StallBar)
	}
	return nil
}

// assertSettledRetimed592 is the FIXED behaviour: the settled classification is
// re-timed, so a settled route whose store turns slow is promoted and stops
// running on the engine worker. State is asserted on both engines. The latency
// observable differs by engine: epoll is judged on the ratio below, io_uring on
// the worker's own stack (ioUringPin592): no event-loop goroutine parked on a
// mutex in a quarter or more of at least stall592PinMinCaptures captures taken
// while a /ping sat unanswered for 100 ms. io_uring needs that because it
// separately pinned its worker in the timeout sweep even when every conn is
// async-dispatched (celeris#593; fixed on main by PR #604). The stack read
// needs no reference window and is not subject to the VOID case. It replaced a
// bar on the fraction of post-promotion samples that waited for the blocked
// Set (0.3 pinned, 0 fixed), which a starved box moved as much as the pin did
// (celeris#886 item 1).
//
// The latency observable is RELATIVE (celeris#622). What the settled arm
// claims is that a re-timed route stops costing the worker — not that a /ping
// completes within some number of milliseconds of wall clock, which on a
// shared runner is a statement about the runner. So the arm is judged on a
// ratio anchored inside the run: the post-promotion /ping median must be at
// least stall592MinSpeedup times faster than the SAME run's pre-promotion
// median, measured by the same sampler against the same blocked store while
// the route was still settled and inline. It is skipped only when promotion
// was so fast that the pinned window holds fewer than stall592MinRefSamples
// samples, and then the state assertions above carry the arm.
//
// io_uring's judgement is ioUringPin592. The queued fraction (samples over
// queuedBar589) is computed and printed on both engines but not asserted —
// the const block records the runs that decided that.
func assertSettledRetimed592(o stall589Obs) error {
	switch {
	case !o.promotedInBound:
		return fmt.Errorf("/kv was not promoted within %v of the store turning slow (promote_latency=%v): the settled classification was never re-timed",
			stall592PromoteBound, o.promoteLatency)
	case !o.promotedAfter:
		return errors.New("/kv is not promoted (isPromoted=false) at the end of the window")
	case o.asyncPromotedConns < 1:
		return fmt.Errorf("AsyncPromotedConns=%d, want >= 1 (no conn was handed to the dispatch goroutine)", o.asyncPromotedConns)
	case ioUringPin592(o) != nil:
		return ioUringPin592(o)
	case o.engine == "epoll" && o.refSamples >= stall592MinRefSamples && refUnpinned790(o):
		// The ratio's premise failed (celeris#790): the reference window was
		// never pinned, so there is no settled-world median to divide by.
		// The state assertions above have all held. VOID, not NOT_FIXED.
		return fmt.Errorf("%w: ref_ping_med %v < queued bar %v over %d reference samples (ref_queued_frac=%.3f, ref_stalled=%d): "+
			"the /ping probe's worker held no /kv conn, so the route being settled cost it nothing to measure",
			errRefUnpinned790, o.refPingMed, o.queuedBar, o.refSamples, o.refQueuedFr, o.refStalled)
	case o.engine == "epoll" && o.refSamples >= stall592MinRefSamples && o.speedup < stall592MinSpeedup:
		return fmt.Errorf("epoll: /ping median is only %.1fx faster after promotion (want >= %.0fx): %v over %d post-promotion samples "+
			"against %v over %d samples taken while the route was still settled — same sampler, same blocked store, same run "+
			"(queued %d/%d over %v)",
			o.speedup, stall592MinSpeedup, o.pingMed, o.samples, o.refPingMed, o.refSamples, o.queued, o.samples, o.queuedBar)
	}
	return nil
}

// ioUringPin592 is the io_uring arms' judgement (celeris#886 item 1), shared
// by the settled arm and both controls: while the /ping probe sat unanswered
// for 100 ms, no event-loop goroutine may have been parked on a mutex at a
// quarter or more of the captures (and at no fewer than stall592PinMinCaptures). That
// is the celeris#593 pin itself — checkTimeouts blocked on a detachMu held
// across a slow async handler — read from the worker's own stack, so it does
// not depend on how slow the box is: a starved free worker is as slow as a
// pinned one, and every latency statistic of the probe overlaps (see the
// constants below). A window with fewer than stall592MinPingSamples samples,
// or with no stack tally at all, cannot be judged and is an error, not a pass.
func ioUringPin592(o stall589Obs) error {
	if o.engine != "iouring" {
		return nil
	}
	if o.samples < stall592MinPingSamples {
		return fmt.Errorf("iouring: only %d post-promotion /ping samples in the window (want >= %d): the probe cannot be judged, "+
			"and one that completed so few requests was waiting on the worker the whole time",
			o.samples, stall592MinPingSamples)
	}
	if o.stacks == nil {
		if os.Getenv("CELERIS_589_FRESH") != "" {
			return nil // the diagnostic that samples on a fresh conn per request takes no stacks
		}
		return errors.New("iouring: no stack tally was taken during the window (the sampler did not watch the event-loop goroutines): the probe cannot be judged")
	}
	if o.stacks.captures > 0 && o.stacks.loops == 0 {
		// Stacks were taken but not one of them held an event-loop goroutine:
		// isLoopGoroutine589 no longer matches the engine (a rename), and a
		// pinned worker would read as 0 parked.
		return fmt.Errorf("iouring: %d stacks were taken while the /ping probe sat unanswered, but none held an event-loop goroutine "+
			"(isLoopGoroutine589 matches (*Worker).run): the probe cannot be judged", o.stacks.captures)
	}
	if parked, captures := o.stacks.parked, o.stacks.captures; parked >= stall592PinMinCaptures && float64(parked) >= stall592PinMinShare*float64(captures) {
		return fmt.Errorf("iouring: an event-loop goroutine was parked on a mutex at %d of the %d captures taken while the /ping probe sat unanswered "+
			"(want < %d, or under a quarter of the captures; async_promoted_conns=%d kv_conns=%d; %d of %d samples over %v, %.3f of the window): "+
			"the worker is pinned although every /kv conn is off it — the celeris#593 shape, checkTimeouts blocking on a detachMu "+
			"held across a slow async handler (%s)",
			parked, captures, stall592PinMinCaptures, o.asyncPromotedConns, o.kvConns, o.queued, o.samples, o.queuedBar, o.queuedTimeFrac, o.stacks)
	}
	return nil
}

// errRefUnpinned790 marks a settled run whose reference window was never
// pinned (celeris#790). The ratio compares the post-promotion /ping median
// with the median taken while /kv was still settled, and that is a test of
// celeris#592 only if the settled route was costing the probe's worker
// something. The rig opens 4×workers /kv conns, but the kernel's reuseport
// hash places them and the epoll engine attaches no steering program, so in
// ~2^-8 of runs the probe's worker holds none: the reference window is then
// as fast as the post-promotion one (CI run 36360645780: 285 samples, median
// 0.151 ms, ref_queued_frac 0.000, every #592 state assertion held), the
// ratio is 1.0 and the run used to read NOT_FIXED. That is the apparatus,
// not the product, so the settled arm reports it as VOID and re-arms the rig
// (a new engine and new conns, so new hashes) up to stall592Attempts times.
var errRefUnpinned790 = errors.New("VOID: the reference window was never pinned")

// stall592Attempts bounds the settled arm's re-arms on a VOID run. All of
// them missing is ~2^-24 at the default placement, and is reported as an
// apparatus failure distinct from NOT_FIXED.
const stall592Attempts = 3

// refUnpinned790 is the ratio's premise, checked rather than assumed: a
// pinned reference window is one whose /ping samples waited for a blocked
// Set, i.e. whose median is at or over queuedBar589 (D/2). Pinned windows
// measured 0.29-2.10 s per sample against a 300 ms D (every sample over the
// bar, ref_queued_frac 1.0); the unpinned one 0.151 ms. The bar is the rig's
// own injected delay, so it tracks CELERIS_589_DELAY_MS and is three orders
// of magnitude from both worlds.
func refUnpinned790(o stall589Obs) bool { return o.refPingMed < o.queuedBar }

// releaseClockStub592 hands the adaptive clock stub back between two
// attempts of the settled arm. stubNowNano does not nest and releases on the
// subtest's Cleanup; runStall589 has already joined its engine when it
// returns normally (stopEngine), so nothing reads the stub any more and a
// re-arm in the same subtest may take it again. A Fatal inside runStall589
// ends the subtest, so no attempt follows one.
func releaseClockStub592() { stubbedNowOn.Store(false) }

// assertCtlWorkerFree628 is the CONTROL arms' latency observable: with every
// /kv conn on a dispatch goroutine, the engine worker never waits for the
// blocked Set, so a /ping on a conn that shares those workers must cost a
// small fraction of what one blocked Set costs — not "under 5 ms", which is a
// statement about the runner (celeris#628).
//
// Both quantities come from the SAME window of the SAME run: o.pingMed is the
// median of the /ping samples taken over it, o.kvMed the median of the /kv
// requests that COMPLETED inside it, each measured client-side across a
// keep-alive conn to the same engine. A loaded box inflates both, so the ratio
// is a property of the dispatch policy rather than of the machine. It is
// skipped only when the window caught fewer than stall592MinCtlRefSamples /kv
// completions, in which case there is nothing measured to divide by and the
// control's state assertions carry the arm.
//
// The pinned world it must exclude is the rig's own #589 signature: a /ping
// that queues behind an in-flight Set costs ~D and usually several multiples
// of it (0.29-2.10 s measured against a 300 ms D in the settled arm's pinned
// window, because a worker serves its /kv conns serially before the probe), so
// there the ratio is at or below 1.
func assertCtlWorkerFree628(o stall589Obs) error {
	// io_uring: a worker pinned in the timeout sweep (celeris#593) leaves the
	// median of the /ping samples untouched and costs a third of them a whole
	// Set, so the ratio below passes under it (the TryLock reverted: both
	// controls PASS with 0.324-0.337 of their samples over D/2). The same
	// fraction as the settled arm's bar judges them (celeris#886 item 1); it
	// needs no reference window, so it comes first.
	if err := ioUringPin592(o); err != nil {
		return err
	}
	if o.kvSamples < stall592MinCtlRefSamples || o.pingMed <= 0 {
		return nil
	}
	if o.ctlSpeedup < stall592MinCtlSpeedup {
		return fmt.Errorf("%s: /ping median %v is only %.1fx cheaper than one blocked Set (want >= %.0fx): "+
			"%d /ping samples against a /kv median of %v over %d completions in the same window, same box, same run — "+
			"a worker whose /kv conns are ALL async-dispatched must not be paying for the Set "+
			"(async_promoted_conns=%d kv_conns=%d)",
			o.engine, o.pingMed, o.ctlSpeedup, stall592MinCtlSpeedup,
			o.samples, o.kvMed, o.kvSamples, o.asyncPromotedConns, o.kvConns)
	}
	return nil
}

// queuedBar589 is the latency at which a /ping sample is counted as having
// waited for the blocked Set rather than for the scheduler: half the delay the
// rig itself injects into the store (D/2 = 150 ms at the default D). It is
// derived from the run's own load, not from a guess about the machine, and it
// tracks the CELERIS_589_DELAY_MS override.
//
// A /ping that queues behind an in-flight Set costs ~D and often several
// multiples of it — the pinned window measured 0.29-2.10 s per sample, because
// each worker holds stall589KVConnsX /kv conns and serves them serially while
// the route is inline — so in that window EVERY sample is over the bar. After
// promotion the fraction over it stayed at or under 0.012 in 39 of 40 loaded
// runs; the fortieth put 0.145 over it while its median stayed at 18.95 ms,
// which is why this is a reported number and not an assertion: see
// stall592QueuedNotice.
func queuedBar589(delay time.Duration) time.Duration { return delay / 2 }

var stall589RunSeq atomic.Int64

func TestAdaptiveSettledRouteRetime592(t *testing.T) {
	if testing.Short() {
		t.Skip("celeris#592 regression run takes ~20 s per case; -short skips it")
	}
	for _, eng := range []struct {
		name string
		typ  EngineType
	}{{"iouring", IOUring}, {"epoll", Epoll}} {
		t.Run(eng.name, func(t *testing.T) {
			t.Run("settled", func(t *testing.T) {
				// The #589 defect signature must be GONE, and the #592 fixed
				// behaviour must hold. Both directions, one run. A run whose
				// reference window was never pinned is VOID (celeris#790):
				// it is logged and the rig re-armed; only a non-VOID attempt
				// decides.
				for attempt := 1; ; attempt++ {
					if attempt > 1 {
						releaseClockStub592()
					}
					o := runStall589(t, eng.name, eng.typ, stall589Settled)
					claimErr := assertSettledStall589(o)
					fixErr := assertSettledRetimed592(o)
					if errors.Is(fixErr, errRefUnpinned790) {
						logStall589(t, o, fmt.Sprintf("VOID attempt=%d/%d", attempt, stall592Attempts), claimErr)
						t.Logf("VOID790 engine=%s attempt=%d/%d: %v", eng.name, attempt, stall592Attempts, fixErr)
						if attempt < stall592Attempts {
							continue
						}
						t.Errorf("apparatus failure, NOT a celeris#592 regression: the rig could not pin a reference window in %d attempts "+
							"(the /ping probe's worker held no /kv conn each time; last: %v)", stall592Attempts, fixErr)
						return
					}
					verdict := "FIXED"
					if fixErr != nil {
						verdict = "NOT_FIXED"
					}
					logStall589(t, o, fmt.Sprintf("%s attempt=%d/%d", verdict, attempt, stall592Attempts), claimErr)
					if fixErr != nil {
						t.Errorf("celeris#592 fixed-behaviour assertion failed on the settled rig: %v", fixErr)
					}
					if claimErr == nil {
						t.Error("the celeris#589 defect signature still holds on the settled rig (settled, never promoted, stalled_frac >= 0.9)")
					}
					return
				}
			})
			t.Run("negctrl_async", func(t *testing.T) {
				o := runStall589(t, eng.name, eng.typ, stall589ExplicitAsync)
				err := assertSettledStall589(o)
				verdict := "CONTROL_OK"
				var ctlErr error
				switch {
				case err == nil:
					ctlErr = errors.New("claim assertion PASSED on the explicit-.Async() tree (control does not discriminate)")
				case o.adaptive || o.settledAfter:
					ctlErr = errors.New("explicit .Async() route must not be adaptive/settled")
				case int(o.asyncPromotedConns) < o.kvConns:
					ctlErr = fmt.Errorf("AsyncPromotedConns=%d < %d /kv conns", o.asyncPromotedConns, o.kvConns)
				default:
					ctlErr = assertCtlWorkerFree628(o)
				}
				if ctlErr != nil {
					verdict = "CONTROL_BROKEN"
				}
				logStall589(t, o, verdict, err)
				if ctlErr != nil {
					t.Error(ctlErr)
				}
			})
			t.Run("negctrl_learning", func(t *testing.T) {
				o := runStall589(t, eng.name, eng.typ, stall589Learning)
				err := assertSettledStall589(o)
				verdict := "CONTROL_OK"
				var ctlErr error
				switch {
				case err == nil:
					ctlErr = errors.New("claim assertion PASSED on the still-learning tree (control does not discriminate)")
				case o.settledBefore || o.settledAfter:
					ctlErr = errors.New("learning control must never settle")
				case !o.promotedAfter:
					ctlErr = errors.New("the first >2ms inline run must promote a learning route (isPromoted=false)")
				case int(o.asyncPromotedConns) < o.kvConns:
					ctlErr = fmt.Errorf("AsyncPromotedConns=%d < %d /kv conns", o.asyncPromotedConns, o.kvConns)
				default:
					ctlErr = assertCtlWorkerFree628(o)
				}
				if ctlErr != nil {
					verdict = "CONTROL_BROKEN"
				}
				logStall589(t, o, verdict, err)
				if ctlErr != nil {
					t.Error(ctlErr)
				}
			})
		})
	}
}

// logStall589 emits the single greppable line per run. It is called AFTER the
// assertion has been evaluated on the final observation, so every number on it
// is the number the verdict was decided on.
func logStall589(t *testing.T, o stall589Obs, verdict string, claimErr error) {
	t.Helper()
	claim := "pass"
	if claimErr != nil {
		claim = "fail(" + claimErr.Error() + ")"
	}
	t.Logf("RESULT592 engine=%s mode=%s run=%d verdict=%s settled_before=%t promoted_before=%t adaptive=%t settled_at_flip=%t "+
		"settled_after=%t promoted_after=%t promoted_in_bound=%t promote_ms=%.0f async_promoted_conns=%d workers=%d kv_conns=%d gomaxprocs=%d warm_reqs=%d warm_depromotions=%d slow_calls=%d kv_reqs=%d "+
		"pre_sample_ms=%.0f window_ms=%.0f samples=%d stalled=%d stalled_frac=%.3f stalled_time_ms=%.0f "+
		"ping_min_ms=%.3f ping_med_ms=%.3f ping_max_ms=%.3f "+
		"queued_bar_ms=%.0f queued=%d queued_frac=%.3f queued_time_frac=%.3f stack_captures=%d stack_parked=%d speedup=%.1f "+
		"kv_samples=%d kv_med_ms=%.3f kv_max_ms=%.3f ctl_speedup=%.1f "+
		"ref_samples=%d ref_window_ms=%.0f ref_ping_med_ms=%.3f ref_ping_max_ms=%.3f ref_stalled=%d ref_queued_frac=%.3f claim589_assert=%s",
		o.engine, o.mode, stall589RunSeq.Add(1), verdict, o.settledBefore, o.promotedBefore, o.adaptive, o.settledAtFlip,
		o.settledAfter, o.promotedAfter, o.promotedInBound, ms(o.promoteLatency), o.asyncPromotedConns, o.workers, o.kvConns, o.gomaxprocs, o.warmReqs, o.depromotions, o.slowCalls, o.kvReqs,
		ms(o.preSample), ms(o.window), o.samples, o.stalled, o.stalledFrac, ms(o.stalledTime),
		ms(o.pingMin), ms(o.pingMed), ms(o.pingMax),
		ms(o.queuedBar), o.queued, o.queuedFrac, o.queuedTimeFrac, o.stackCaptures(), o.stackParked(), o.speedup,
		o.kvSamples, ms(o.kvMed), ms(o.kvMax), o.ctlSpeedup,
		o.refSamples, ms(o.refWindow), ms(o.refPingMed), ms(o.refPingMax), o.refStalled, o.refQueuedFr, claim)
	if o.stacks != nil {
		t.Logf("STACKTALLY589 engine=%s mode=%s stalled=%d %s", o.engine, o.mode, o.stalled, o.stacks.String())
	}
	// A control whose /kv conns are ALL async-dispatched must leave the worker
	// free; a stalled fraction above 5 % there is not the item (4) dispatch
	// policy but a second defect (io_uring: checkTimeouts blocks on detachMu
	// held by runAsyncHandler across the slow ProcessH1). Name it on its own
	// line so the CONTROL_OK verdict (decided on the median) cannot hide it.
	// io_uring is judged on the worker's own stack while the probe sat
	// unanswered (ioUringPin592, celeris#886 item 1), not on the median
	// speedup epoll is judged on. The line is a witness that the celeris#593
	// fix (PR #604, the checkTimeouts/handleHeaderTimer TryLock) and the
	// celeris#592 re-opener compose, and holds the numbers to read when the
	// assertion fires.
	if o.engine == "iouring" && o.mode == stall589Settled.String() {
		t.Logf("IOURING592 engine=iouring mode=settled stack_parked=%d/%d (asserted: under %d, or under a quarter) queued=%d/%d queued_frac=%.3f over %v "+
			"queued_time_frac=%.3f (reported) stalled_frac=%.3f ping_med_ms=%.3f ping_max_ms=%.1f promote_ms=%.0f async_promoted_conns=%d "+
			"speedup=%.1fx (reported; epoll bar %.0fx, ref %v over %d pinned samples): the celeris#593 sweep pin "+
			"(checkTimeouts blocking on detachMu held by runAsyncHandler across the slow ProcessH1) is fixed by PR #604 underneath this rig",
			o.stackParked(), o.stackCaptures(), stall592PinMinCaptures, o.queued, o.samples, o.queuedFrac, o.queuedBar,
			o.queuedTimeFrac, o.stalledFrac, ms(o.pingMed), ms(o.pingMax), ms(o.promoteLatency), o.asyncPromotedConns,
			o.speedup, stall592MinSpeedup, o.refPingMed, o.refSamples)
	}
	// The sample fraction over D/2 and the share of the window spent in those
	// samples are REPORTED, never asserted: on epoll the ratio decides
	// (celeris#622: a starved runner owns the tail, 0.145 measured on a run
	// whose median proved the worker free) and on io_uring the worker's stack
	// does (ioUringPin592; the const block records why no latency statistic
	// can). A high value next to a healthy speedup is worth having on the
	// record, and a high value next to a poor speedup is the pin.
	if o.mode == stall589Settled.String() && o.queuedFrac > stall592QueuedNotice {
		t.Logf("QUEUED592 engine=%s mode=settled queued=%d/%d queued_frac=%.3f over %v queued_time_frac=%.3f (reported, not asserted) speedup=%.1fx "+
			"ping_med_ms=%.3f ping_max_ms=%.1f ref_ping_med_ms=%.3f: read the speedup — a pinned worker moves BOTH",
			o.engine, o.queued, o.samples, o.queuedFrac, o.queuedBar, o.queuedTimeFrac, o.speedup, ms(o.pingMed), ms(o.pingMax), ms(o.refPingMed))
	}
	// The control arms' legacy signal (celeris#628): the absolute 5 ms bar
	// they used to be judged on. It is REPORTED, never asserted — it is the
	// number that failed 3 runs in 20 on a loaded box while the arms' own
	// state proved the worker free — so the historical series survives and a
	// tally of old-bar-vs-new can be recomputed from these very lines.
	if o.mode != stall589Settled.String() && o.pingMed >= stall589StallBar {
		t.Logf("CTL628 engine=%s mode=%s ping_med_ms=%.3f >= legacy bar %v (reported, not asserted) "+
			"ctl_speedup=%.1fx against a %v /kv median over %d completions in the same window (bar %.0fx): "+
			"read the ratio — a worker paying for the blocked Set moves BOTH",
			o.engine, o.mode, ms(o.pingMed), stall589StallBar, o.ctlSpeedup, o.kvMed, o.kvSamples, stall592MinCtlSpeedup)
	}
	if o.mode != stall589Settled.String() && o.stalledFrac > 0.05 {
		t.Logf("ANOMALY589 engine=%s mode=%s stalled=%d/%d stalled_frac=%.3f ping_med_ms=%.3f ping_max_ms=%.1f: "+
			"worker pinned while every /kv conn is async-dispatched (async_promoted_conns=%d)",
			o.engine, o.mode, o.stalled, o.samples, o.stalledFrac, ms(o.pingMed), ms(o.pingMax), o.asyncPromotedConns)
	}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// skipIfMemlockCaps589 keeps this rig portable to a memlock-capped runner.
// io_uring locks ~12 MiB of ring + provided-buffer pages per worker, so a host
// with a low RLIMIT_MEMLOCK (GitHub Actions ships a soft limit of 8 MiB, which
// is one worker at most) makes the engine start with FEWER workers than the rig
// asks for. That is an environment fact, not a regression, and the rig needs
// >1 worker by construction: the /ping probe must be able to land on a worker
// other than the one that owns a sleeping /kv conn, which is exactly what the
// settled-route observable is measured against.
//
// The gate is the engine's OWN exported pre-flight (iouring.MaxWorkersForMemlock,
// internal/engine/iouring/ring.go) — the same rlim.Cur/minMemlockPerWorker arithmetic
// capWorkersToMemlock applies at start — so the skip predicate and the cap that
// would trigger it cannot drift apart. It returns -1 for "no cap" (RLIM_INFINITY
// or an unreadable limit), in which case the rig runs.
//
// Nothing else is skipped: the epoll half of the matrix does not lock pages and
// always runs, and when the cap DOES allow the workers the later
// info.Metrics.Workers check still Fatals, because then a shortfall is the
// engine's fault.
func skipIfMemlockCaps589(t *testing.T, engType EngineType, workers int) {
	t.Helper()
	if engType != IOUring {
		return
	}
	maxW := iouring.MaxWorkersForMemlock()
	if maxW == -1 || maxW >= workers {
		return
	}
	// The byte figure in the hint mirrors internal/engine/iouring's unexported
	// minMemlockPerWorker (12 MiB) and is advisory only — the GATE above is
	// the exported pre-flight, so a change to that constant cannot make the
	// rig skip or run wrongly, only make this hint generous or tight.
	skipOrFailIOUring592(t, "io_uring: RLIMIT_MEMLOCK allows %d worker(s), this rig needs %d "+
		"(raise it: `ulimit -l unlimited`, docker --ulimit memlock=%d, or systemd LimitMEMLOCK=infinity)",
		maxW, workers, workers*12*1024*1024)
}

// skipOrFailIOUring592 is the io_uring half's only way to skip. At a GitHub
// runner's 8 MiB the three io_uring subtests skip in every CI step
// (celeris#684). A step that raises memlock and sets
// CELERIS_REQUIRE_IOURING_WORKERS=1, as the `iouring` job does for
// internal/engine/iouring's own worker tests, turns the skip into a failure, so that
// step cannot go green without running them.
func skipOrFailIOUring592(t *testing.T, format string, args ...any) {
	t.Helper()
	msg := fmt.Sprintf(format, args...)
	if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
		t.Fatal(msg + " -- CELERIS_REQUIRE_IOURING_WORKERS=1 forbids skipping")
	}
	t.Skip(msg)
}

// memlockCeiling589 renders the pre-flight ceiling for the workers-shortfall
// Fatal, so the failure message says what the limit allowed rather than
// speculating about it.
func memlockCeiling589() string {
	if maxW := iouring.MaxWorkersForMemlock(); maxW != -1 {
		return strconv.Itoa(maxW) + " worker(s)"
	}
	return "unlimited workers (RLIM_INFINITY)"
}

// runStall589 runs one full measurement: start a real engine with 2 workers,
// warm /kv, flip the store slow, hammer /kv on C keep-alive conns, sample
// /ping on a pre-opened keep-alive conn, read the dispatch state, shut down.
func runStall589(t *testing.T, engName string, engType EngineType, mode stall589Mode) stall589Obs {
	t.Helper()
	o := stall589Obs{engine: engName, mode: mode.String(), gomaxprocs: runtime.GOMAXPROCS(0)}
	// Diagnostic overrides: CELERIS_589_WORKERS (engine workers, default 2)
	// and CELERIS_589_KVCONNS (slow /kv conns, default 4×workers). With
	// KVCONNS=1 and 2 workers the single sleeping async conn shares a worker
	// with the /ping probe in ~half the runs, so a stall that is worker-local
	// (a lock the worker takes) shows as a bimodal 0 / >0 stalled count across
	// runs, whereas a process-global cause (GOMAXPROCS, scheduler, the
	// dispatch goroutine) would stall every run.
	workers := envInt589("CELERIS_589_WORKERS", stall589Workers)
	o.kvConns = envInt589("CELERIS_589_KVCONNS", stall589KVConnsX*workers)
	skipIfMemlockCaps589(t, engType, workers)

	// Freeze the adaptive promotion clock: a promotion made during the run
	// never expires, so the fixed/control worlds show exactly one inline run
	// per worker rather than one per TTL (review correction 1). The stub is an
	// atomic flip and is released by a t.Cleanup that runs after this frame's
	// defers, so releasing it can no longer race the engine's own clock reads
	// (celeris#620 fault 1); stopEngine below makes the ordering explicit as
	// well as safe.
	clock := stubNowNano(t)
	clock.Store(time.Now().UnixNano())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	delay := stall589Delay
	if v := os.Getenv("CELERIS_589_DELAY_MS"); v != "" { // diagnostic override of D
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			delay = time.Duration(n) * time.Millisecond
		}
	}
	kv := &gatedKV{
		KV:    store.NewMemoryKV(store.MemoryKVConfig{CleanupContext: ctx}),
		delay: delay,
	}
	s := New(Config{Engine: engType, AsyncHandlers: true, Workers: workers})
	s.GET("/ping", func(c *Context) error { return c.String(http.StatusOK, "ok") })
	route := s.GET("/kv", func(c *Context) error {
		if err := kv.Set(c.Context(), "k", []byte("v"), time.Minute); err != nil {
			return err
		}
		return c.String(http.StatusOK, "ok")
	})
	if mode == stall589ExplicitAsync {
		route.Async()
	}
	o.adaptive = s.router.adaptiveRoutes["/kv"]
	if mode != stall589ExplicitAsync && !o.adaptive {
		t.Fatal("/kv must be adaptive under AsyncHandlers=true without an explicit override")
	}
	if !s.router.adaptiveRoutes["/ping"] {
		t.Fatal("/ping must be adaptive (it is the inline-on-worker probe)")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	startErr := make(chan error, 1)
	go func() { startErr <- s.StartWithListenerAndContext(ctx, ln) }()

	// celeris#620 fault 1: every exit path from here on must JOIN the engine,
	// not merely cancel its context. The `defer cancel()` above only signals;
	// the event-loop goroutines keep serving — and keep reading the adaptive
	// clock and the router's sync.Maps — after the test frame is gone, which
	// is how a t.Fatalf anywhere below used to leave a live engine racing the
	// clock stub's restore and leak two workers into the next subtest.
	//
	// StartWithListenerAndContext returns only after Engine.Listen has
	// returned, and both native engines join their loops before that (epoll
	// and io_uring alike end Listen with `<-ctx.Done()` then `wg.Wait()`), so
	// receiving from startErr is a real barrier: no engine goroutine is left
	// running once it fires.
	//
	// Registered AFTER the clock stub, so the LIFO order on a t.Fatalf's
	// runtime.Goexit is: stop the engine, close the client conns, release the
	// clock (a t.Cleanup, which runs after every defer in this frame).
	engineStopped := false
	stopEngine := func() {
		if engineStopped {
			return
		}
		engineStopped = true
		cancel()
		select {
		case err := <-startErr:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Logf("Start returned after cancel: %v", err)
			}
		case <-time.After(30 * time.Second):
			// t.Errorf, not t.Fatalf: this also runs from a deferred call
			// during another failure's runtime.Goexit, where a second Goexit
			// would abandon the remaining defers and cleanups.
			t.Errorf("engine did not exit within 30 s of cancel")
		}
	}
	defer stopEngine()

	// Readiness on /ping over a throwaway conn; an early Start error (no
	// io_uring in this kernel/seccomp profile) is reported, not hidden.
	deadline := time.Now().Add(10 * time.Second)
	ready := false
	for time.Now().Before(deadline) && !ready {
		select {
		case err := <-startErr:
			// The only value startErr will ever carry has just been taken,
			// so stopEngine must not go on to wait 30 s for a second one.
			engineStopped = true
			if engType == IOUring {
				skipOrFailIOUring592(t, "io_uring engine failed to start (run with --security-opt seccomp=unconfined): %v", err)
			}
			t.Fatalf("engine failed to start: %v", err)
		default:
		}
		c, br, err := dial589(addr)
		if err == nil {
			if err = get589(c, br, "/ping"); err == nil {
				// A served /ping is NOT full readiness: the native engines
				// rebind per-worker SO_REUSEPORT sockets, so the FIRST worker
				// answers requests before the rest of the worker set is ready.
				// Measured once in 40 io_uring runs of the 20-run celeris#592
				// campaign, when EngineInfo().Metrics.Workers was still 0 or 1
				// and the worker-count precondition below aborted a run on an
				// engine that was in fact fine. The count now reads the number
				// of workers constructed, from the moment the first one can
				// answer, so it no longer says that the rest are ready: the
				// engine publishes its address once every worker is ready, so
				// wait for the address too before the run starts. A genuine
				// memlock cap still runs the deadline out and fails the
				// precondition.
				if info := s.EngineInfo(); info != nil && info.Metrics.Workers == workers && s.Addr() != nil {
					ready = true
				}
			}
			_ = c.Close()
		}
		if !ready {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !ready {
		t.Fatalf("server did not become ready (engine info %+v, want %d workers)", s.EngineInfo(), workers)
	}
	info := s.EngineInfo()
	if info == nil || info.Type != engType {
		t.Fatalf("engine type = %v, want %v (silent fallback would invalidate the run)", info, engType)
	}
	o.workers = info.Metrics.Workers
	if o.workers != workers {
		// skipIfMemlockCaps589 already cleared RLIMIT_MEMLOCK for this worker
		// count, so a shortfall here is the engine's own doing, not the
		// environment's: fail, do not skip.
		t.Fatalf("workers=%d, want %d (RLIMIT_MEMLOCK allows %s, so this is NOT the memlock cap)",
			o.workers, workers, memlockCeiling589())
	}

	// Warm-up on one keep-alive conn, sequential: settle (bounded loop, since
	// one >300µs jitter run resets the fast streak) or a fixed sub-streak count.
	wc, wbr, err := dial589(addr)
	if err != nil {
		t.Fatalf("dial warm conn: %v", err)
	}
	switch mode {
	case stall589Settled:
		// The celeris#592 re-opener clears the settled set every
		// adaptiveSettleTTL; if a tick lands between the warm loop's exit and
		// the precondition read, warm again — the fast streak survives the
		// re-open, so a single further request re-settles the route.
		for attempt := 0; attempt < 5; attempt++ {
			for o.warmReqs < stall589WarmMax {
				if err := get589(wc, wbr, "/kv"); err != nil {
					t.Fatalf("warm-up GET /kv #%d: %v", o.warmReqs, err)
				}
				o.warmReqs++
				// Same jitter promotion as the learning control
				// (celeris#620 fault 2), and worse here: promoting also
				// CLEARS the fast streak and takes the route off the timed
				// path, so with the clock frozen the route could never
				// settle again and this loop would burn its whole bound
				// before failing the precondition. Undo it and let the
				// streak accumulate.
				if depromote589(s.router, "/kv") {
					o.depromotions++
				}
				if _, ok := s.router.settled.Load("/kv"); ok {
					break
				}
			}
			if _, ok := s.router.settled.Load("/kv"); ok {
				break
			}
		}
	default:
		for o.warmReqs < stall589LearnReq {
			if err := get589(wc, wbr, "/kv"); err != nil {
				t.Fatalf("warm-up GET /kv #%d: %v", o.warmReqs, err)
			}
			o.warmReqs++
			// celeris#620 fault 2: the store is still FAST here, so a
			// promotion at this point is runner jitter (a warm-up run that
			// overran adaptiveBlockingThreshold), not a property of the tree
			// under test — and with the clock frozen it would never expire.
			// Undo it immediately so the remaining warm-up runs are timed
			// inline, which is what "still learning" means.
			if mode == stall589Learning && depromote589(s.router, "/kv") {
				o.depromotions++
			}
		}
	}
	_ = wc.Close()
	// Re-establish the learning control's precondition once more after the
	// last warm-up run, then assert it below: no /kv request runs between
	// here and the gate flip, so the state read next is the state the control
	// measures against.
	if mode == stall589Learning && depromote589(s.router, "/kv") {
		o.depromotions++
	}
	_, o.settledBefore = s.router.settled.Load("/kv")
	o.promotedBefore = s.router.isPromoted("/kv")
	switch mode {
	case stall589Settled:
		if !o.settledBefore || o.promotedBefore {
			t.Fatalf("precondition: /kv must be settled and not promoted after warm-up (settled=%t promoted=%t after %d runs)",
				o.settledBefore, o.promotedBefore, o.warmReqs)
		}
	case stall589Learning:
		// depromote589 has already undone any jitter promotion, so reaching
		// this Fatalf means the de-promotion itself did not take — a real
		// defect in the transition, not a loaded runner.
		if o.settledBefore || o.promotedBefore || !s.router.adaptiveLearning("/kv") {
			t.Fatalf("precondition: /kv must still be learning after %d runs (settled=%t promoted=%t, %d jitter promotions undone)",
				o.warmReqs, o.settledBefore, o.promotedBefore, o.depromotions)
		}
	}

	// The /ping probe conn is opened BEFORE the store turns slow so it is
	// already pinned to a worker.
	pc, pbr, err := dial589(addr)
	if err != nil {
		t.Fatalf("dial ping conn: %v", err)
	}
	defer func() { _ = pc.Close() }()
	if err := get589(pc, pbr, "/ping"); err != nil {
		t.Fatalf("pre-flip GET /ping: %v", err)
	}

	// Flip the gate, then hammer /kv on C keep-alive conns, one request in
	// flight per conn, until told to stop.
	kv.slow.Store(true)
	flipAt := time.Now()
	// Whether the route was still settled at the instant the store turned slow.
	// With the celeris#592 re-opener a tick can land in the few ms between the
	// precondition read and the flip; such a run exercises the learning path
	// instead and is visible on the result line rather than silently folded in.
	_, o.settledAtFlip = s.router.settled.Load("/kv")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var kvReqs atomic.Int64
	hammerErr := make(chan error, o.kvConns)
	// celeris#628: every /kv request is timed client-side and kept with the
	// instant it completed, so the assertion can take the median over exactly
	// the /ping window. Each hammer fills a private slice and publishes it
	// under kvLatMu on the way out — no shared state on the hot path, and the
	// merge happens before wg.Wait() returns, so kvLat is final when read.
	var kvLatMu sync.Mutex
	var kvLat []kvSample589
	for i := 0; i < o.kvConns; i++ {
		c, br, err := dial589(addr)
		if err != nil {
			t.Fatalf("dial kv conn %d: %v", i, err)
		}
		defer func() { _ = c.Close() }()
		wg.Add(1)
		go func() {
			var mine []kvSample589
			defer func() {
				kvLatMu.Lock()
				kvLat = append(kvLat, mine...)
				kvLatMu.Unlock()
				wg.Done()
			}()
			for {
				select {
				case <-stop:
					return
				default:
				}
				t0 := time.Now()
				if err := get589(c, br, "/kv"); err != nil {
					hammerErr <- err
					return
				}
				done := time.Now()
				mine = append(mine, kvSample589{done: done, lat: done.Sub(t0)})
				kvReqs.Add(1)
			}
		}()
	}

	// Sampling starts only once every /kv conn has completed one slow run —
	// the post-hoc classifier can only act AFTER a slow run returns, so the
	// first inline run per worker is the same in every world and is excluded.
	waitDeadline := time.Now().Add(30 * time.Second)
	for kv.slowCalls.Load() < int64(o.kvConns) {
		if time.Now().After(waitDeadline) {
			t.Fatalf("only %d slow calls completed in 30 s", kv.slowCalls.Load())
		}
		select {
		case err := <-hammerErr:
			t.Fatalf("kv hammer: %v", err)
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Diagnostics (test-only, env-gated): CELERIS_589_FRESH=1 samples /ping on
	// a FRESH conn per sample (random worker) instead of the pre-opened conn;
	// CELERIS_589_DUMP=1 logs the chronological latency series.
	fresh := os.Getenv("CELERIS_589_FRESH") != ""
	// One /ping sample, the same shape in both windows so the two medians are
	// comparable (celeris#622): the reference window and the post-promotion
	// window must differ only in the engine state they observe.
	pingOnce := func() (time.Duration, error) {
		t0 := time.Now()
		if fresh {
			fc, fbr, err := dial589(addr)
			if err != nil {
				return 0, err
			}
			err = get589(fc, fbr, "/ping")
			_ = fc.Close()
			if err != nil {
				return 0, err
			}
			return time.Since(t0), nil
		}
		if err := get589(pc, pbr, "/ping"); err != nil {
			return 0, err
		}
		return time.Since(t0), nil
	}

	// pingWatched is pingOnce on the shape the stack watch needs: the request
	// runs on its own goroutine and a 100 ms timer waits for it, and a probe
	// still unanswered when the timer fires calls onStall (nil: nothing to do)
	// before waiting out the answer. BOTH windows probe through it, with the
	// same goroutine and the same timer per probe, so that the two medians
	// differ only in the engine state they observed (celeris#622, #886 item 27);
	// only the post-promotion window passes an onStall that takes the stacks.
	// With CELERIS_589_FRESH the probe is pingOnce's fresh-conn one in both.
	pingWatched := func(onStall func()) (time.Duration, error) {
		if fresh {
			return pingOnce()
		}
		t0 := time.Now()
		done := make(chan error, 1)
		go func() { done <- get589(pc, pbr, "/ping") }()
		stalled := time.NewTimer(100 * time.Millisecond)
		defer stalled.Stop()
		select {
		case err := <-done:
			if err != nil {
				return 0, err
			}
		case <-stalled.C:
			if onStall != nil {
				onStall()
			}
			if err := <-done; err != nil {
				return 0, err
			}
		}
		return time.Since(t0), nil
	}

	// celeris#592: the settled classification is re-opened every
	// adaptiveSettleTTL, the re-timed run is ~D (far over
	// adaptiveBlockingThreshold) and the route promotes. Wait for that —
	// bounded by the design's bound — before the measured window opens, so the
	// numbers the assertion reads are the ones for the REST of the window,
	// after promotion. On a tree without the fix this loop runs out the bound
	// and the assertion fails on promoted_in_bound.
	//
	// celeris#622: SAMPLE /ping throughout that wait. Until the route is
	// promoted it is still settled and still inline on the worker, so this is
	// the same measurement the post-promotion window makes, taken seconds
	// earlier, by the same client loop, on the same box, against the same
	// blocked store — the pinned world. It is the denominator the
	// post-promotion median is judged against, which is what makes the arm's
	// latency observable a property of the engine rather than of the runner.
	// The sampler runs on its own goroutine so the 5 ms promotion poll keeps
	// its cadence; refLat is published to this goroutine by the refDone close.
	var refLat []time.Duration
	if mode == stall589Settled {
		stopRef := make(chan struct{})
		refDone := make(chan struct{})
		refErr := make(chan error, 1)
		go func() {
			defer close(refDone)
			for {
				select {
				case <-stopRef:
					return
				default:
				}
				d, err := pingWatched(nil)
				if err != nil {
					select {
					case refErr <- err:
					default:
					}
					return
				}
				refLat = append(refLat, d)
				time.Sleep(stall589Spacing)
			}
		}()
		refStart := time.Now()
		promoteDeadline := flipAt.Add(stall592PromoteBound)
		// Raised only AFTER the reference sampler is joined: a t.Fatalf here
		// would otherwise leave that goroutine hammering the /ping conn this
		// frame's defers are about to close (celeris#620 fault 1's shape).
		var fatal error
		for {
			if s.router.isPromoted("/kv") {
				o.promotedInBound = true
				o.promoteLatency = time.Since(flipAt)
				break
			}
			if time.Now().After(promoteDeadline) {
				o.promoteLatency = time.Since(flipAt)
				break
			}
			select {
			case err := <-hammerErr:
				fatal = fmt.Errorf("kv hammer: %w", err)
			default:
			}
			if fatal != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(stopRef)
		<-refDone
		o.refWindow = time.Since(refStart)
		if fatal == nil {
			select {
			case err := <-refErr:
				fatal = fmt.Errorf("GET /ping during the pre-promotion reference window: %w", err)
			default:
			}
		}
		if fatal != nil {
			t.Fatal(fatal)
		}
	}

	o.preSample = time.Since(flipAt)

	var lat []time.Duration
	winStart := time.Now()
	// The post-promotion window watches for the celeris#593 pin itself
	// (stackTally589, celeris#886 item 1): 100 ms into any /ping that has not
	// been answered, the event-loop goroutines' stacks are classified.
	stackDiag := !fresh
	if stackDiag {
		// 100 ms into EVERY stalled /ping, classify the event-loop goroutines'
		// blocking site (tallied on the STACKTALLY589 line; CELERIS_589_STACK=1
		// also dumps the first one in full).
		o.stacks = &stackTally589{}
	}
	for time.Since(winStart) < stall589Window {
		var onStall func()
		if stackDiag {
			onStall = func() { o.stacks.capture(t) }
		}
		d, err := pingWatched(onStall)
		if err != nil {
			t.Fatalf("GET /ping during window: %v", err)
		}
		lat = append(lat, d)
		time.Sleep(stall589Spacing)
	}
	winEnd := time.Now()
	o.window = winEnd.Sub(winStart)
	if os.Getenv("CELERIS_589_DUMP") != "" {
		series := make([]string, 0, len(lat))
		for _, d := range lat {
			series = append(series, fmt.Sprintf("%.1f", ms(d)))
		}
		t.Logf("LAT589 engine=%s mode=%s fresh=%t n=%d ms=[%s]", engName, mode, fresh, len(lat), strings.Join(series, " "))
	}

	// Join the hammers (each finishes its in-flight request), THEN read the
	// state so every field is final before the assertion.
	close(stop)
	wg.Wait()
	select {
	case err := <-hammerErr:
		t.Fatalf("kv hammer: %v", err)
	default:
	}
	o.kvReqs = kvReqs.Load()
	o.slowCalls = kv.slowCalls.Load()
	_, o.settledAfter = s.router.settled.Load("/kv")
	o.promotedAfter = s.router.isPromoted("/kv")
	o.asyncPromotedConns = s.EngineInfo().Metrics.AsyncPromotedConns

	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	o.samples = len(lat)
	if o.samples > 0 {
		o.pingMin, o.pingMed, o.pingMax = lat[0], lat[o.samples/2], lat[o.samples-1]
	}
	o.queuedBar = queuedBar589(delay)
	for _, d := range lat {
		// The 5 ms tally is REPORTED, not asserted (celeris#622): it is the
		// series the #589 measurement branch published and the #592 campaign
		// was read on, so it stays on the result line for continuity and for
		// the defect-signature assertion, which needs 0.9 of the window and is
		// nowhere near a runner stall.
		if d > stall589StallBar {
			o.stalled++
			o.stalledTime += d
		}
		if d > o.queuedBar {
			o.queued++
			o.queuedTime += d
		}
	}
	if o.window > 0 {
		o.queuedTimeFrac = float64(o.queuedTime) / float64(o.window)
	}
	if o.samples > 0 {
		o.stalledFrac = float64(o.stalled) / float64(o.samples)
		o.queuedFrac = float64(o.queued) / float64(o.samples)
	}

	// The pinned-world reference (settled mode; empty in the controls, which
	// have no pre-promotion phase to sample).
	sort.Slice(refLat, func(i, j int) bool { return refLat[i] < refLat[j] })
	o.refSamples = len(refLat)
	if o.refSamples > 0 {
		o.refPingMed, o.refPingMax = refLat[o.refSamples/2], refLat[o.refSamples-1]
		for _, d := range refLat {
			if d > stall589StallBar {
				o.refStalled++
			}
			if d > o.queuedBar {
				o.refQueued++
			}
		}
		o.refQueuedFr = float64(o.refQueued) / float64(o.refSamples)
		if o.pingMed > 0 {
			o.speedup = float64(o.refPingMed) / float64(o.pingMed)
		}
	}

	// The controls' in-run reference (celeris#628): what one blocked Set cost
	// a client over the same window the /ping medians were taken in. Only
	// completions inside [winStart, winEnd] count, so a request that spanned
	// the pre-window wait (where the conns were still catching their first
	// slow run) cannot contribute. Computed for every mode — the settled arm
	// only prints it, its bar being the pinned /ping window.
	inWin := make([]time.Duration, 0, len(kvLat))
	for _, s := range kvLat {
		if !s.done.Before(winStart) && !s.done.After(winEnd) {
			inWin = append(inWin, s.lat)
		}
	}
	sort.Slice(inWin, func(i, j int) bool { return inWin[i] < inWin[j] })
	o.kvSamples = len(inWin)
	if o.kvSamples > 0 {
		o.kvMed, o.kvMax = inWin[o.kvSamples/2], inWin[o.kvSamples-1]
		if o.pingMed > 0 {
			o.ctlSpeedup = float64(o.kvMed) / float64(o.pingMed)
		}
	}

	// Orderly stop: client conns are closed by the deferred Close calls after
	// the engine has exited, so no handler is cut mid-frame by the rig.
	stopEngine()
	return o
}

// depromote589 returns an adaptive route from the promoted set to the timed
// learning path. It performs exactly the transition router.isPromoted performs
// when a promotion expires — drop the entry, clear the slow streak — and
// reports whether the route was promoted at all.
//
// The learning control (celeris#620 fault 2) needs it because the rig freezes
// the promotion clock, so the TTL that would normally undo a spurious
// promotion never fires: a single warm-up run over adaptiveBlockingThreshold
// on a loaded runner pins /kv to "promoted" for the whole run and the control
// aborts on its precondition before testing anything. Only the rig's own
// warm-up calls this, while the store is still fast and no other /kv request
// is in flight; the fast streak is deliberately left alone (the control's only
// requirement is that it stays below adaptiveSettleStreak, which 100 warm-up
// runs cannot reach).
func depromote589(rt *router, fullPath string) bool {
	if _, ok := rt.promoted.Load(fullPath); !ok {
		return false
	}
	rt.promoted.Delete(fullPath)
	if v, ok := rt.slowStreak.Load(fullPath); ok {
		v.(*atomic.Int32).Store(0)
	}
	return true
}

func dial589(addr string) (net.Conn, *bufio.Reader, error) {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return nil, nil, err
	}
	return c, bufio.NewReader(c), nil
}

// get589 issues one keep-alive GET on the conn and fully reads the response.
func get589(c net.Conn, br *bufio.Reader, path string) error {
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: 589\r\n\r\n"); err != nil {
		return err
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", path, resp.StatusCode)
	}
	return nil
}

// ---- from adaptive_shutdown_switch_linux_test.go ----

// A Shutdown that arrives while an adaptive engine switch holds the engine's
// lock (a lazy standby's build and bind wait can hold it for seconds) must
// still mark every HTTP/1 response written from then on with exactly one
// "Connection: close", as the Server.Shutdown godoc promises for every native
// engine. It used to raise the sub-engines' flags only once it had that lock:
// every response written while the switch held it went out keep-alive. The
// switch must also not go on to make its incoming engine the running one, and
// the server must end within the shutdown's budget with its port free.
//
// The switch is held open (adaptive.SetSwitchHoldHook) in both directions,
// epoll to io_uring and io_uring to epoll, at two points:
//
//   - commit: the incoming engine is built (or found in its slot) and
//     published, not yet resumed or committed;
//   - build: a lazy standby has been built by its factory and is not recorded
//     or listening yet, so the Shutdown reaches it before its Listen starts;
//   - resumed: the incoming engine has been resumed and is about to be
//     committed. A switch held there commits once released (the Shutdown met it
//     past the point where it gives itself up); what is asserted is that every
//     response says close, the switch then lets the Shutdown stop both engines
//     at once, and the port is free. Which engine is active is not asserted.
//
// to-epoll/commit switches to io_uring first and holds the switch back (the
// epoll engine it started on is in its slot); to-epoll/build starts on io_uring
// (WorkloadHighConcurrency) so that the switch builds an epoll standby. Needs
// io_uring (skipped without it; a skip is not a pass).
func TestAdaptiveShutdownDuringSwitchSaysClose(t *testing.T) {
	wdSkipUnlessIOUring(t)
	for _, dir := range []string{"to-iouring", "to-epoll"} {
		for _, stage := range []string{adaptive.SwitchHoldCommit, adaptive.SwitchHoldBuild, adaptive.SwitchHoldResumed} {
			for _, async := range []bool{false, true} {
				name := dir + "/" + stage + "/" + map[bool]string{false: "sync", true: "async"}[async]
				t.Run(name, func(t *testing.T) { runShutdownDuringSwitch(t, dir == "to-epoll", stage, async) })
			}
		}
	}
}

// ashHead reads one response head and its Content-Length body, and returns
// the status line, the Connection header values, and an error.
func ashHead(br *bufio.Reader) (status string, conn []string, err error) {
	cl := 0
	for i := 0; ; i++ {
		l, rerr := br.ReadString('\n')
		if rerr != nil {
			return status, conn, rerr
		}
		l = strings.TrimRight(l, "\r\n")
		if l == "" {
			break
		}
		if i == 0 {
			status = l
			continue
		}
		k, v, _ := strings.Cut(l, ":")
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "connection":
			conn = append(conn, strings.TrimSpace(v))
		case "content-length":
			cl, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	_, err = io.CopyN(io.Discard, br, int64(cl))
	return status, conn, err
}

func runShutdownDuringSwitch(t *testing.T, toEpoll bool, stage string, async bool) {
	const budget = 10 * time.Second
	cfg := Config{Engine: Adaptive, Workers: 2, Addr: "127.0.0.1:0", AsyncHandlers: async}
	startOnIOUring := toEpoll && stage == adaptive.SwitchHoldBuild
	if startOnIOUring {
		cfg.WorkloadHint = WorkloadHighConcurrency
	}
	s := New(cfg)
	s.GET("/x", func(c *Context) error { return c.String(200, "ok") })
	startCtx, startCancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	startErr := make(chan error, 1)
	go func() {
		defer close(started)
		startErr <- s.StartWithContext(startCtx)
	}()
	t.Cleanup(func() {
		startCancel()
		select {
		case <-started:
		case <-time.After(30 * time.Second):
			t.Error("the server did not stop")
		}
	})
	var addr string
	for dl := time.Now().Add(15 * time.Second); addr == ""; {
		if time.Now().After(dl) {
			t.Fatal("the server did not start")
		}
		select {
		case err := <-startErr:
			t.Fatalf("start: %v", err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), time.Second); err == nil {
				_ = c.Close()
				addr = a.String()
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	ae, ok := (*s.engineRef.Load()).(*adaptive.Engine)
	if !ok {
		t.Fatalf("the engine is %T, want *adaptive.Engine", *s.engineRef.Load())
	}
	if startOnIOUring {
		if got := ae.ActiveEngine().Type().String(); got != IOUring.String() {
			t.Skipf("not exercised: the server started on %s, not io_uring", got)
		}
	}
	if toEpoll && !startOnIOUring {
		before := ae.ActiveEngine().Type()
		ae.ForceSwitch()
		if ae.ActiveEngine().Type() == before {
			t.Skipf("not exercised: the first switch left %v active", before)
		}
		// Past the outgoing engine's linger (about 1.5 s): connections dialled
		// below land on the engine now active.
		time.Sleep(2 * time.Second)
	}
	before := ae.ActiveEngine().Type()

	// Idle keep-alive connections, each answered once before the shutdown,
	// keep-alive (the control).
	type kc struct {
		c  net.Conn
		br *bufio.Reader
	}
	var idles []kc
	for range 6 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		br := bufio.NewReader(c)
		if _, err := io.WriteString(c, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		st, ch, err := ashHead(br)
		if err != nil || !strings.Contains(st, " 200 ") || len(ch) != 0 {
			t.Fatalf("control: %q Connection %q %v", st, ch, err)
		}
		idles = append(idles, kc{c, br})
	}

	// Hold the next switch open at the stage, with the engine's lock held.
	held := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	restore := adaptive.SetSwitchHoldHook(func(at string) {
		if at != stage {
			return
		}
		first := false
		once.Do(func() { first = true })
		if !first {
			return
		}
		close(held)
		<-release
	})
	t.Cleanup(restore)
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	switched := make(chan struct{})
	go func() {
		defer close(switched)
		ae.ForceSwitch()
	}()
	select {
	case <-held:
	case <-switched:
		t.Skipf("not exercised: the switch ended before its %s point", stage)
	case <-time.After(15 * time.Second):
		t.Fatalf("not exercised: the switch never reached its %s point", stage)
	}

	shutDone := make(chan error, 1)
	var shutElapsed time.Duration
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		t0 := time.Now()
		err := s.Shutdown(ctx)
		shutElapsed = time.Since(t0)
		shutDone <- err
	}()
	// Shutdown has begun (it waits behind the switch for the engine's lock).
	time.Sleep(100 * time.Millisecond)

	check := func(what string, c net.Conn, br *bufio.Reader) {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(c, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Errorf("%s: write: %v", what, err)
			return
		}
		st, ch, err := ashHead(br)
		switch {
		case err != nil:
			t.Errorf("%s: no whole response while the switch holds the lock: %q %v", what, st, err)
		case !strings.Contains(st, " 200 "):
			t.Errorf("%s: status %q", what, st)
		case len(ch) != 1 || !strings.EqualFold(ch[0], "close"):
			t.Errorf("%s: a response written after Shutdown began says Connection %q, want exactly one \"close\"", what, ch)
		}
	}
	for i, k := range idles {
		check("idle keep-alive conn "+strconv.Itoa(i), k.c, k.br)
	}
	// New connections, which either engine may accept.
	for i := range 6 {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Errorf("new conn %d: dial while the switch holds the lock: %v", i, err)
			continue
		}
		t.Cleanup(func() { _ = c.Close() })
		check("new conn "+strconv.Itoa(i), c, bufio.NewReader(c))
	}

	releaseOnce()
	select {
	case <-switched:
	case <-time.After(15 * time.Second):
		t.Fatal("the switch did not end once released")
	}
	select {
	case err := <-shutDone:
		if err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if shutElapsed >= budget {
			t.Errorf("Shutdown took %v, its budget is %v", shutElapsed, budget)
		}
	case <-time.After(budget + 5*time.Second):
		t.Fatalf("Shutdown did not return within its budget (%v) and 5 s", budget)
	}
	select {
	case err := <-startErr:
		if err != nil {
			t.Errorf("Start returned %v after Shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return within 5 s of Shutdown")
	}
	if got := ae.ActiveEngine().Type(); stage != adaptive.SwitchHoldResumed && got != before {
		t.Errorf("the switch that Shutdown met went on: %v is active, want %v (the switch ends without making its incoming engine the running one)", got, before)
	}
	// The port is free: nothing of either engine still holds it.
	var lerr error
	for dl := time.Now().Add(2 * time.Second); time.Now().Before(dl); time.Sleep(20 * time.Millisecond) {
		var ln net.Listener
		if ln, lerr = net.Listen("tcp", addr); lerr == nil {
			_ = ln.Close()
			break
		}
	}
	if lerr != nil {
		t.Errorf("the port %s is still held after Start returned: %v", addr, lerr)
	}
}

// ---- from async_conn_revert_epoll_linux_test.go ----

// onEpollDispatchGoroutine reports whether the calling handler runs on an
// epoll connection's dispatch goroutine (a promoted connection) and not inline
// on the event loop. It reads the handler's own call stack: serveAsync is the
// frame every promoted connection's handler runs under. A test-only
// observation that changes nothing in the engine; the positive control in the
// test (the requests of the promoted phase must read true) fails loudly if the
// frame is ever renamed.
func onEpollDispatchGoroutine() bool {
	pcs := make([]uintptr, 128)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "epoll.(*Loop).serveAsync") {
			return true
		}
		if !more {
			return false
		}
	}
}

// revertKeepAlive sends one keep-alive GET to path on c and reads the whole
// response (the body is read to its Content-Length).
func revertKeepAlive(c net.Conn, br *bufio.Reader, path string) error {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path); err != nil {
		return err
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// TestEpollPromotedConnRevertsToInline is the epoll twin of the io_uring conn
// revert (celeris#364, PR #380): a conn that the route's promotion sent to its
// dispatch goroutine goes back to inline dispatch once that promotion has
// expired, and stops paying the hand-off.
//
// The handler sleeps 3 ms on its first call (a compare-and-swap, so exactly
// once), which is over adaptiveBlockingThreshold: the router promotes /slow at
// once, deterministically, and the conn's next request is handed to its
// dispatch goroutine. The router's own clock is stepped past
// adaptivePromoteTTL (stubNowNano), so the TTL is crossed without a sleep. The
// conn is then driven with a pause between its requests, which is what gives
// its dispatch goroutine an empty queue to revert at.
//
// Two things are asserted. Hand-off: after the expiry the requests end up
// running inline, which the handler tells from its own stack
// (onEpollDispatchGoroutine). AsyncPromotedConns: a reverted conn promotes
// again when the route does (a still-promoted conn never re-runs the inline
// gate, so the count would stay where it was).
//
// A run the runner stretches past adaptiveBlockingThreshold promotes the route
// again, legitimately (celeris#752); the route is then re-armed and the count
// of requests that must run inline starts over, so the test judges the conn,
// not the host. The count is a floor (greater than), never an exact figure.
func TestEpollPromotedConnRevertsToInline(t *testing.T) {
	now := stubNowNano(t)
	now.Store(1_000_000_000_000)

	s := New(Config{Engine: Epoll, AsyncHandlers: true, Workers: 2})
	var (
		slowOnce atomic.Bool // the one 3 ms call that promotes /slow
		slowNext atomic.Bool // the next call is slow again (the second promotion)
		onGo     atomic.Bool // the latest call ran on a dispatch goroutine
	)
	s.GET("/slow", func(c *Context) error {
		if slowOnce.CompareAndSwap(false, true) || slowNext.CompareAndSwap(true, false) {
			time.Sleep(3 * time.Millisecond) // > adaptiveBlockingThreshold
		}
		onGo.Store(onEpollDispatchGoroutine())
		return c.String(http.StatusOK, "ok")
	})
	if !s.router.adaptiveRoutes["/slow"] {
		t.Fatal("/slow must be an adaptive route under AsyncHandlers=true")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.StartWithListener(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	}()
	addr := waitServerStarted(t, s, done, 5*time.Second)

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	get := func(phase string) bool {
		t.Helper()
		if err := revertKeepAlive(c, br, "/slow"); err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		return onGo.Load()
	}
	promoted := func() uint64 { return s.EngineInfo().Metrics.AsyncPromotedConns }

	// The forcing request: runs inline, sleeps 3 ms, promotes the route.
	if get("forcing request") {
		t.Fatal("the first request must run inline, on the event loop")
	}
	if !s.router.isPromoted("/slow") {
		t.Fatal("a single 3 ms inline run must promote /slow at once")
	}
	// The conn is promoted by its next request, which the dispatch goroutine
	// serves, and stays on it while the route is promoted.
	for i := 0; i < 3; i++ {
		if !get("promoted phase") {
			t.Fatalf("promoted-phase request %d did not run on the dispatch goroutine "+
				"(positive control: onEpollDispatchGoroutine must read true here)", i)
		}
	}
	if got := promoted(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d after the promotion, want 1", got)
	}

	// The route's promotion expires: step the router's clock past the TTL,
	// with the conn's goroutine parked (see waitDispatchParked).
	waitDispatchParked(t)
	now.Add(int64(adaptivePromoteTTL) + int64(time.Second))
	if s.router.isPromoted("/slow") {
		t.Fatal("/slow must read un-promoted once the clock is past the TTL")
	}

	// Paced requests: the first gap lets the goroutine park with an empty queue
	// and revert the conn. Judged on a run of consecutive inline requests, so
	// the number of requests that the revert needs does not matter.
	const needInline, maxPaced = 10, 200
	inline, rearmed := 0, 0
	for i := 0; i < maxPaced && inline < needInline; i++ {
		time.Sleep(20 * time.Millisecond)
		if get("after expiry") {
			inline = 0
		} else {
			inline++
		}
		if s.router.isPromoted("/slow") {
			// A run the runner stretched promoted the route again (the only
			// slow call is the forcing one): re-arm it, as
			// TestAdaptiveImmediatePromote_Epoll does, and count again.
			rearmed++
			s.router.promoted.Delete("/slow")
			if v, ok := s.router.slowStreak.Load("/slow"); ok {
				v.(*atomic.Int32).Store(0)
			}
			inline = 0
		}
	}
	if inline < needInline {
		t.Errorf("%d consecutive inline requests not reached in %d paced requests after the route's expiry "+
			"(%d re-armed): the conn was still handed to its dispatch goroutine, want it reverted to inline",
			needInline, maxPaced, rearmed)
	}

	// The route is promoted again by a genuinely slow inline run (the revert
	// made the conn inline, so that run is the conn's own). The conn follows on
	// its next request: a promotion counted again, which a conn that never
	// reverted cannot make.
	base := promoted()
	slowNext.Store(true)
	if get("second slow run") && inline >= needInline {
		t.Error("the slow run after the revert ran on the dispatch goroutine, want inline")
	}
	if !s.router.isPromoted("/slow") {
		t.Fatal("the slow run must promote /slow again")
	}
	get("second promotion")
	if got := promoted(); got <= base {
		t.Errorf("AsyncPromotedConns = %d after the route promoted again, want more than %d (the reverted conn promotes again)", got, base)
	}
}

// ---- from async_conn_revert_slow_epoll_linux_test.go ----

// A handler that is slow on every call keeps paying the dispatch for as long as
// it is slow, and costs the loop what it always cost: the cases below put the
// revert against it, on a real router and a real epoll engine, with the
// router's clock stepped (stubNowNano) and never slept.

// slowRevertRig is a server whose /slow handler sleeps 3 ms on every call and
// records, per call, whether it ran on a dispatch goroutine. step, when it
// returns true for a call number, steps the router's clock past the TTL from
// inside that call (set at construction: the handler reads it).
type slowRevertRig struct {
	t     *testing.T
	s     *Server
	now   *atomic.Int64
	addr  string
	mu    sync.Mutex
	kinds []bool // per call, in order: ran on a dispatch goroutine
	step  func(call int) bool
}

func newSlowRevertRig(t *testing.T, step func(call int) bool) *slowRevertRig {
	t.Helper()
	r := &slowRevertRig{t: t, now: stubNowNano(t), step: step}
	r.now.Store(1_000_000_000_000)
	r.s = New(Config{Engine: Epoll, AsyncHandlers: true, Workers: 2})
	r.s.GET("/slow", func(c *Context) error {
		time.Sleep(3 * time.Millisecond) // > adaptiveBlockingThreshold, every call
		r.mu.Lock()
		r.kinds = append(r.kinds, onEpollDispatchGoroutine())
		call := len(r.kinds)
		r.mu.Unlock()
		if r.step != nil && r.step(call) {
			r.now.Add(int64(adaptivePromoteTTL) + int64(time.Second))
		}
		return c.String(http.StatusOK, "slow")
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- r.s.StartWithListener(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.s.Shutdown(ctx)
	})
	r.addr = waitServerStarted(t, r.s, done, 5*time.Second)
	return r
}

type slowRevertConn struct {
	c  net.Conn
	br *bufio.Reader
}

func (r *slowRevertRig) dial() *slowRevertConn {
	r.t.Helper()
	c, err := net.DialTimeout("tcp", r.addr, 2*time.Second)
	if err != nil {
		r.t.Fatalf("dial: %v", err)
	}
	r.t.Cleanup(func() { _ = c.Close() })
	return &slowRevertConn{c: c, br: bufio.NewReader(c)}
}

// get sends one request and returns the call number it was served as.
func (r *slowRevertRig) get(c *slowRevertConn) int {
	r.t.Helper()
	if err := revertKeepAlive(c.c, c.br, "/slow"); err != nil {
		r.t.Fatalf("GET /slow: %v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.kinds)
}

func (r *slowRevertRig) onGoroutine(call int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.kinds[call-1]
}

// waitNoDispatchGoroutine waits until no epoll dispatch goroutine is alive,
// read from the goroutine dump: serveAsync is on the stack of every one.
func waitNoDispatchGoroutine(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for dl := time.Now().Add(10 * time.Second); ; {
		n := runtime.Stack(buf, true)
		if !strings.Contains(string(buf[:n]), "epoll.(*Loop).serveAsync") {
			return
		}
		if time.Now().After(dl) {
			t.Fatal("the dispatch goroutine did not exit: the conn did not revert")
		}
		time.Sleep(time.Millisecond)
	}
}

// waitDispatchParked waits until an epoll dispatch goroutine is alive and
// parked in the condition variable of its park loop, read from the goroutine
// dump. The response of a request is written before the goroutine reaches its
// park: a clock stepped in that gap is read by the park's revert decision, which
// a test of an idle expiry must not have happen.
func waitDispatchParked(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for dl := time.Now().Add(10 * time.Second); ; {
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(g, "epoll.(*Loop).serveAsync") && strings.Contains(g, "sync.Cond.Wait") {
				return
			}
		}
		if time.Now().After(dl) {
			t.Fatal("no dispatch goroutine parked")
		}
		time.Sleep(time.Millisecond)
	}
}

func (r *slowRevertRig) promotions() uint64 { return r.s.EngineInfo().Metrics.AsyncPromotedConns }

// TestEpollSlowHandlerRevertsAndIsPromotedAgain: the TTL expires while a
// request of a promoted conn is in the handler (a request that began while the
// route was promoted, so it was not timed). The conn reverts at its park; its
// next request runs inline, is over 2 ms, and promotes the route again, as the
// first slow run did; the conn follows on its next request, and a conn that
// comes after follows on its first. This is the whole cost of the revert for a
// handler that is slow on every call: one slow inline run on the loop, once per
// expiry that catches a request in flight.
func TestEpollSlowHandlerRevertsAndIsPromotedAgain(t *testing.T) {
	r := newSlowRevertRig(t, func(call int) bool { return call == 3 }) // expires inside the third call
	a := r.dial()

	if call := r.get(a); r.onGoroutine(call) {
		t.Fatal("the first request must run inline")
	}
	if !r.s.router.isPromoted("/slow") {
		t.Fatal("the first slow run must promote /slow")
	}
	for i := 0; i < 2; i++ { // the second promotes the conn, the third expires the route inside its handler
		if call := r.get(a); !r.onGoroutine(call) {
			t.Fatalf("call %d must run on the dispatch goroutine (positive control)", call)
		}
	}
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want 1", got)
	}
	if r.s.router.isPromoted("/slow") {
		t.Fatal("/slow must read expired after the clock step")
	}

	// The conn has reverted at its park: the next request is inline, slow, and
	// promotes the route again. Wait until the goroutine has gone: it leaves
	// at the revert, and only conn a is promoted.
	waitNoDispatchGoroutine(t)
	call := r.get(a)
	if r.onGoroutine(call) {
		t.Fatal("after the revert the conn's request still ran on the dispatch goroutine")
	}
	if !r.s.router.isPromoted("/slow") {
		t.Fatal("the slow inline run must promote /slow again")
	}
	// Followed by the conn, on its next request (a promotion counted again).
	if call := r.get(a); !r.onGoroutine(call) {
		t.Fatal("the reverted conn did not follow the route's promotion back to its goroutine")
	}
	if got := r.promotions(); got != 2 {
		t.Fatalf("AsyncPromotedConns = %d after the re-promotion, want 2", got)
	}
	// And a conn that comes after follows on its first request.
	b := r.dial()
	if call := r.get(b); !r.onGoroutine(call) {
		t.Fatal("a conn that comes after the re-promotion did not follow it")
	}
	if got := r.promotions(); got != 3 {
		t.Fatalf("AsyncPromotedConns = %d after a new conn, want 3", got)
	}
}

// TestEpollSlowHandlerDoesNotFlapWhenTheTTLExpiresIdle: the TTL expires while a
// promoted conn is idle. The conn's next request runs on its goroutine, which
// times it (the route is learning again, on whichever thread it runs), finds it
// slow, and promotes the route before the park: the goroutine finds the route
// promoted and does not revert. No inline run, no flap: a handler that is slow
// on every call is not charged a slow run on the loop by the expiry.
func TestEpollSlowHandlerDoesNotFlapWhenTheTTLExpiresIdle(t *testing.T) {
	r := newSlowRevertRig(t, nil)
	a := r.dial()
	r.get(a)
	r.get(a) // promotes the conn
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want 1", got)
	}
	waitDispatchParked(t)
	r.now.Add(int64(adaptivePromoteTTL) + int64(time.Second)) // idle: expires between requests
	for i := 0; i < 5; i++ {
		time.Sleep(20 * time.Millisecond)
		call := r.get(a)
		if !r.onGoroutine(call) {
			t.Fatalf("call %d ran inline: the conn reverted although the route was promoted again", call)
		}
		if !r.s.router.isPromoted("/slow") {
			t.Fatalf("call %d: /slow must be promoted again by the goroutine's timed run", call)
		}
	}
	if got := r.promotions(); got != 1 {
		t.Fatalf("AsyncPromotedConns = %d, want 1: the conn must not have flapped", got)
	}
}

// ---- from async_promote_integration_linux_test.go ----

// TestAdaptiveImmediatePromote_Epoll verifies improvement #3 end-to-end on the
// real epoll engine (which runs HandleStream's inline timing): under
// AsyncHandlers=true, an UNMARKED route whose handler blocks for longer than
// adaptiveBlockingThreshold is promoted to async dispatch on the FIRST request,
// not after adaptivePromoteStreak (8) of them. A fast route must NOT promote
// on its fast runs.
//
// celeris#752: the fast-route bar used to be absolute. Any /ping run that the
// runner stretched past adaptiveBlockingThreshold (2 ms; one descheduling under
// -race plus coverage on a 4-vCPU hosted runner) promoted /ping, and the test
// failed with the router doing exactly what it should. The fast arm now times
// every /ping run inside the handler and judges each promotion against those
// runs: a promotion that follows a run measured over the bar is the runner's
// doing (counted, the route re-armed, not a failure); a promotion with no
// slow run behind it is the router promoting a fast route, and more than
// ping752MaxUnexplained of those in ping752Runs runs fails.
func TestAdaptiveImmediatePromote_Epoll(t *testing.T) {
	s := New(Config{Engine: Epoll, AsyncHandlers: true})
	var pingRun atomic.Int64    // 1-based index of the /ping run in flight
	var pingLastNs atomic.Int64 // in-handler duration of the latest /ping run
	forceSlowEvery := ping752ForceSlowEvery()
	s.GET("/ping", func(c *Context) error {
		start := time.Now()
		if n := pingRun.Add(1); forceSlowEvery > 0 && n%int64(forceSlowEvery) == 0 {
			time.Sleep(3 * time.Millisecond) // CELERIS_752_FORCE_SLOW_EVERY: a run the runner stretched
		}
		err := c.String(http.StatusOK, "ok")
		pingLastNs.Store(int64(time.Since(start)))
		return err
	})
	s.GET("/slow", func(c *Context) error {
		time.Sleep(3 * time.Millisecond) // > adaptiveBlockingThreshold (2ms)
		return c.String(http.StatusOK, "slow")
	})
	if !s.router.adaptiveRoutes["/slow"] || !s.router.adaptiveRoutes["/ping"] {
		t.Fatal("both routes must be adaptive under AsyncHandlers=true")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.StartWithListener(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	}()

	// Readiness by a TCP dial of the engine's own address, which touches no
	// route (so /slow is untouched until our 1 probe), and which fails at
	// once with Start's error if Start returns first (celeris#706).
	base := "http://" + waitServerStarted(t, s, done, 5*time.Second)
	client := &http.Client{Timeout: 10 * time.Second}

	if s.router.isPromoted("/slow") {
		t.Fatal("/slow must not be promoted before any request to it")
	}
	// Exactly ONE request to the blocking route.
	resp, err := client.Get(base + "/slow")
	if err != nil {
		t.Fatalf("GET /slow: %v", err)
	}
	_ = resp.Body.Close()

	if !s.router.isPromoted("/slow") {
		t.Fatal("#3: a single >2ms inline run must promote /slow immediately (got not-promoted)")
	}
	// Cross-route: the /slow promotion must not promote /ping, which has not
	// run once yet, so no timing can explain it.
	if s.router.isPromoted("/ping") {
		t.Fatal("/ping (fast) must not be promoted by a /slow run: it has not run yet")
	}

	// The fast arm. After each /ping response the route's promotion state is
	// read; a promotion is EXPLAINED when a run since the last re-arm was
	// measured, inside the handler, over ping752BlockingBar, or the
	// last ping752Streak runs were all over ping752StreakBar
	// (the streak path). The handler's span is inside the router's, so an
	// explained promotion is one the router was right to make. Either way the
	// route is re-armed (promotion cleared) so the next run is timed again.
	var (
		maxSinceArm      time.Duration
		slowStreak       int
		explained        int
		unexplained      int
		slowRuns         int
		maxRun           time.Duration
		unexplainedFirst = -1
	)
	for i := 1; i <= ping752Runs; i++ {
		resp, err := client.Get(base + "/ping")
		if err != nil {
			t.Fatalf("GET /ping run %d: %v", i, err)
		}
		_ = resp.Body.Close()
		d := time.Duration(pingLastNs.Load())
		maxRun = max(maxRun, d)
		maxSinceArm = max(maxSinceArm, d)
		if d > ping752BlockingBar {
			slowRuns++
		}
		if d > ping752StreakBar {
			slowStreak++
		} else {
			slowStreak = 0
		}
		if !s.router.isPromoted("/ping") {
			continue
		}
		if maxSinceArm > ping752BlockingBar || slowStreak >= ping752Streak {
			explained++
		} else {
			unexplained++
			if unexplainedFirst < 0 {
				unexplainedFirst = i
			}
		}
		s.router.promoted.Delete("/ping")
		if v, ok := s.router.slowStreak.Load("/ping"); ok {
			v.(*atomic.Int32).Store(0)
		}
		maxSinceArm, slowStreak = 0, 0
	}
	t.Logf("RESULT752 runs=%d slow_runs=%d max_run=%s promotions_explained=%d promotions_unexplained=%d first_unexplained_run=%d bar_unexplained<=%d force_slow_every=%d",
		ping752Runs, slowRuns, maxRun, explained, unexplained, unexplainedFirst, ping752MaxUnexplained, forceSlowEvery)
	if unexplained > ping752MaxUnexplained {
		t.Fatalf("/ping (fast) was promoted %d times in %d runs with no run measured over %s (nor %d consecutive over %s) behind the promotion, first after run %d: the router is promoting a fast route",
			unexplained, ping752Runs, ping752BlockingBar, ping752Streak, ping752StreakBar, unexplainedFirst)
	}
}

// The bars the fast arm judges a promotion against are the router's
// documented contract (handler.go: adaptiveBlockingThreshold = 2 ms,
// adaptivePromoteThreshold = 300 us, adaptivePromoteStreak = 8), written out
// here rather than read from those constants: a router whose bar drifted
// (to 0, say) would otherwise explain its own wrong promotions. A deliberate
// change of a bar in handler.go changes these with it, as it does the 3 ms
// /slow sleep above.
const (
	ping752BlockingBar = 2 * time.Millisecond
	ping752StreakBar   = 300 * time.Microsecond
	ping752Streak      = 8
)

// ping752Runs is how many /ping runs the fast arm judges. A router that
// promotes fast runs promotes on (nearly) every one of them once re-armed,
// or once per ping752Streak runs on the streak path (8 of 64).
const ping752Runs = 64

// ping752MaxUnexplained is the number of promotions with no measured slow run
// behind them that the fast arm tolerates. The handler's span is inside the
// router's, so a descheduling in the few instructions between the router's
// clock read and the handler's can stretch the router's span alone; that
// needs a > 2 ms stall in a sub-microsecond window, and two of them in one
// test is far below the rates the defects above produce (64 and 8).
const ping752MaxUnexplained = 2

// ping752ForceSlowEvery reads CELERIS_752_FORCE_SLOW_EVERY: a diagnostic
// override that makes every k-th /ping run sleep 3 ms, i.e. the runner
// stretching a run past the bar, to show the arm does not fail on it.
func ping752ForceSlowEvery() int {
	k, _ := strconv.Atoi(os.Getenv("CELERIS_752_FORCE_SLOW_EVERY"))
	return k
}

// ---- from pause_accept_adaptive_linux_test.go ----

// The default engine on Linux is Adaptive, and PauseAccept and ResumeAccept
// work on it: they used to return ErrAcceptControlNotSupported.
func TestPauseAcceptDefaultEngine(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", Workers: 2, DisableDeferAccept: true})
	s.GET("/ping", func(c *Context) error { return c.String(http.StatusOK, "ok") })
	ctx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() { startErr <- s.StartWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer scancel()
		_ = s.Shutdown(sctx)
		select {
		case <-startErr:
		case <-time.After(15 * time.Second):
			t.Error("Start did not return after the shutdown")
		}
	})

	var addr string
	for dl := time.Now().Add(15 * time.Second); addr == ""; time.Sleep(10 * time.Millisecond) {
		if a := s.Addr(); a != nil {
			addr = a.String()
		}
		select {
		case err := <-startErr:
			t.Fatalf("server did not start: %v", err)
		default:
		}
		if time.Now().After(dl) {
			t.Fatal("server did not bind")
		}
	}
	if info := s.EngineInfo(); info == nil || info.Type != Adaptive {
		t.Fatalf("engine = %v, want adaptive (the Linux default)", info)
	}

	get := func(c net.Conn, br *bufio.Reader) error {
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write([]byte("GET /ping HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			return err
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "ok" {
			return errors.New("unexpected response: " + resp.Status + " " + string(body))
		}
		return nil
	}
	fresh := func() error {
		c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		return get(c, bufio.NewReader(c))
	}
	served := func(when string) {
		t.Helper()
		var err error
		for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(25 * time.Millisecond) {
			if err = fresh(); err == nil {
				return
			}
		}
		t.Fatalf("%s: a new connection was not served: %v", when, err)
	}

	served("before the pause")
	open, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Close() }()
	openR := bufio.NewReader(open)
	if err := get(open, openR); err != nil {
		t.Fatalf("keep-alive connection: %v", err)
	}

	if err := s.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept without a pause: %v", err)
	}
	served("after a resume without a pause")

	for i := range 2 { // a second pause is a no-op
		if err := s.PauseAccept(); err != nil {
			t.Fatalf("PauseAccept #%d: %v", i+1, err)
		}
	}
	if err := fresh(); err == nil {
		t.Fatal("a new connection was served while accepting is paused")
	}
	if err := get(open, openR); err != nil {
		t.Fatalf("a connection that was open before the pause was not served during it: %v", err)
	}

	if err := s.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	served("after the resume")
	if err := get(open, openR); err != nil {
		t.Fatalf("a connection that was open before the pause was not served after the resume: %v", err)
	}
}

// Pause and Resume from several goroutines on the default engine, under -race:
// no deadlock, and the last Resume serves again.
func TestPauseAcceptDefaultEngineConcurrent(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", Workers: 2, DisableDeferAccept: true})
	s.GET("/ping", func(c *Context) error { return c.String(http.StatusOK, "ok") })
	ctx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() { startErr <- s.StartWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer scancel()
		_ = s.Shutdown(sctx)
		<-startErr
	})
	var addr string
	for dl := time.Now().Add(15 * time.Second); addr == ""; time.Sleep(10 * time.Millisecond) {
		if a := s.Addr(); a != nil {
			addr = a.String()
		}
		if time.Now().After(dl) {
			t.Fatal("server did not bind")
		}
	}

	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for range 3 {
				if err := s.PauseAccept(); err != nil {
					t.Errorf("PauseAccept: %v", err)
					return
				}
				if err := s.ResumeAccept(); err != nil {
					t.Errorf("ResumeAccept: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	if err := s.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	var err error
	for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(25 * time.Millisecond) {
		var resp *http.Response
		resp, err = (&http.Client{Timeout: time.Second}).Get("http://" + addr + "/ping")
		if err == nil {
			_ = resp.Body.Close()
			return
		}
	}
	t.Fatalf("no connection was served after the concurrent pauses and resumes: %v", err)
}

// ---- from router_sibling_async_epoll_linux_test.go ----

// A route marked Async keeps running off the event loop when a sibling that
// shares its path prefix is registered afterwards, on the real epoll engine:
// while eight requests to the slow route are in flight, a request to a
// third route is answered at once. With the mark lost, the slow handlers hold
// the two workers and the quick request waits for them.
func TestSiblingRegistrationKeepsAsyncEpoll(t *testing.T) {
	const slow = 600 * time.Millisecond
	for _, order := range []string{"async then sibling", "sibling then async"} {
		t.Run(order, func(t *testing.T) {
			// The engine picks the port itself (port 0): it holds the number it
			// is given until its loops listen, so no other server of the
			// runner can take it. A listener picked here and handed to
			// StartWithListener would be closed and its number free until the
			// loops bind again.
			s := New(Config{Addr: "127.0.0.1:0", Engine: Epoll, Workers: 2})
			block := func(c *Context) error {
				time.Sleep(slow)
				return c.NoContent(204)
			}
			quick := func(c *Context) error { return c.NoContent(204) }
			if order == "async then sibling" {
				s.GET("/u/:id/profile", block).Async()
				s.GET("/u/:id/projects", quick)
			} else {
				r := s.GET("/u/:id/profile", block)
				s.GET("/u/:id/projects", quick)
				r.Async()
			}
			s.GET("/quick", quick)

			done := make(chan error, 1)
			go func() { done <- s.Start() }()
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = s.Shutdown(ctx)
			}()
			addr := waitServerStarted(t, s, done, 5*time.Second)

			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
					if resp, err := c.Get("http://" + addr + "/u/1/profile"); err == nil {
						_ = resp.Body.Close()
					}
				})
			}
			time.Sleep(100 * time.Millisecond)
			c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
			var worst time.Duration
			for range 8 {
				start := time.Now()
				resp, err := c.Get("http://" + addr + "/quick")
				if err != nil {
					t.Fatalf("GET /quick: %v", err)
				}
				_ = resp.Body.Close()
				worst = max(worst, time.Since(start))
			}
			wg.Wait()
			if worst > slow/2 {
				t.Errorf("a request to /quick waited %v behind the slow route: the route's Async mark was lost", worst)
			}
		})
	}
}
