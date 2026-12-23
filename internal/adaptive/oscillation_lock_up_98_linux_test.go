//go:build linux

package adaptive

import (
	"fmt"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

// The oscillation lock (3 switches in 5 minutes, then 5 minutes with no switch)
// holds the engine that is active when it is set. Held on epoll, it kept a
// server that a high load had earned io_uring for on the slower engine for the
// rest of the lock (celeris#98, the cy cycling cells of the cost gate). evaluate
// now lets the UP switch through a lock held on epoll, after the cooldown and
// the sustain count, still refuses the load-driven switch back while io_uring is
// active, lets the error-rate revert through, and refuses the up after an
// error-rate revert. These tests drive the controller
// alone on a fake clock, one evaluate per second as the engine's tick does, with
// the production cooldown (30 s), sustainTicks (2) and thresholds.

// lockT0 is the start of the fake clock of every test below.
var lockT0 = time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)

// newLockCtrl returns a controller (production cooldown, sustain and
// thresholds) with first active, and its sampler.
func newLockCtrl(first engine.EngineType) (*controller, *syntheticSampler) {
	second := engine.IOUring
	if first == engine.IOUring {
		second = engine.Epoll
	}
	s := newSyntheticSampler()
	return newController(newMockEngine(first), newMockEngine(second), s, testLogger()), s
}

// lockWith records n switches gap apart from at, and returns the time of the
// last one. n = 3 sets the lock; the active engine flips n times.
func lockWith(c *controller, at time.Time, n int, gap time.Duration) time.Time {
	last := at
	for i := range n {
		last = at.Add(time.Duration(i) * gap)
		c.recordSwitch(last)
	}
	return last
}

// setLoad sets the telemetry both engines report.
func setLoad(s *syntheticSampler, cpw, errRate float64) {
	for _, et := range []engine.EngineType{engine.Epoll, engine.IOUring} {
		s.Set(et, TelemetrySnapshot{ConnsPerWorker: cpw, ErrorRate: errRate, ActiveConnections: int64(cpw * 8)})
	}
}

// tickUntil evaluates once a second at from+1s, from+2s, ... up to and
// including to, and returns the time of the first tick that recommends a switch.
func tickUntil(c *controller, from, to time.Time) (time.Time, bool) {
	for now := from.Add(time.Second); !now.After(to); now = now.Add(time.Second) {
		if c.evaluate(now, false) {
			return now, true
		}
	}
	return time.Time{}, false
}

// TestLockOnEpollHighLoadOneUp98: a lock held on epoll under a high load takes
// exactly one UP switch, after the cooldown (30 s) and sustainTicks (2), and
// then no DOWN until the lock ends, even at no load at all.
func TestLockOnEpollHighLoadOneUp98(t *testing.T) {
	c, s := newLockCtrl(engine.IOUring) // io_uring, epoll, io_uring -> epoll
	last := lockWith(c, lockT0, 3, time.Second)
	if !c.state.locked || c.activeEngine().Type() != engine.Epoll {
		t.Fatalf("setup: locked=%v active=%v, want locked on epoll", c.state.locked, c.activeEngine().Type())
	}
	lockEnd := c.state.lockUntil

	setLoad(s, 32, 0) // 256 connections on 8 loops: above the up threshold (24), below the fast path (48)
	at, ok := tickUntil(c, last, lockEnd.Add(-time.Second))
	if !ok {
		t.Fatal("locked on epoll under a sustained high load: no UP switch inside the lock")
	}
	// Cooldown: the first tick that may count is last+30 s (upTicks 1), the next one recommends.
	if want := last.Add(c.cooldown + time.Second); !at.Equal(want) {
		t.Fatalf("UP at %v after the last switch, want %v (cooldown %v + 1 sustain tick)", at.Sub(last), want.Sub(last), c.cooldown)
	}
	if !at.Before(lockEnd) {
		t.Fatalf("UP at %v is not inside the lock (until %v)", at, lockEnd)
	}
	c.recordSwitch(at)
	if c.activeEngine().Type() != engine.IOUring {
		t.Fatal("after the UP switch io_uring must be active")
	}

	// Every tick to the end of the (re-armed) lock, at every load from none to
	// the fast path, with errors under the revert rate: nothing switches.
	for _, cpw := range []float64{0, 5, 11.9} {
		setLoad(s, cpw, 0)
		if sw, ok := tickUntil(c, at, c.state.lockUntil.Add(-time.Second)); ok {
			t.Fatalf("cpw %v on io_uring: switch recommended at %v inside the lock (until %v)", cpw, sw.Sub(at), c.state.lockUntil.Sub(at))
		}
	}
}

// TestUpInsideLockLockEndsWithinFiveMinutesOfIt98: the UP taken inside a lock
// is recorded as a switch (recordSwitch is unchanged: the lock is set again when
// the third most recent switch is under 5 minutes back), so the lock then ends
// at most 5 minutes after the UP, and never earlier than it did before it.
func TestUpInsideLockLockEndsWithinFiveMinutesOfIt98(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gap     time.Duration // between the three switches that set the lock
		upAfter time.Duration // the UP is recommended this long after the third switch, at the earliest
		reArmed bool          // third most recent switch of the UP is under 5 minutes back
	}{
		// Spread switches, the UP right after the cooldown: s2, s3 and the UP span 91 s.
		{"early-up-spread-switches", 60 * time.Second, 0, true},
		// Three switches one second apart, the UP in the last second of the lock: s2, s3 and the UP
		// span exactly 5 minutes, which is not under 5 minutes: the lock keeps its first end.
		{"last-second-up-clustered-switches", time.Second, 5*time.Minute - 3*time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := newLockCtrl(engine.IOUring) // io_uring, epoll, io_uring -> epoll
			last := lockWith(c, lockT0, 3, tc.gap)
			first := c.state.lockUntil
			if want := last.Add(5 * time.Minute); !first.Equal(want) {
				t.Fatalf("setup: lockUntil %v, want %v", first, want)
			}

			// A low load until the UP is wanted, then a high one.
			setLoad(s, 8, 0)
			from := last.Add(tc.upAfter)
			if _, ok := tickUntil(c, last, from); ok {
				t.Fatal("a low load on epoll must not switch")
			}
			setLoad(s, 32, 0)
			at, ok := tickUntil(c, from, first.Add(-time.Second))
			if !ok {
				t.Fatal("no UP inside the lock under a high load")
			}
			c.recordSwitch(at)
			got := c.state.lockUntil
			if !c.state.locked {
				t.Fatal("not locked after the UP inside the lock")
			}
			if got.Sub(at) > 5*time.Minute {
				t.Fatalf("lock ends %v after the UP taken inside it, want at most 5 min", got.Sub(at))
			}
			if got.Before(first) {
				t.Fatalf("the UP shortened the lock: %v before the first end %v", got, first)
			}
			if tc.reArmed {
				if want := at.Add(5 * time.Minute); !got.Equal(want) || !got.After(first) {
					t.Fatalf("lockUntil = %v, want UP + 5 min = %v (first end %v)", got, want, first)
				}
			} else if !got.Equal(first) {
				t.Fatalf("lockUntil = %v, want the first end %v", got, first)
			}

			// And it does end: no DOWN before lockUntil; then the first DOWN is the second low
			// tick after both the expiry and the cooldown of the UP are over.
			setLoad(s, 0, 0)
			if sw, ok := tickUntil(c, at, got.Add(-time.Second)); ok {
				t.Fatalf("DOWN at %v inside the lock (until %v)", sw, got)
			}
			want := got
			if cd := at.Add(c.cooldown); cd.After(want) {
				want = cd
			}
			want = want.Add(time.Second)
			sw, ok := tickUntil(c, got.Add(-time.Second), want.Add(time.Minute))
			if !ok || !sw.Equal(want) {
				t.Fatalf("first DOWN after the lock at %v (ok=%v), want %v", sw, ok, want)
			}
			if c.state.locked {
				t.Fatal("the lock must be cleared by the tick that finds it expired")
			}
		})
	}
}

// TestLockOnIOUringLowLoadNoDownUntilExpiry98: a lock held on io_uring refuses
// the load-driven switch back for its whole duration, then allows it (after the
// cooldown, which has passed by then, and sustainTicks).
func TestLockOnIOUringLowLoadNoDownUntilExpiry98(t *testing.T) {
	c, s := newLockCtrl(engine.Epoll) // epoll, io_uring, epoll -> io_uring
	last := lockWith(c, lockT0, 3, time.Second)
	if !c.state.locked || c.activeEngine().Type() != engine.IOUring {
		t.Fatalf("setup: locked=%v active=%v, want locked on io_uring", c.state.locked, c.activeEngine().Type())
	}
	lockEnd := c.state.lockUntil

	setLoad(s, 0, 0)
	if sw, ok := tickUntil(c, last, lockEnd.Add(-time.Second)); ok {
		t.Fatalf("DOWN recommended %v into a lock held on io_uring", sw.Sub(last))
	}
	if !c.state.locked {
		t.Fatal("the lock must hold to its end")
	}
	// Expiry: this tick clears the lock and counts the first low tick, the next one recommends.
	if c.evaluate(lockEnd, false) {
		t.Fatal("the tick that finds the lock expired counts one low tick, not two")
	}
	if c.state.locked {
		t.Fatal("lock not cleared at lockUntil")
	}
	if !c.evaluate(lockEnd.Add(time.Second), false) {
		t.Fatal("no DOWN after the lock expired at no load")
	}
}

// TestLockOnIOUringErrorsRevertGoesThrough98: a lock held on io_uring does not
// hold the error-rate safety revert: it fires on its normal schedule, the first
// tick after the 30 s cooldown, not when the lock ends. The load-driven switch
// back stays refused (TestLockOnIOUringLowLoadNoDownUntilExpiry98).
func TestLockOnIOUringErrorsRevertGoesThrough98(t *testing.T) {
	c, s := newLockCtrl(engine.Epoll)
	last := lockWith(c, lockT0, 3, time.Second)
	if !c.state.locked || c.activeEngine().Type() != engine.IOUring {
		t.Fatalf("setup: locked=%v active=%v, want locked on io_uring", c.state.locked, c.activeEngine().Type())
	}
	lockEnd := c.state.lockUntil
	setLoad(s, 40, 0.5) // well over errorRevertRate
	sw, ok := tickUntil(c, last, lockEnd.Add(-time.Second))
	if !ok {
		t.Fatal("no error revert inside a lock held on io_uring")
	}
	if want := last.Add(c.cooldown); !sw.Equal(want) {
		t.Fatalf("error revert %v after the last switch, want %v (the cooldown, not the end of the lock)", sw.Sub(last), c.cooldown)
	}
	if !c.state.faultSwitch {
		t.Fatal("the revert is a fault switch")
	}
	if !c.state.lastRecommendedFault {
		t.Fatal("the revert must be marked, so that the up back onto the erring engine is refused")
	}
}

// TestUpInsideLockThenErrorsRevertOnSchedule98: an up taken inside a lock held on
// epoll re-arms the lock with io_uring active (recordSwitch is unchanged). If
// io_uring then errors, the revert still fires on its normal schedule, 30 s after
// the up, not when the re-armed lock ends 5 minutes after it; and the lock the
// revert then sets refuses the up back for its whole duration.
func TestUpInsideLockThenErrorsRevertOnSchedule98(t *testing.T) {
	c, s := newLockCtrl(engine.IOUring) // io_uring, epoll, io_uring -> epoll
	last := lockWith(c, lockT0, 3, time.Second)
	if !c.state.locked || c.activeEngine().Type() != engine.Epoll {
		t.Fatalf("setup: locked=%v active=%v, want locked on epoll", c.state.locked, c.activeEngine().Type())
	}
	firstEnd := c.state.lockUntil

	setLoad(s, 32, 0)
	up, ok := tickUntil(c, last, firstEnd.Add(-time.Second))
	if !ok {
		t.Fatal("no UP inside the lock under a high load")
	}
	c.recordSwitch(up)
	if c.activeEngine().Type() != engine.IOUring || !c.state.locked {
		t.Fatalf("after the UP: active=%v locked=%v, want io_uring and locked", c.activeEngine().Type(), c.state.locked)
	}
	rearmed := c.state.lockUntil
	if want := up.Add(5 * time.Minute); !rearmed.Equal(want) {
		t.Fatalf("lockUntil %v, want UP + 5 min = %v", rearmed, want)
	}

	// io_uring starts erroring right after the UP: nothing inside the cooldown, then the revert.
	setLoad(s, 32, 0.5)
	rev, ok := tickUntil(c, up, rearmed.Add(-time.Second))
	if !ok {
		t.Fatalf("no error revert in the %v of the re-armed lock", rearmed.Sub(up))
	}
	if want := up.Add(c.cooldown); !rev.Equal(want) {
		t.Fatalf("error revert %v after the UP, want %v (the cooldown); the re-armed lock ends %v after it", rev.Sub(up), c.cooldown, rearmed.Sub(up))
	}
	if !c.state.faultSwitch || !c.state.lastRecommendedFault {
		t.Fatalf("the revert must be a marked fault switch: faultSwitch=%v lastRecommendedFault=%v", c.state.faultSwitch, c.state.lastRecommendedFault)
	}
	c.recordSwitch(rev)
	if c.activeEngine().Type() != engine.Epoll || !c.state.locked {
		t.Fatalf("after the revert: active=%v locked=%v, want epoll and locked", c.activeEngine().Type(), c.state.locked)
	}

	// The lock the revert set holds epoll to its end: a high load with no errors takes no up.
	setLoad(s, 50, 0)
	if sw, ok := tickUntil(c, rev, c.state.lockUntil.Add(-time.Second)); ok {
		t.Fatalf("up recommended %v after the error revert, inside its lock", sw.Sub(rev))
	}
}

// TestLockAfterErrorRevertRefusesUp98: a lock set by a switch sequence that ends
// in an error-rate revert holds epoll for its whole duration (no up switch back
// onto the engine that just erred), and the up is allowed once it has expired.
func TestLockAfterErrorRevertRefusesUp98(t *testing.T) {
	c, s := newLockCtrl(engine.Epoll)
	at := func(sec int) time.Time { return lockT0.Add(time.Duration(sec) * time.Second) }

	// s1: up (fast path, one tick) at 0.
	setLoad(s, 50, 0)
	if !c.evaluate(at(0), false) {
		t.Fatal("s1: no up")
	}
	c.recordSwitch(at(0))
	// s2: load-driven down, after the cooldown, 280 s on (the 5 minute window of s1 is nearly out).
	setLoad(s, 15, 0) // inside the hysteresis band: nothing
	if _, ok := tickUntil(c, at(0), at(279)); ok {
		t.Fatal("hysteresis band: no switch expected")
	}
	setLoad(s, 0, 0)
	if c.evaluate(at(280), false) || !c.evaluate(at(281), false) {
		t.Fatal("s2: down not recommended on the second low tick")
	}
	c.recordSwitch(at(281))
	// s3: up at 311; s1 is 311 s back: no lock yet.
	setLoad(s, 50, 0)
	if !c.evaluate(at(311), false) {
		t.Fatal("s3: no up")
	}
	c.recordSwitch(at(311))
	if c.state.locked {
		t.Fatal("s3 must not lock (the oldest of the last three is over 5 minutes back)")
	}
	// s4: the error revert at 342. s2, s3, s4 are within 5 minutes: the lock is set by the revert.
	setLoad(s, 40, 0.5)
	if !c.evaluate(at(342), false) || !c.state.faultSwitch {
		t.Fatal("s4: no error revert")
	}
	c.recordSwitch(at(342))
	if !c.state.locked || c.activeEngine().Type() != engine.Epoll {
		t.Fatalf("setup: locked=%v active=%v, want locked on epoll after the revert", c.state.locked, c.activeEngine().Type())
	}
	lockEnd := c.state.lockUntil
	if !lockEnd.Equal(at(342).Add(5 * time.Minute)) {
		t.Fatalf("lockUntil %v, want revert + 5 min", lockEnd)
	}

	// High load all the lock long: no up. The cooldown has long passed, so the lock alone refuses.
	setLoad(s, 50, 0)
	if sw, ok := tickUntil(c, at(342), lockEnd.Add(-time.Second)); ok {
		t.Fatalf("up recommended %v after an error revert, inside the lock", sw.Sub(at(342)))
	}
	if !c.state.locked {
		t.Fatal("the lock must hold to its end")
	}
	// The tick that finds the lock expired clears the mark, and the up goes through.
	if !c.evaluate(lockEnd, false) {
		t.Fatal("no up once the lock expired")
	}
	if c.state.locked {
		t.Fatal("expiry must clear the lock")
	}
}

// TestErrorRevertDoesNotMarkALaterLoadLock98: the refusal of the up after an
// error revert is for a lock set by a sequence that ENDS in the revert. A revert
// followed by load-driven switches does not carry over: here the revert is s2, a
// load-driven up is s3 and a load-driven down is s4, which sets the lock, so the
// lock held on epoll takes an up.
func TestErrorRevertDoesNotMarkALaterLoadLock98(t *testing.T) {
	c, s := newLockCtrl(engine.Epoll)
	at := func(sec int) time.Time { return lockT0.Add(time.Duration(sec) * time.Second) }

	setLoad(s, 50, 0) // s1: up at 0
	if !c.evaluate(at(0), false) {
		t.Fatal("s1: no up")
	}
	c.recordSwitch(at(0))
	setLoad(s, 15, 0) // hysteresis band: nothing until 279
	if _, ok := tickUntil(c, at(0), at(279)); ok {
		t.Fatal("hysteresis band: no switch expected")
	}
	setLoad(s, 40, 0.5) // s2: error revert at 280
	if !c.evaluate(at(280), false) || !c.state.faultSwitch {
		t.Fatal("s2: no error revert")
	}
	c.recordSwitch(at(280))
	setLoad(s, 50, 0) // s3: up at 310 (the cooldown of 30 s from 280 is over; the fast path needs one tick)
	sw, ok := tickUntil(c, at(280), at(400))
	if !ok || !sw.Equal(at(310)) {
		t.Fatalf("s3: up at %v (ok=%v), want 310 s", sw.Sub(lockT0), ok)
	}
	c.recordSwitch(sw)
	if c.state.locked {
		t.Fatal("s3 must not lock (the oldest of the last three is s1, 310 s back)")
	}
	setLoad(s, 0, 0) // s4: load-driven down, which sets the lock (s2, s3, s4 inside 5 minutes)
	sw, ok = tickUntil(c, at(310), at(400))
	if !ok || !sw.Equal(at(341)) {
		t.Fatalf("s4: down at %v (ok=%v), want 341 s", sw.Sub(lockT0), ok)
	}
	c.recordSwitch(sw)
	if !c.state.locked || c.activeEngine().Type() != engine.Epoll {
		t.Fatalf("setup: locked=%v active=%v, want locked on epoll", c.state.locked, c.activeEngine().Type())
	}
	setLoad(s, 50, 0)
	up, ok := tickUntil(c, sw, c.state.lockUntil.Add(-time.Second))
	if !ok || !up.Equal(sw.Add(c.cooldown)) { // the fast path needs one tick, the first one the cooldown allows
		t.Fatalf("up after a lock set by a load-driven down: at %v (ok=%v), want cooldown (%v) after the down", up.Sub(sw), ok, c.cooldown)
	}
}

// cyCell is one cell of the cost gate's cycling scenario.
const (
	cyCells    = 16
	cyCellSecs = 45
	cyLoops    = 8
	cyHiConns  = 256 // 32 per loop
	cyLoConns  = 64  // 8 per loop
)

// cySwitch is one switch of a replay: the second of the run it was recommended
// at (the first tick of the run is second 0) and its direction.
type cySwitch struct {
	sec int
	up  bool
}

// cyReplay is what replayCY returns.
type cyReplay struct {
	switches []cySwitch
	// epollSecs[i] is the number of ticks of cell i (0-based; cell i is cy-(i+1),
	// hi when i is even) at which epoll was the active engine when the tick began.
	epollSecs [cyCells]int
	// engineAt[k] is the active engine type after tick k's decision was applied.
	engineAt [cyCells * cyCellSecs]engine.EngineType
}

// replayCY plays the cost gate's cy block through c: 16 cells of 45 s back to
// back, cell cy-01 hi and every other cell lo (hi 256 connections on 8 loops =
// 32 per loop, lo 64 = 8 per loop), one evaluate per second, the load of the
// cell reported by the active engine. c starts on epoll. A recommended switch
// is performed at once (recordSwitch at the tick's time).
func replayCY(c *controller, s *syntheticSampler) cyReplay {
	var r cyReplay
	for k := range cyCells * cyCellSecs {
		cell := k / cyCellSecs
		cpw := float64(cyLoConns) / cyLoops
		if cell%2 == 0 {
			cpw = float64(cyHiConns) / cyLoops
		}
		setLoad(s, cpw, 0)
		now := lockT0.Add(time.Duration(k) * time.Second)
		if c.activeEngine().Type() == engine.Epoll {
			r.epollSecs[cell]++
		}
		if c.evaluate(now, false) {
			up := c.activeEngine().Type() == engine.Epoll
			r.switches = append(r.switches, cySwitch{sec: k, up: up})
			c.recordSwitch(now)
		}
		r.engineAt[k] = c.activeEngine().Type()
	}
	return r
}

func (r cyReplay) String() string {
	out := "switches:"
	for _, sw := range r.switches {
		d := "down"
		if sw.up {
			d = "up"
		}
		out += fmt.Sprintf(" %s@%d(cy-%02d)", d, sw.sec, sw.sec/cyCellSecs+1)
	}
	out += "\nepoll seconds per hi cell:"
	for i := 0; i < cyCells; i += 2 {
		out += fmt.Sprintf(" cy-%02d=%d", i+1, r.epollSecs[i])
	}
	return out
}

// TestCyCycleReplayEveryHiCellOnIOUring98 replays the cy block of the cost gate
// (see replayCY) through a controller with the production constants. At
// 625407ae the lock set by the down switch of cy-12 held epoll to the end of the
// run, so cy-13 and cy-15 (hi) ran on epoll all 45 s; now every hi cell is on
// io_uring from within cooldown + sustain + 2 s of its start.
func TestCyCycleReplayEveryHiCellOnIOUring98(t *testing.T) {
	c, s := newLockCtrl(engine.Epoll)
	if c.evalInterval != time.Second || c.cooldown != 30*time.Second || c.sustainTicks != 2 ||
		c.upThreshold != 24 || c.downThreshold != 12 || c.highWatermark != 48 {
		t.Fatalf("not the production constants: %v %v %d %v %v %v", c.evalInterval, c.cooldown, c.sustainTicks, c.upThreshold, c.downThreshold, c.highWatermark)
	}
	r := replayCY(c, s)
	t.Logf("%s", r)

	// The cluster's first six switches (msr1 cy-chg, all 3 windows, 1 s log resolution: run
	// seconds +0 up, +45 down, +90 up, then +406 down, +451 up, +496 down; the cluster's cells
	// last 45.1 s of wall time, these 45.0 s, so the later ones differ by up to a second of the
	// run clock) are reproduced: the replay's seconds 1, 46, 91, 406, 451, 496 are the cluster's
	// 0, 45, 90, then 405..406, 450..451, 495..496 after the first tick that counts.
	wantFirst := []cySwitch{{1, true}, {46, false}, {91, true}, {406, false}, {451, true}, {496, false}}
	if len(r.switches) < len(wantFirst) {
		t.Fatalf("only %d switches: %s", len(r.switches), r)
	}
	for i, w := range wantFirst {
		if r.switches[i] != w {
			t.Fatalf("switch %d = %+v, want %+v (the cluster's sequence)\n%s", i+1, r.switches[i], w, r)
		}
	}

	// cooldown + sustainTicks + 2 s, in whole seconds (one tick a second).
	window := int(c.cooldown/time.Second) + c.sustainTicks + 2
	for cell := 0; cell < cyCells; cell += 2 {
		for off := window; off < cyCellSecs; off++ {
			k := cell*cyCellSecs + off
			if r.engineAt[k] != engine.IOUring {
				t.Errorf("hi cell cy-%02d: %v active %d s into the cell, want io_uring from %d s on\n%s", cell+1, r.engineAt[k], off, window, r)
				break
			}
		}
	}
}
