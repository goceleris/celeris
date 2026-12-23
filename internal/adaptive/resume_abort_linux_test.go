//go:build linux

package adaptive

import (
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/epoll"
)

// Item 98, the resume rule at the switch: an incoming engine that cannot
// prepare its listeners aborts the switch before anything is resumed or
// committed; the old engine stays active and accepting.

// faultingPreparer is an engine whose PrepareResume can be made to fail, over
// a real epoll engine (every other method is the engine's own).
type faultingPreparer struct {
	*epoll.Engine
	fail     atomic.Bool
	prepares atomic.Int32
	aborts   atomic.Int32
}

func (f *faultingPreparer) PrepareResume() error {
	f.prepares.Add(1)
	if f.fail.Load() {
		return errors.New("injected: no descriptor left")
	}
	return f.Engine.PrepareResume()
}

func (f *faultingPreparer) AbortResume() {
	f.aborts.Add(1)
	f.Engine.AbortResume()
}

// TestResumeAbort_PortStaysServedAndLogsOncePerPeriod: with the incoming
// engine failing to prepare, a forced switch changes nothing: the same engine
// is active, no switch is counted, the port keeps its listeners and answers new
// connections, the open connection is served, every abort is counted and the
// log carries one line for the three of them. Once the fault is gone the same
// switch completes.
func TestResumeAbort_PortStaysServedAndLogsOncePerPeriod(t *testing.T) {
	p := newEpollPair(t, respHandler{})
	fp := &faultingPreparer{Engine: p.standby}
	p.e.secondary = fp
	p.e.ctrl.secondary = fp
	logger, lines := newLogCounter("aborting switch: the incoming engine could not prepare")
	p.e.logger = logger
	ka := dialKeepAlive(t, p.addr)

	fp.fail.Store(true)
	switches := p.e.switchesTotal.Load()
	for i := range 3 {
		p.e.ForceSwitch()
		p.activeIs(t, p.primary, "an aborted switch")
		accepting(t, p.addr, "after an aborted switch")
		if err := ka.do(); err != nil {
			t.Fatalf("abort %d: the open connection was not served: %v", i+1, err)
		}
	}
	if got := p.e.ResumeAborts(); got != 3 {
		t.Errorf("ResumeAborts = %d, want 3 (every abort counted)", got)
	}
	if got := lines.n.Load(); got != 1 {
		t.Errorf("abort log lines = %d, want 1 for three aborts inside one backoff period", got)
	}
	if got := p.e.switchesTotal.Load(); got != switches {
		t.Errorf("switchesTotal moved %d -> %d across aborted switches", switches, got)
	}
	if p.e.ctrl.state.switchCount != 0 || !p.e.ctrl.state.lastSwitch.IsZero() || !p.e.ctrl.state.activeIsPrimary {
		t.Errorf("an aborted switch moved the controller: count %d, lastSwitch %v, activeIsPrimary %v",
			p.e.ctrl.state.switchCount, p.e.ctrl.state.lastSwitch, p.e.ctrl.state.activeIsPrimary)
	}
	settledListeners(t, p.addr, p.listeners, "after the aborted switches: the standby must not have listened")
	if left := time.Until(p.e.ctrl.state.resumeRetryAt); left < 25*time.Second || left > resumeBackoff {
		t.Errorf("resumeRetryAt is %v ahead, want about %v", left, resumeBackoff)
	}

	fp.fail.Store(false)
	p.e.ForceSwitch()
	if got := p.e.ActiveEngine(); got != engine.Engine(fp) {
		t.Fatal("the switch once the fault is gone did not complete")
	}
	accepting(t, p.addr, "after the switch that completed")
	if err := ka.do(); err != nil {
		t.Fatalf("the open connection was not served across the switch: %v", err)
	}
	if got := p.e.ResumeAborts(); got != 3 {
		t.Errorf("ResumeAborts = %d after a good switch, want 3", got)
	}
}

// preparingEngine is a mock engine with a PrepareResume.
type preparingEngine struct {
	*mockEngine
	err      error
	prepares atomic.Int32
	aborts   atomic.Int32
}

func (p *preparingEngine) PrepareResume() error { p.prepares.Add(1); return p.err }
func (p *preparingEngine) AbortResume()         { p.aborts.Add(1) }

// TestResumeAbort_NoCommitNoResumeNoRecord: on mocks, an incoming engine that
// fails to prepare is not resumed, the switch is not committed or recorded, and
// the controller backs off; one that prepares is resumed and committed; under a
// user pause nothing is prepared.
func TestResumeAbort_NoCommitNoResumeNoRecord(t *testing.T) {
	t.Run("fails", func(t *testing.T) {
		e, primary, secondary := mockPair(t)
		sp := &preparingEngine{mockEngine: secondary, err: errors.New("injected")}
		e.secondary, e.ctrl.secondary = sp, sp
		e.performSwitch()
		if sp.prepares.Load() != 1 || secondary.resumeCalls.Load() != 0 {
			t.Errorf("prepares %d, resumes %d: want 1 and 0", sp.prepares.Load(), secondary.resumeCalls.Load())
		}
		if got := e.ActiveEngine(); got != engine.Engine(primary) {
			t.Error("the active engine changed")
		}
		if primary.pauseCalls.Load() != 0 || primary.acceptPaused.Load() {
			t.Error("the outgoing engine was paused by an aborted switch")
		}
		st := e.ctrl.state
		if st.switchCount != 0 || !st.lastSwitch.IsZero() || !st.activeIsPrimary || st.resumeFailures != 1 {
			t.Errorf("controller state after an abort: %+v", st)
		}
		if e.ResumeAborts() != 1 || e.switchesTotal.Load() != 0 {
			t.Errorf("aborts %d, switches %d: want 1 and 0", e.ResumeAborts(), e.switchesTotal.Load())
		}
	})
	t.Run("prepares", func(t *testing.T) {
		e, _, secondary := mockPair(t)
		sp := &preparingEngine{mockEngine: secondary}
		e.secondary, e.ctrl.secondary = sp, sp
		e.performSwitch()
		if sp.prepares.Load() != 1 || secondary.resumeCalls.Load() != 1 || e.switchesTotal.Load() != 1 {
			t.Errorf("prepares %d, resumes %d, switches %d: want 1, 1, 1", sp.prepares.Load(), secondary.resumeCalls.Load(), e.switchesTotal.Load())
		}
	})
	t.Run("user pause", func(t *testing.T) {
		e, _, secondary := mockPair(t)
		sp := &preparingEngine{mockEngine: secondary, err: errors.New("injected")}
		e.secondary, e.ctrl.secondary = sp, sp
		e.mu.Lock()
		e.userPaused = true
		e.mu.Unlock()
		e.performSwitch()
		if sp.prepares.Load() != 0 || secondary.resumeCalls.Load() != 0 {
			t.Errorf("under a user pause: prepares %d, resumes %d, want 0 and 0", sp.prepares.Load(), secondary.resumeCalls.Load())
		}
		if e.ResumeAborts() != 0 || e.switchesTotal.Load() != 1 {
			t.Errorf("aborts %d, switches %d: a user pause switches without preparing", e.ResumeAborts(), e.switchesTotal.Load())
		}
	})
}

// TestResumeAbort_ManyAbortsLeakNothing: 200 aborted switches on real engines
// leave no descriptor and no listener beyond the active engine's.
func TestResumeAbort_ManyAbortsLeakNothing(t *testing.T) {
	p := newEpollPair(t, respHandler{})
	fp := &faultingPreparer{Engine: p.standby}
	p.e.secondary, p.e.ctrl.secondary = fp, fp
	fp.fail.Store(true)
	p.e.ForceSwitch() // warm
	fds := func() int { return openFDs98(t) }
	n0 := fds()
	for range 200 {
		p.e.ForceSwitch()
	}
	if got := fds(); got > n0+2 {
		t.Errorf("descriptors %d -> %d over 200 aborts", n0, got)
	}
	if got := p.e.ResumeAborts(); got != 201 {
		t.Errorf("ResumeAborts = %d, want 201", got)
	}
	settledListeners(t, p.addr, p.listeners, "after 200 aborts")
	accepting(t, p.addr, "after 200 aborts")
}

// TestRevertErrorsLeavesOutListenerRecreate (rule 1): a failed resume cannot
// feed the io_uring error-rate revert.
func TestRevertErrorsLeavesOutListenerRecreate(t *testing.T) {
	for _, c := range []struct {
		name string
		m    engine.EngineMetrics
		want uint64
	}{
		{"only recreate failures", engine.EngineMetrics{ErrorCount: 10, ErrorListenerRecreate: 10}, 0},
		{"mixed", engine.EngineMetrics{ErrorCount: 10, ErrorSendPeerGone: 3, ErrorListenerRecreate: 2}, 5},
		{"none", engine.EngineMetrics{ErrorCount: 7}, 7},
	} {
		if got := revertErrors(c.m); got != c.want {
			t.Errorf("%s: revertErrors = %d, want %d", c.name, got, c.want)
		}
	}
}

// TestResumeBackoff_FixedBoundedHoldsLoadAndFaultSwitches (rule 2): after an
// aborted switch the controller recommends nothing, load or fault, for
// resumeBackoff; the backoff does not grow with the count of aborts; it ends.
func TestResumeBackoff_FixedBoundedHoldsLoadAndFaultSwitches(t *testing.T) {
	t.Run("load switch", func(t *testing.T) {
		sampler := newSyntheticSampler()
		sampler.Set(engine.Epoll, TelemetrySnapshot{ConnsPerWorker: 64, ActiveConnections: 256})
		ctrl := newController(newMockEngine(engine.Epoll), newMockEngine(engine.IOUring), sampler, testLogger())
		now := time.Now()
		if !ctrl.evaluate(now, false) {
			t.Fatal("precondition: no up switch recommended for this load")
		}
		for i := range 8 {
			if got := ctrl.recordResumeFailure(now); got != resumeBackoff {
				t.Fatalf("backoff after %d aborts = %v, want the fixed %v", i+1, got, resumeBackoff)
			}
		}
		for _, at := range []time.Duration{0, time.Second, resumeBackoff - time.Second} {
			if ctrl.evaluate(now.Add(at), false) {
				t.Errorf("recommended a switch %v into the backoff", at)
			}
		}
		if !ctrl.evaluate(now.Add(resumeBackoff+time.Second), false) {
			t.Error("never recommends again after the backoff: the stop must not be permanent")
		}
		if ctrl.state.switchCount != 0 || !ctrl.state.lastSwitch.IsZero() {
			t.Error("aborted switches were recorded as switches")
		}
	})
	t.Run("fault revert", func(t *testing.T) {
		sampler := newCountingSampler()
		sampler.Set(engine.IOUring, TelemetrySnapshot{ConnsPerWorker: 30, ActiveConnections: 120, ErrorRate: 0.5})
		ctrl := newIOUringActiveController(t, sampler)
		now := time.Now()
		ctrl.recordResumeFailure(now)
		if ctrl.evaluate(now.Add(time.Second), false) || ctrl.evaluate(now.Add(resumeBackoff-time.Second), false) {
			t.Error("the error revert is recommended every tick after an aborted resume")
		}
		if !ctrl.evaluate(now.Add(resumeBackoff+time.Second), false) {
			t.Error("the error revert is held for good after an aborted resume")
		}
	})
}

// openFDs98 is the number of descriptors this process has open.
func openFDs98(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("no /proc/self/fd: %v", err)
	}
	return len(ents)
}
