//go:build linux

package adaptive

import (
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

// celeris#886 item 30 (2): the thresholds of the controller (up 24 sustained
// over two ticks, fast path 48) are conns per loop THE ACTIVE ENGINE STARTED, so
// the connection count at which an epoll-start adaptive engine promotes new
// connections to io_uring follows the loop count: 2/3 of it on a big.LITTLE host
// that starts 8 loops where a host of alike CPUs starts 12. The tests drive the
// real liveSampler through ctrl.evaluate, so the divisor under test is the one
// production uses.

// ticksToSwitch886 runs a controller with epoll active, `loops` loops started
// and `conns` open connections for up to maxTicks one-second ticks and returns
// the 1-based tick of the first switch recommendation, 0 for none.
func ticksToSwitch886(loops int, conns int64, maxTicks int) int {
	epoll, iou := newMockEngine(engine.Epoll), newMockEngine(engine.IOUring)
	epoll.SetMetrics(engine.EngineMetrics{Workers: loops, ActiveConnections: conns})
	c := newController(epoll, iou, newLiveSampler(nil), testLogger())
	c.cooldown = 0
	t0 := time.Now()
	for i := 0; i < maxTicks; i++ {
		if c.evaluate(t0.Add(time.Duration(i)*time.Second), false) {
			return i + 1
		}
	}
	return 0
}

// TestControllerSwitchPointFollowsTheStartedLoops886: the switch points of
// the constants as they stand, per loop count: 24 and 48 conns per loop.
func TestControllerSwitchPointFollowsTheStartedLoops886(t *testing.T) {
	for _, tc := range []struct {
		name          string
		loops         int
		sustain, fast int64 // connections at 24 and at 48 per loop
	}{
		{"msr1, 8 of 12 CPUs", 8, 192, 384},
		{"12 alike CPUs", 12, 288, 576},
		{"msa2, 16 alike CPUs", 16, 384, 768},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, c := range []struct {
				conns int64
				want  int // tick of the first recommendation, 0 = never
				why   string
			}{
				{tc.sustain - 1, 0, "just under the up threshold"},
				{tc.sustain, 2, "at the up threshold: sustained over two ticks"},
				{tc.fast - 1, 2, "just under the fast path: still sustained, not immediate"},
				{tc.fast, 1, "at the fast path: one tick"},
			} {
				if got := ticksToSwitch886(tc.loops, c.conns, 6); got != c.want {
					t.Errorf("%d loops, %d connections (%s): first recommendation at tick %d, want %d",
						tc.loops, c.conns, c.why, got, c.want)
				}
			}
		})
	}
}

// TestControllerSameLoadSwitchesEarlierOnFewerLoops886 is the box's sentence:
// the same 192 connections promote at 8 loops and do not at 12 or 16 (the
// 8-loop switch points, 192 and 384, are 2/3 of the 12-loop ones, 288 and 576).
func TestControllerSameLoadSwitchesEarlierOnFewerLoops886(t *testing.T) {
	if got := ticksToSwitch886(8, 192, 6); got != 2 {
		t.Errorf("192 connections on 8 loops: tick %d, want 2", got)
	}
	for _, loops := range []int{12, 16} {
		if got := ticksToSwitch886(loops, 192, 6); got != 0 {
			t.Errorf("192 connections on %d loops: tick %d, want none", loops, got)
		}
	}
}
