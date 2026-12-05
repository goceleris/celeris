//go:build linux

package adaptive

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// failingEngine is a mock whose PauseAccept and ResumeAccept fail, and whose
// PauseAccept can be held until a test lets it go.
type failingEngine struct {
	*mockEngine
	pauseErr  error
	resumeErr error
	// gate, when non-nil, is received from inside PauseAccept: the pause
	// returns once a value is sent or the channel is closed. entered is closed
	// when the first PauseAccept call has begun.
	gate    chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (f *failingEngine) PauseAccept() error {
	if f.entered != nil {
		f.once.Do(func() { close(f.entered) })
	}
	if f.gate != nil {
		<-f.gate
	}
	_ = f.mockEngine.PauseAccept()
	return f.pauseErr
}

func (f *failingEngine) ResumeAccept() error {
	_ = f.mockEngine.ResumeAccept()
	return f.resumeErr
}

// logCounter counts the log records whose message contains a substring.
type logCounter struct {
	slog.Handler
	substr string
	n      atomic.Int32
}

func newLogCounter(substr string) (*slog.Logger, *logCounter) {
	h := &logCounter{Handler: slog.NewTextHandler(discardWriter{}, nil), substr: substr}
	return slog.New(h), h
}

func (h *logCounter) Handle(ctx context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.substr) {
		h.n.Add(1)
	}
	return h.Handler.Handle(ctx, r)
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// mockPair is an adaptive engine over two mocks: primary (epoll) is active,
// secondary (io_uring) is the standby and, as after a real switch, paused.
func mockPair(t *testing.T) (e *Engine, primary, secondary *mockEngine) {
	t.Helper()
	primary = newMockEngine(engine.Epoll)
	secondary = newMockEngine(engine.IOUring)
	e = newFromEngines(primary, secondary, newSyntheticSampler(), resource.Config{Protocol: engine.HTTP1})
	e.ctrl.cooldown = 0
	_ = secondary.PauseAccept()
	secondary.pauseCalls.Store(0)
	return e, primary, secondary
}

// Compile-time: the adaptive engine is an engine.AcceptController, which is
// what Server.PauseAccept asserts for.
var _ engine.AcceptController = (*Engine)(nil)

func TestAcceptControl_PauseReachesBothSubEnginesResumeOnlyTheActive(t *testing.T) {
	e, primary, secondary := mockPair(t)

	if err := e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	if !primary.acceptPaused.Load() || primary.pauseCalls.Load() != 1 {
		t.Errorf("active: paused=%v calls=%d, want paused with one call", primary.acceptPaused.Load(), primary.pauseCalls.Load())
	}
	if !secondary.acceptPaused.Load() || secondary.pauseCalls.Load() != 1 {
		t.Errorf("standby: paused=%v calls=%d, want paused with one call", secondary.acceptPaused.Load(), secondary.pauseCalls.Load())
	}

	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	if primary.acceptPaused.Load() || primary.resumeCalls.Load() != 1 {
		t.Errorf("active after resume: paused=%v calls=%d, want resumed with one call", primary.acceptPaused.Load(), primary.resumeCalls.Load())
	}
	// The standby is paused between switches; a resume must not put it in the
	// SO_REUSEPORT group beside the active engine.
	if !secondary.acceptPaused.Load() || secondary.resumeCalls.Load() != 0 {
		t.Errorf("standby after resume: paused=%v resume calls=%d, want it left paused", secondary.acceptPaused.Load(), secondary.resumeCalls.Load())
	}
}

func TestAcceptControl_LazyStandbySlotIsSkipped(t *testing.T) {
	primary := newMockEngine(engine.Epoll)
	e := newFromEngines(primary, nil, newSyntheticSampler(), resource.Config{Protocol: engine.HTTP1})
	if err := e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept with no standby: %v", err)
	}
	if !primary.acceptPaused.Load() {
		t.Error("the active engine was not paused")
	}
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept with no standby: %v", err)
	}
	if primary.acceptPaused.Load() {
		t.Error("the active engine was not resumed")
	}
}

func TestAcceptControl_PauseTwice(t *testing.T) {
	e, primary, secondary := mockPair(t)
	for i := range 2 {
		if err := e.PauseAccept(); err != nil {
			t.Fatalf("PauseAccept #%d: %v", i+1, err)
		}
	}
	if !primary.acceptPaused.Load() || !secondary.acceptPaused.Load() {
		t.Fatal("not paused after two pauses")
	}
	// One resume undoes any number of pauses, as on the sub-engines.
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	if primary.acceptPaused.Load() {
		t.Error("the active engine is still paused after the resume")
	}
	if got := primary.resumeCalls.Load(); got != 1 {
		t.Errorf("active resume calls = %d, want 1", got)
	}
}

func TestAcceptControl_ResumeWithoutPauseDoesNothing(t *testing.T) {
	e, primary, secondary := mockPair(t)
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept without a pause: %v", err)
	}
	if primary.resumeCalls.Load() != 0 || secondary.resumeCalls.Load() != 0 {
		t.Errorf("resume without a pause reached a sub-engine: active %d, standby %d",
			primary.resumeCalls.Load(), secondary.resumeCalls.Load())
	}
	// And a second resume after a real pause.
	if err := e.PauseAccept(); err != nil {
		t.Fatal(err)
	}
	if err := e.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("second ResumeAccept: %v", err)
	}
	if got := primary.resumeCalls.Load(); got != 1 {
		t.Errorf("active resume calls = %d, want 1", got)
	}
}

func TestAcceptControl_PauseSurvivesASwitchBothDirections(t *testing.T) {
	e, primary, secondary := mockPair(t)
	if err := e.PauseAccept(); err != nil {
		t.Fatal(err)
	}
	primary.resumeCalls.Store(0)
	secondary.resumeCalls.Store(0)

	// epoll -> io_uring under the pause.
	e.ForceSwitch()
	if got := e.ActiveEngine(); got != secondary {
		t.Fatalf("active after the first switch = %v, want io_uring", got.Type())
	}
	if secondary.resumeCalls.Load() != 0 || !secondary.acceptPaused.Load() {
		t.Errorf("the incoming engine was resumed under a pause: resumes=%d paused=%v",
			secondary.resumeCalls.Load(), secondary.acceptPaused.Load())
	}
	if !primary.acceptPaused.Load() {
		t.Error("the outgoing engine is not paused")
	}

	// io_uring -> epoll under the same pause.
	e.ForceSwitch()
	if got := e.ActiveEngine(); got != primary {
		t.Fatalf("active after the second switch = %v, want epoll", got.Type())
	}
	if primary.resumeCalls.Load() != 0 || !primary.acceptPaused.Load() {
		t.Errorf("the incoming engine was resumed under a pause: resumes=%d paused=%v",
			primary.resumeCalls.Load(), primary.acceptPaused.Load())
	}

	// Resume reaches the engine that is active now.
	if err := e.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	if primary.acceptPaused.Load() || primary.resumeCalls.Load() != 1 {
		t.Errorf("active after resume: paused=%v resumes=%d", primary.acceptPaused.Load(), primary.resumeCalls.Load())
	}
	if !secondary.acceptPaused.Load() {
		t.Error("the standby was resumed")
	}

	// Without a pause a switch resumes the incoming engine, as it always did.
	e.ForceSwitch()
	if secondary.acceptPaused.Load() {
		t.Error("an unpaused switch did not resume the incoming engine")
	}
	if !primary.acceptPaused.Load() {
		t.Error("an unpaused switch did not pause the outgoing engine")
	}
}

func TestAcceptControl_SwitchThatNeedsABuildIsRefusedWhilePaused(t *testing.T) {
	primary := newMockEngine(engine.Epoll)
	logger, refusals := newLogCounter("refusing engine switch: accepting is paused")
	e := newFromEngines(primary, nil, newSyntheticSampler(), resource.Config{Protocol: engine.HTTP1, Logger: logger})
	e.ctrl.cooldown = 0
	// buildAndStartStandby needs the context and wait group Listen publishes.
	e.listenCtx, e.listenWG = t.Context(), &sync.WaitGroup{}
	var builds atomic.Int32
	e.buildStandby = func() (engine.Engine, error) {
		builds.Add(1)
		return nil, errors.New("test: no standby")
	}

	if err := e.PauseAccept(); err != nil {
		t.Fatal(err)
	}
	rejected := e.SwitchRejectedCount()
	for range 3 {
		e.ForceSwitch()
	}
	if builds.Load() != 0 {
		t.Fatalf("a standby was built while accepting was paused (%d builds)", builds.Load())
	}
	if e.ActiveEngine() != primary || e.Metrics().AdaptiveSwitches != 0 {
		t.Fatal("the engine switched")
	}
	if e.SwitchRejectedCount() != rejected {
		t.Error("a refusal under a pause moved the driver-FD rejection counter")
	}
	if n := refusals.n.Load(); n != 1 {
		t.Errorf("refusal logged %d times for one pause, want once", n)
	}
	e.switchMu.Lock()
	failures := e.ctrl.state.buildFailures
	e.switchMu.Unlock()
	if failures != 0 {
		t.Errorf("a refusal under a pause recorded %d standby build failures", failures)
	}
	if !primary.acceptPaused.Load() {
		t.Error("the pause was lost")
	}

	// A resume ends the refusal: the next switch builds (and here, fails to).
	if err := e.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	e.ForceSwitch()
	if builds.Load() != 1 {
		t.Errorf("builds after the resume = %d, want 1", builds.Load())
	}
	// The log line is once per pause, not once per engine.
	if err := e.PauseAccept(); err != nil {
		t.Fatal(err)
	}
	e.ForceSwitch()
	if n := refusals.n.Load(); n != 2 {
		t.Errorf("refusal logged %d times for two pauses, want 2", n)
	}
}

func TestAcceptControl_ErrorsAreReturnedWrapped(t *testing.T) {
	errA := errors.New("active pause failed")
	errB := errors.New("standby pause failed")
	a := &failingEngine{mockEngine: newMockEngine(engine.Epoll), pauseErr: errA, resumeErr: errors.New("active resume failed")}
	b := &failingEngine{mockEngine: newMockEngine(engine.IOUring), pauseErr: errB}
	e := newFromEngines(a, b, newSyntheticSampler(), resource.Config{Protocol: engine.HTTP1})

	err := e.PauseAccept()
	if !errors.Is(err, errA) || !errors.Is(err, errB) {
		t.Fatalf("PauseAccept error %v does not carry both sub-engine errors", err)
	}
	msg := err.Error()
	if ia, ib := strings.Index(msg, errA.Error()), strings.Index(msg, errB.Error()); ia < 0 || ib < 0 || ia > ib {
		t.Errorf("the active engine's error is not first: %q", msg)
	}
	if !strings.Contains(msg, "epoll") || !strings.Contains(msg, "io_uring") {
		t.Errorf("the errors do not name the sub-engines: %q", msg)
	}
	// Both were still paused: one failure does not leave the other running.
	if !a.acceptPaused.Load() || !b.acceptPaused.Load() {
		t.Error("a failing sub-engine kept the other from pausing")
	}

	// One failing engine alone comes back as that error, wrapped.
	b.pauseErr = nil
	err = e.PauseAccept()
	if !errors.Is(err, errA) || errors.Is(err, errB) {
		t.Fatalf("PauseAccept error %v, want only the active engine's", err)
	}

	// The pause is on record, so the resume undoes it and returns its error.
	err = e.ResumeAccept()
	if err == nil || !errors.Is(err, a.resumeErr) {
		t.Fatalf("ResumeAccept error %v, want the active engine's, wrapped", err)
	}
	if a.acceptPaused.Load() {
		t.Error("the active engine's resume was not attempted")
	}
	if err := e.ResumeAccept(); err != nil {
		t.Errorf("the pause was not withdrawn by the failed resume: %v", err)
	}
}

func TestAcceptControl_PauseAfterShutdownReturnsNil(t *testing.T) {
	e, primary, _ := mockPair(t)
	e.mu.Lock()
	e.shuttingDown = true
	e.mu.Unlock()
	if err := e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept after shutdown began: %v", err)
	}
	if primary.pauseCalls.Load() != 0 {
		t.Error("a sub-engine was paused after shutdown began")
	}
}

// PauseAccept waits for the linger outside mu: Shutdown and a switch must not
// queue behind it, and a ResumeAccept waits for it instead of landing between
// the flag and the sub-engine's pause.
func TestAcceptControl_PauseWaitsOutsideMuAndResumeWaitsForIt(t *testing.T) {
	a := &failingEngine{mockEngine: newMockEngine(engine.Epoll), gate: make(chan struct{}), entered: make(chan struct{})}
	b := newMockEngine(engine.IOUring)
	e := newFromEngines(a, b, newSyntheticSampler(), resource.Config{Protocol: engine.HTTP1})

	pauseDone := make(chan error, 1)
	go func() { pauseDone <- e.PauseAccept() }()
	select {
	case <-a.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("PauseAccept never reached the sub-engine")
	}

	// mu is free while the pause waits.
	if !e.mu.TryLock() {
		t.Fatal("PauseAccept holds mu while it waits")
	}
	e.mu.Unlock()

	resumeDone := make(chan error, 1)
	go func() { resumeDone <- e.ResumeAccept() }()
	select {
	case <-resumeDone:
		t.Fatal("ResumeAccept returned while a PauseAccept was still waiting")
	case <-time.After(100 * time.Millisecond):
	}

	close(a.gate)
	if err := <-pauseDone; err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	if err := <-resumeDone; err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	// The pause finished first, then the resume: not paused at the end.
	if a.acceptPaused.Load() {
		t.Error("the engine ended paused: the resume was ordered before the pause")
	}
}

// Pause, Resume and switches from many goroutines: -race, no deadlock, and a
// final Resume leaves the active engine accepting and the standby paused.
func TestAcceptControl_ConcurrentPauseResumeAndSwitch(t *testing.T) {
	e, primary, secondary := mockPair(t)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 3 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = e.PauseAccept()
			}
		}()
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = e.ResumeAccept()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			e.ForceSwitch()
		}
	}()
	done := make(chan struct{})
	go func() {
		time.Sleep(300 * time.Millisecond)
		close(stop)
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("deadlock: Pause, Resume and ForceSwitch did not finish")
	}

	if err := e.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	active, standby := primary, secondary
	if e.ActiveEngine() == secondary {
		active, standby = secondary, primary
	}
	if active.acceptPaused.Load() {
		t.Error("the active engine is paused after the final resume")
	}
	if !standby.acceptPaused.Load() {
		t.Error("the standby is accepting after the storm")
	}
	e.mu.Lock()
	paused := e.userPaused
	e.mu.Unlock()
	if paused {
		t.Error("the pause is still on record after the final resume")
	}
}
