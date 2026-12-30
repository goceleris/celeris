//go:build linux

package adaptive

import (
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

// The switch back to epoll waits for a sustained idle (idleWindow). These tests
// drive the controller with the mock engines' own cumulative counters, because
// idle is read from RequestCount, BytesRead and BytesWritten summed over BOTH
// sub-engines, not from the telemetry snapshot.

const testIdleWindow = 60 * time.Second

// newIdleWindowController returns an engine whose active engine is io_uring,
// with the idle window on at its production value and the load low.
func newIdleWindowController(t *testing.T) (*Engine, *syntheticSampler, *mockEngine, *mockEngine) {
	t.Helper()
	e, sampler := newAdaptiveStartingOnIOUring(t)
	e.ctrl.idleWindow = testIdleWindow
	e.ctrl.idleMaxRequestsPerSec = idleMaxRequestsPerSec
	e.ctrl.idleMaxBytesPerSec = idleMaxBytesPerSec
	sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 0})
	active := e.ctrl.primary.(*mockEngine)
	standby := e.ctrl.secondary.(*mockEngine)
	return e, sampler, active, standby
}

// addActivity grows the cumulative counters of m by reqs requests and bytes
// bytes (half read, half written).
func addActivity(m *mockEngine, reqs, bytes uint64) {
	met := m.Metrics()
	met.RequestCount += reqs
	met.BytesRead += bytes / 2
	met.BytesWritten += bytes - bytes/2
	m.SetMetrics(met)
}

// run evaluates once a second from t0 for secs seconds, calling step(i) before
// each tick so a test can add activity, and returns the first tick (seconds
// after t0) that recommended a switch, or -1.
func run(e *Engine, t0 time.Time, secs int, step func(i int)) int {
	for i := 0; i <= secs; i++ {
		if step != nil {
			step(i)
		}
		if e.ctrl.evaluate(t0.Add(time.Duration(i)*time.Second), false) {
			return i
		}
	}
	return -1
}

// The goal's first case: a gap of the harness (5 s), and a long quiet that is
// still short of the window, never send the server back.
func TestIdleWindowHoldsThroughAShortGap(t *testing.T) {
	e, _, _, _ := newIdleWindowController(t)
	if got := run(e, time.Now(), 50, nil); got != -1 {
		t.Fatalf("switched back after %d s of idle, window is %v", got, testIdleWindow)
	}
}

// After a real, sustained idle the switch back fires, once the window is full.
func TestIdleWindowSwitchesBackAfterTheWindow(t *testing.T) {
	e, _, _, _ := newIdleWindowController(t)
	got := run(e, time.Now(), 120, nil)
	if got < int(testIdleWindow/time.Second) || got > int(testIdleWindow/time.Second)+2 {
		t.Fatalf("switch back at %d s, want the window (%v) to the second tick after it", got, testIdleWindow)
	}
}

// Activity after 50 s of idle (above the floor) restarts the window.
func TestIdleWindowIsRestartedByActivity(t *testing.T) {
	e, _, active, _ := newIdleWindowController(t)
	got := run(e, time.Now(), 200, func(i int) {
		if i == 50 {
			addActivity(active, 5000, 5000*600)
		}
	})
	if got == -1 {
		t.Fatal("no switch back although the load ended at 50 s and the window is 60 s")
	}
	if got < 50+int(testIdleWindow/time.Second) {
		t.Fatalf("switched back at %d s: activity at 50 s must restart the window", got)
	}
}

// A health check or probe (1 request every 5 s, a few hundred bytes) counts as
// idle: the switch back still comes at the window.
func TestIdleWindowCountsAProbeAsIdle(t *testing.T) {
	e, _, active, _ := newIdleWindowController(t)
	got := run(e, time.Now(), 120, func(i int) {
		if i%5 == 0 {
			addActivity(active, 1, 400)
		}
	})
	if got < 60 || got > 62 {
		t.Fatalf("probe every 5 s: switch back at %d s, want about 60", got)
	}
}

// Load above the floor (here 2 requests a second) is never idle.
func TestIdleWindowLoadAboveTheFloorIsNeverIdle(t *testing.T) {
	e, _, active, _ := newIdleWindowController(t)
	if got := run(e, time.Now(), 600, func(int) { addActivity(active, 2, 800) }); got != -1 {
		t.Fatalf("switched back at %d s under 2 requests a second", got)
	}
}

// A busy WebSocket or SSE connection sends bytes and no request: the bytes keep
// the window shut.
func TestIdleWindowBusyStreamBytesAreNotIdle(t *testing.T) {
	e, _, active, _ := newIdleWindowController(t)
	if got := run(e, time.Now(), 600, func(int) { addActivity(active, 0, 100<<10) }); got != -1 {
		t.Fatalf("switched back at %d s while a stream moved 100 KiB a second", got)
	}
}

// A stream under the byte floor is idle, and the switch back does not wait for
// a connection to close: an open, quiet WebSocket never blocks it.
func TestIdleWindowQuietStreamDoesNotBlock(t *testing.T) {
	e, _, active, _ := newIdleWindowController(t)
	got := run(e, time.Now(), 120, func(i int) {
		if i%10 == 0 {
			addActivity(active, 0, 2<<10)
		}
	})
	if got < 60 || got > 62 {
		t.Fatalf("quiet stream: switch back at %d s, want about 60", got)
	}
}

// Keep-alives still on the standby after an up switch are served by it: its
// counters count as activity.
func TestIdleWindowSumsBothEngines(t *testing.T) {
	e, _, _, standby := newIdleWindowController(t)
	if got := run(e, time.Now(), 600, func(int) { addActivity(standby, 50, 50*600) }); got != -1 {
		t.Fatalf("switched back at %d s while the standby served 50 requests a second", got)
	}
}

// 12 to 24 connections per loop is the hysteresis zone: idle there does not send
// the server back, as before.
func TestIdleWindowNeedsFewConnections(t *testing.T) {
	e, sampler, _, _ := newIdleWindowController(t)
	sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 16})
	if got := run(e, time.Now(), 300, nil); got != -1 {
		t.Fatalf("switched back at %d s with 16 connections per loop", got)
	}
}

// A switch restarts the window: counting does not carry over a switch.
func TestIdleWindowRestartsAtASwitch(t *testing.T) {
	e, _, _, _ := newIdleWindowController(t)
	t0 := time.Now()
	run(e, t0, 30, nil)
	e.ctrl.recordSwitch(t0.Add(30 * time.Second))
	e.ctrl.recordSwitch(t0.Add(31 * time.Second)) // back on io_uring
	if e.ctrl.state.idleOK {
		t.Fatal("recordSwitch must reset the idle baseline")
	}
	got := run(e, t0.Add(32*time.Second), 90, nil)
	if got < 60 {
		t.Fatalf("switch back %d s after a switch: the window must run from the switch", got)
	}
}

// A lazy standby slot is nil until the first up switch builds it; reading the
// counters must not panic.
func TestIdleWindowNilStandby(t *testing.T) {
	e, _, _, _ := newIdleWindowController(t)
	e.ctrl.secondary = nil
	if got := run(e, time.Now(), 20, nil); got != -1 {
		t.Fatalf("switched back at %d s", got)
	}
}

// The error-rate safety revert is not held by the window.
func TestIdleWindowDoesNotHoldTheErrorRevert(t *testing.T) {
	e, sampler, _, _ := newIdleWindowController(t)
	sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 40, ErrorRate: 0.10})
	if !e.ctrl.evaluate(time.Now(), false) {
		t.Fatal("expected the error-rate safety revert at once")
	}
}

// The window is off (today's two low ticks) where it is zero: the unit-test
// default. TestRevertOnLowLoad covers the behaviour; this pins the default.
func TestIdleWindowDefaultsOffInTheFixture(t *testing.T) {
	e, _ := newAdaptiveStartingOnIOUring(t)
	if e.ctrl.idleWindow != 0 {
		t.Fatalf("newController idleWindow = %v, want 0 (New sets the production value)", e.ctrl.idleWindow)
	}
}
