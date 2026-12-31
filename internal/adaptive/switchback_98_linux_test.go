//go:build linux

package adaptive

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// Item 98, the switch back to epoll in production: the flag that turns it on,
// and the hold for an io_uring engine with no async-cancel answer.

// cancelMock98 is a mock io_uring sub-engine that answers the async-cancel
// accessor (iouring.Engine.AsyncCancelFlags).
type cancelMock98 struct {
	*mockEngine
	flags bool
}

func (m *cancelMock98) AsyncCancelFlags() bool { return m.flags }

func newCancelMock98(flags bool) *cancelMock98 {
	return &cancelMock98{mockEngine: newMockEngine(engine.IOUring), flags: flags}
}

// TestNewTurnsTheSwitchBackOn98: New sets loadDownRevert true for every start
// engine and protocol, on the host that runs it (an io_uring that is not
// viable here only turns connSwitchEnabled off, and the test says so). The
// scope, which is the epoll-start path, is connSwitchEnabled's and is pinned by
// TestSwitchBackScopeIsConnSwitchEnabled98.
func TestNewTurnsTheSwitchBackOn98(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start string
		proto engine.Protocol
	}{
		{"default-h1", "", engine.HTTP1},
		{"default-auto", "", engine.Auto},
		{"default-h2c", "", engine.H2C},
		{"iouring-start-h1", "iouring", engine.HTTP1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CELERIS_ADAPTIVE_START", tc.start)
			var logs bytes.Buffer
			cfg := resource.Config{
				Addr:     "127.0.0.1:0",
				Protocol: tc.proto,
				Logger:   slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})),
			}
			e, err := New(cfg, noopHandler{}, nil)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			// Release what New built (its start engine) the way a server does.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = e.Listen(ctx)

			if !e.ctrl.loadDownRevert {
				t.Error("New left loadDownRevert false: the switch back to epoll is off in production")
			}
			if e.ctrl.idleWindow != defaultIdleWindow || e.ctrl.idleMaxRequestsPerSec != 1 || e.ctrl.idleMaxBytesPerSec != 16<<10 {
				t.Errorf("New left the idle window at %v (%v req/s, %v B/s), want %v (1 req/s, 16 KiB/s)",
					e.ctrl.idleWindow, e.ctrl.idleMaxRequestsPerSec, e.ctrl.idleMaxBytesPerSec, defaultIdleWindow)
			}
			c := e.ctrl
			if c.genericUpThreshold != 12 || c.post4kUpThreshold != 1.9 || c.churnUpThreshold != 2 || c.shapeRPSFloor != 1000 ||
				c.post4kMinReadBytes != 2048 || c.churnMaxReqsPerConn != 2 || c.upThreshold != 24 || c.highWatermark != 48 {
				t.Errorf("New left the shape table at generic %v post-4k %v churn %v floor %v read %v reqs/conn %v (up %v fast %v), want 12 1.9 2 1000 2048 2 (24 48)",
					c.genericUpThreshold, c.post4kUpThreshold, c.churnUpThreshold, c.shapeRPSFloor, c.post4kMinReadBytes, c.churnMaxReqsPerConn, c.upThreshold, c.highWatermark)
			}
			t.Logf("start=%v connSwitchEnabled=%v loadDownRevert=%v", e.startType, e.ctrl.connSwitchEnabled, e.ctrl.loadDownRevert)
			// The load-driven switches belong to a server that starts on epoll and
			// is not h2c. Where io_uring cannot be built the start falls back to
			// epoll, and only the line above is recorded for that case.
			if (tc.proto == engine.H2C || e.startType == engine.IOUring) && e.ctrl.connSwitchEnabled {
				t.Errorf("start=%v protocol=%v: connSwitchEnabled is true, want false", e.startType, tc.proto)
			}
		})
	}
}

// TestSwitchBackScopeIsConnSwitchEnabled98: with loadDownRevert on, as New
// leaves it, the switch back runs only where connSwitchEnabled is on (the
// epoll-start path with io_uring viable and a non-h2c protocol). An
// io_uring-start controller (connSwitchEnabled false) never recommends it,
// whatever the load, and its error-revert still does.
func TestSwitchBackScopeIsConnSwitchEnabled98(t *testing.T) {
	now := time.Now()
	for _, enabled := range []bool{true, false} {
		c, sampler := newCtrlIOUringActive()
		c.loadDownRevert = true
		c.connSwitchEnabled = enabled
		sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 2})
		fired := false
		for i := range 4 {
			fired = fired || c.evaluate(now.Add(time.Duration(i)*time.Second), false)
		}
		if fired != enabled {
			t.Errorf("connSwitchEnabled=%v, load 2 per loop for four ticks: switch back recommended = %v, want %v", enabled, fired, enabled)
		}
	}
	c, sampler := newCtrlIOUringActive()
	c.loadDownRevert = true
	c.connSwitchEnabled = false
	sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 2, ErrorRate: 0.5})
	if !c.evaluate(now, false) {
		t.Error("the error revert did not fire with connSwitchEnabled false")
	}
}

// TestSwitchBackThresholdsAsShipped98 pins the numbers the switch back runs on
// (item 98): down under 12 per loop of the active engine, two ticks, a 30 s
// cooldown after a switch, and the lock of 3 switches in 5 minutes for 5
// minutes. 12 itself does not fire; 11.9 does.
func TestSwitchBackThresholdsAsShipped98(t *testing.T) {
	c, _ := newCtrlIOUringActive()
	if c.downThreshold != 12 || c.sustainTicks != 2 {
		t.Fatalf("down threshold %.1f, sustain %d: want 12 and 2", c.downThreshold, c.sustainTicks)
	}
	// The cooldown newController starts with, before the helper zeroes it.
	if d := newController(nil, nil, nil, testLogger()).cooldown; d != 30*time.Second {
		t.Errorf("cooldown = %v, want 30s", d)
	}
	now := time.Now()
	for _, tc := range []struct {
		cpw  float64
		want bool
	}{{12, false}, {11.9, true}} {
		c, sampler := newCtrlIOUringActive()
		sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: tc.cpw})
		c.evaluate(now, false)
		if got := c.evaluate(now.Add(time.Second), false); got != tc.want {
			t.Errorf("cpw %.1f for two ticks: switch back = %v, want %v", tc.cpw, got, tc.want)
		}
	}
	// Three switches in five minutes lock the controller for five minutes.
	c, _ = newCtrlEpollActive()
	for i := range 3 {
		c.recordSwitch(now.Add(time.Duration(i) * time.Minute))
	}
	if !c.state.locked || c.state.lockUntil.Sub(now.Add(2*time.Minute)) != 5*time.Minute {
		t.Errorf("after 3 switches in 5 minutes locked=%v until %v, want a 5 minute lock from the third", c.state.locked, c.state.lockUntil)
	}
}

// TestSwitchBackHeldWithoutAsyncCancelAnswer98 is the controller table of the
// async-cancel hold: the active io_uring engine reports an answer (yes), reports
// none (no answer or an unrecognised one on a 5.19+ kernel, the accessor's
// false), or has no accessor (an engine that is not io_uring, a mock). With the
// load at 2 per loop for many ticks, the first recommends the switch back on
// the second tick, the second never does (and counts no down ticks), the third
// is not held. A kernel that rejects the flags builds no io_uring engine, so
// there is no case for an error answer: iouring's own table covers it
// (TestAsyncCancelFlagsAccessorFollowsTheProbeAnswer). The error-revert is
// never held, and the forward switch is untouched.
func TestSwitchBackHeldWithoutAsyncCancelAnswer98(t *testing.T) {
	newCtrl := func(active engine.Engine) (*controller, *syntheticSampler) {
		sampler := newSyntheticSampler()
		c := newController(active, newMockEngine(engine.Epoll), sampler, testLogger())
		c.cooldown = 0
		return c, sampler
	}
	now := time.Now()
	for _, tc := range []struct {
		name   string
		active engine.Engine
		want   bool
	}{
		{"answer yes", newCancelMock98(true), true},
		{"no answer", newCancelMock98(false), false},
		{"no accessor", newMockEngine(engine.IOUring), true},
	} {
		t.Run(tc.name+"/load", func(t *testing.T) {
			c, sampler := newCtrl(tc.active)
			sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 2})
			fired := false
			for i := range 60 {
				if c.evaluate(now.Add(time.Duration(i)*time.Second), false) {
					fired = true
					if i != 1 {
						t.Errorf("recommended on tick %d, want the second", i)
					}
					break
				}
				if !tc.want && c.state.downTicks != 0 {
					t.Fatalf("held, and downTicks = %d at tick %d", c.state.downTicks, i)
				}
			}
			if fired != tc.want {
				t.Errorf("switch back recommended = %v, want %v", fired, tc.want)
			}
		})
		t.Run(tc.name+"/error-revert", func(t *testing.T) {
			c, sampler := newCtrl(tc.active)
			sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 40, ErrorRate: 0.5})
			if !c.evaluate(now, false) || !c.state.faultSwitch {
				t.Error("the error revert was held for want of an async-cancel answer")
			}
		})
	}

	// The forward switch is untouched: an io_uring STANDBY with no answer does
	// not stop epoll from recommending the switch up.
	c, sampler := newCtrlEpollActive()
	c.secondary = newCancelMock98(false)
	sampler.Set(engine.Epoll, TelemetrySnapshot{ConnsPerWorker: 50})
	if !c.evaluate(now, false) {
		t.Error("the up switch was held by the standby io_uring engine's missing answer")
	}
}

// TestSwitchBackNotCommittedWithoutAsyncCancelAnswer98 is the commit backstop:
// performSwitch of an io_uring engine with no answer does not switch (nothing
// is resumed or paused, active stays, the rejection is counted), where one
// with an answer does. ForceSwitch goes the same way, which is the limiter's
// reading of "not a fault" (it refuses a ForceSwitch at the connection limit
// too). A fault-driven switch is committed, and the forward switch from epoll
// to an io_uring standby with no answer is committed.
func TestSwitchBackNotCommittedWithoutAsyncCancelAnswer98(t *testing.T) {
	build := func(flags bool) (*Engine, *cancelMock98, *mockEngine) {
		iou := newCancelMock98(flags)
		epo := newMockEngine(engine.Epoll)
		e := newFromEngines(iou, epo, newSyntheticSampler(), resource.Config{Protocol: engine.HTTP1})
		e.ctrl.cooldown = 0
		return e, iou, epo
	}

	e, iou, epo := build(false)
	before := e.SwitchRejectedCount()
	e.performSwitch()
	if got := e.ActiveEngine().Type(); got != engine.IOUring {
		t.Errorf("active = %v after performSwitch with no answer, want io_uring (held)", got)
	}
	if e.SwitchRejectedCount() != before+1 {
		t.Errorf("rejected count %d, want %d", e.SwitchRejectedCount(), before+1)
	}
	if epo.resumeCalls.Load() != 0 || iou.pauseCalls.Load() != 0 {
		t.Errorf("a held switch resumed epoll (%d) or paused io_uring (%d)", epo.resumeCalls.Load(), iou.pauseCalls.Load())
	}
	e.ForceSwitch()
	if got := e.ActiveEngine().Type(); got != engine.IOUring {
		t.Errorf("active = %v after ForceSwitch with no answer, want io_uring (held)", got)
	}

	e, _, _ = build(false)
	e.performSwitchFor(true)
	if got := e.ActiveEngine().Type(); got != engine.Epoll {
		t.Errorf("active = %v after a fault-driven switch with no answer, want epoll: an erroring engine is always left", got)
	}

	e, _, _ = build(true)
	e.performSwitch()
	if got := e.ActiveEngine().Type(); got != engine.Epoll {
		t.Errorf("active = %v after performSwitch with an answer, want epoll", got)
	}

	// Forward: epoll active, the io_uring standby has no answer.
	iou2 := newCancelMock98(false)
	e = newFromEngines(newMockEngine(engine.Epoll), iou2, newSyntheticSampler(), resource.Config{Protocol: engine.HTTP1})
	e.ctrl.cooldown = 0
	e.performSwitch()
	if got := e.ActiveEngine().Type(); got != engine.IOUring {
		t.Errorf("active = %v after the forward switch to an io_uring with no answer, want io_uring", got)
	}
}

// TestSwitchBackHoldIsLoggedOnce98: the hold says so in the log, once for the
// controller and once for the commit path, not on every tick.
func TestSwitchBackHoldIsLoggedOnce98(t *testing.T) {
	var logs bytes.Buffer
	lg := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	sampler := newSyntheticSampler()
	c := newController(newCancelMock98(false), newMockEngine(engine.Epoll), sampler, lg)
	c.cooldown = 0
	sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 1})
	now := time.Now()
	for i := range 20 {
		c.evaluate(now.Add(time.Duration(i)*time.Second), false)
	}
	if n := strings.Count(logs.String(), "not switching back to epoll"); n != 1 {
		t.Errorf("the controller logged the hold %d times in 20 ticks, want 1\n%s", n, logs.String())
	}
}
