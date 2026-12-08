//go:build linux

package epoll

import (
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/resource"
)

// celeris#1194, celeris#1197. The sweep timer ticks every 25 ms on every loop,
// and a tick is an event of the epoll_wait it ends. It counts as activity like
// any other event and restarts the adaptive backoff of the wait
// (adaptiveTimeoutMs): after each tick an idle loop waits 1 ms again, ten rounds,
// then 2 ms until the next tick, and never reaches the 4 ms of its longest tier.
// That is about 650 wakeups a second. With a tick-only round counted as idle
// (celeris#1197) it was about 230, and an arm64 epoll server under load
// delivered fewer events.
//
// The sweep runs on the loop's thread right at the tick, before the round is
// counted, so the counter it sees is the idle rounds since the last tick: a few
// (about 15 to 17) when each tick starts the backoff over, hundreds when the
// loop settles into its longest wait (above 100 rounds).
func TestSweepTickRestartsTheIdleBackoff1194(t *testing.T) {
	var (
		mu     sync.Mutex
		most   = map[*Loop]uint32{}
		sweeps = map[*Loop]int{}
	)
	hook := func(l *Loop) {
		mu.Lock()
		if l.consecutiveEmpty > most[l] {
			most[l] = l.consecutiveEmpty
		}
		sweeps[l]++
		mu.Unlock()
	}
	testHookCheckTimeouts.Store(&hook)
	t.Cleanup(func() { testHookCheckTimeouts.Store(nil) })

	eng, _, _ := start1194(t, func(c *resource.Config) { c.ReadHeaderTimeout = 0 })
	time.Sleep(1500 * time.Millisecond)

	for i := 0; i < eng.NumWorkers(); i++ {
		l := eng.WorkerLoop(i).(*Loop)
		mu.Lock()
		got, n := most[l], sweeps[l]
		mu.Unlock()
		t.Logf("loop %d: at most %d idle rounds in a row at a tick of the sweep timer, %d sweeps in 1.5 s", i, got, n)
		if n < 20 {
			t.Errorf("loop %d: %d sweeps in 1.5 s, want at least 20 (the timer ticks every 25 ms): the sweep hook did not run, so the count says nothing", i, n)
		}
		if got > 50 {
			t.Errorf("loop %d: %d idle rounds in a row at a tick, want at most 50: the tick of the sweep timer does not start the backoff of an idle loop over", i, got)
		}
		if got < idleEmpties1381 {
			t.Errorf("loop %d: at most %d idle rounds at a tick, want at least %d: an idle loop waits for something between two ticks", i, got, idleEmpties1381)
		}
	}
}
