package celeris

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

// ---- from shutdown_deadline_abandon_test.go ----

// stuckEngine is an engine whose Listen does not return once its context is
// cancelled until the test releases it, as a native engine's does while a
// handler runs, and which counts Abandon calls.
type stuckEngine struct {
	cancelled chan struct{}
	release   chan struct{}
	returned  atomic.Bool
	abandoned atomic.Int32
	// unwind is how long Listen takes after the cancel when it is not held.
	unwind time.Duration
}

func newStuckEngine() *stuckEngine {
	return &stuckEngine{cancelled: make(chan struct{}), release: make(chan struct{})}
}

func (e *stuckEngine) Listen(ctx context.Context) error {
	<-ctx.Done()
	close(e.cancelled)
	if e.unwind > 0 {
		time.Sleep(e.unwind)
	} else {
		<-e.release
	}
	e.returned.Store(true)
	return nil
}
func (e *stuckEngine) Shutdown(context.Context) error { return nil }
func (e *stuckEngine) Metrics() engine.EngineMetrics  { return engine.EngineMetrics{} }
func (e *stuckEngine) Type() engine.EngineType        { return engine.Epoll }
func (e *stuckEngine) Addr() net.Addr                 { return nil }
func (e *stuckEngine) Abandon()                       { e.abandoned.Add(1) }

// TestStartReturnsAtTheShutdownDeadlineWhenListenDoesNotReturn: the engine's
// Listen is held by a handler, as a native engine's is. Every way of stopping
// the server returns the Start call at the shutdown's deadline, after the
// hooks, with the engine abandoned exactly once; Listen finishes on its own
// later, and closes listenDone then.
func TestStartReturnsAtTheShutdownDeadlineWhenListenDoesNotReturn(t *testing.T) {
	const deadline = 150 * time.Millisecond
	const limit = 3 * time.Second
	cases := []struct {
		name string
		// run starts the Start call and returns a function that stops the
		// server the way the case does, returning what that call returned.
		run func(s *Server, eng *stuckEngine, done chan<- error) (stop func() error)
	}{
		{"Start+Shutdown", func(s *Server, eng *stuckEngine, done chan<- error) func() error {
			go func() { done <- s.listen(context.Background(), eng) }()
			return func() error {
				ctx, cancel := context.WithTimeout(context.Background(), deadline)
				defer cancel()
				return s.Shutdown(ctx)
			}
		}},
		{"StartWithContext+Shutdown", func(s *Server, eng *stuckEngine, done chan<- error) func() error {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			go func() { done <- s.listenUntilCancelled(ctx, eng) }()
			return func() error {
				sctx, scancel := context.WithTimeout(context.Background(), deadline)
				defer scancel()
				return s.Shutdown(sctx)
			}
		}},
		{"StartWithContext+cancel", func(s *Server, eng *stuckEngine, done chan<- error) func() error {
			ctx, cancel := context.WithCancel(context.Background())
			go func() { done <- s.listenUntilCancelled(ctx, eng) }()
			return func() error { cancel(); return nil }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Engine: Std, ShutdownTimeout: deadline, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			eng := newStuckEngine()
			var hookCtxErr atomic.Value
			var hookRan atomic.Bool
			var startReturned atomic.Bool
			var hookSawStartReturned atomic.Bool
			s.OnShutdown(func(ctx context.Context) {
				hookSawStartReturned.Store(startReturned.Load())
				hookCtxErr.Store(&struct{ err error }{ctx.Err()})
				hookRan.Store(true)
			})
			s.publishEngine(eng)
			done := make(chan error, 1)
			stop := tc.run(s, eng, done)
			begin := time.Now()
			shutErr := stop()
			select {
			case err := <-done:
				startReturned.Store(true)
				if err != nil {
					t.Errorf("the Start call returned %v, want nil", err)
				}
			case <-time.After(limit):
				t.Fatalf("the Start call did not return within %v of the shutdown, with Listen held and a deadline of %v", limit, deadline)
			}
			took := time.Since(begin)
			if took < deadline-20*time.Millisecond {
				t.Errorf("the Start call returned after %v, before the deadline %v", took, deadline)
			}
			if tc.name != "StartWithContext+cancel" && !errors.Is(shutErr, context.DeadlineExceeded) {
				t.Errorf("Shutdown returned %v, want the deadline's error", shutErr)
			}
			if !hookRan.Load() {
				t.Error("the hook did not run before the Start call returned")
			}
			if hookSawStartReturned.Load() {
				t.Error("the Start call had returned while the hook ran")
			}
			if b, _ := hookCtxErr.Load().(*struct{ err error }); b == nil || !errors.Is(b.err, context.DeadlineExceeded) {
				t.Errorf("the hook's ctx error is %v, want the deadline's", b)
			}
			if n := eng.abandoned.Load(); n != 1 {
				t.Errorf("Abandon was called %d times, want once", n)
			}
			if eng.returned.Load() {
				t.Error("Listen had returned: the case does not hold it")
			}
			select {
			case <-s.listenDone:
				t.Error("listenDone is closed while Listen is still held")
			default:
			}
			// A second Shutdown after the abandon finds nothing more to do.
			ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel2()
			_ = s.Shutdown(ctx2)
			ctx3, cancel3 := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel3()
			_ = s.Shutdown(ctx3)
			// Once per server: an engine is not asked again after its
			// descriptors were closed and reissued.
			if n := eng.abandoned.Load(); n != 1 {
				t.Errorf("Abandon was called %d times after three Shutdown calls, want once", n)
			}

			close(eng.release)
			select {
			case <-s.listenDone:
			case <-time.After(limit):
				t.Fatal("listenDone never closed after Listen returned")
			}
		})
	}
}

// TestHooksGetTheTimeTheDrainLeft: a drain that ends before the deadline leaves
// the hooks the rest of it, with a live context, and nothing is abandoned.
func TestHooksGetTheTimeTheDrainLeft(t *testing.T) {
	const timeout = 2 * time.Second
	const unwind = 200 * time.Millisecond
	s := New(Config{Engine: Std, ShutdownTimeout: timeout, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	eng := newStuckEngine()
	eng.unwind = unwind
	var left atomic.Int64
	var ctxErr atomic.Value
	s.OnShutdown(func(ctx context.Context) {
		if dl, ok := ctx.Deadline(); ok {
			left.Store(int64(time.Until(dl)))
		}
		ctxErr.Store(&struct{ err error }{ctx.Err()})
	})
	s.publishEngine(eng)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.listenUntilCancelled(ctx, eng) }()
	begin := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not return")
	}
	took := time.Since(begin)
	if took > timeout/2 {
		t.Errorf("returned after %v, the drain took about %v", took, unwind)
	}
	if got := time.Duration(left.Load()); got < timeout-unwind-500*time.Millisecond || got > timeout-unwind+50*time.Millisecond {
		t.Errorf("the hook had %v left, want about %v", got, timeout-unwind)
	}
	if b, _ := ctxErr.Load().(*struct{ err error }); b == nil || b.err != nil {
		t.Errorf("the hook's ctx error is %v, want nil: time was left", b)
	}
	if n := eng.abandoned.Load(); n != 0 {
		t.Errorf("Abandon was called %d times for a drain that finished in time", n)
	}
}

// ---- from shutdown_race_hooks_once_test.go ----

// TestShutdownBeforeTheWatcherLoadsRunsHooksOnce pins the window celeris#728
// named in #692's review: a direct Server.Shutdown that lands after doPrepare
// has published the engine but before StartWithContext's watcher has taken
// its view of Shutdown, followed by a cancel of the Start context. At #692's
// head 5a05c2e the watcher snapshotted a Shutdown call counter at that point
// (callsBefore), so such a Shutdown counted as "before", the cancel found the
// counter unchanged, and the watcher ran Shutdown, and every OnShutdown hook,
// a second time. The design that merged decides from a flag a direct
// Shutdown sets before it runs anything (directShutdown), under lifecycleMu,
// so there is no snapshot and no window.
//
// The order is forced: the direct Shutdown has latched the shut-down state
// before the Start path begins; the engine's Listen, like a native engine's,
// keeps running after its context is cancelled until the test releases it, so
// the cancel reaches a watcher that is still waiting; and the hook count is
// read after the Start path, which waits for its watcher, has returned.
func TestShutdownBeforeTheWatcherLoadsRunsHooksOnce(t *testing.T) {
	s := New(Config{Engine: Std, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	var hookRuns atomic.Int32
	s.OnShutdown(func(context.Context) { hookRuns.Add(1) })

	eng := &window728Engine{listening: make(chan struct{}), release: make(chan struct{})}
	s.publishEngine(eng) // what doPrepare does: the engine is published

	// The direct Shutdown, in the window: after the engine is published,
	// before the Start path has begun. It runs on its own goroutine because
	// since celeris#703 it waits for Listen to return before its hooks.
	direct := make(chan error, 1)
	go func() { direct <- s.Shutdown(context.Background()) }()
	for {
		s.lifecycleMu.Lock()
		latched := s.shutdownCalled
		s.lifecycleMu.Unlock()
		if latched {
			break
		}
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.listenUntilCancelled(ctx, eng) }()
	<-eng.listening
	// Listen is held in its teardown, so the watcher is still waiting when
	// the caller cancels.
	cancel()
	// Let the watcher act on the cancel before Listen returns. The count
	// below does not depend on this being long enough: it is read after the
	// Start path returned, and that waits for the watcher.
	time.Sleep(50 * time.Millisecond)
	close(eng.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("listenUntilCancelled: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("listenUntilCancelled did not return after Listen did")
	}
	select {
	case err := <-direct:
		if err != nil {
			t.Fatalf("the direct Shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the direct Shutdown did not return after Listen did")
	}
	if n := hookRuns.Load(); n != 1 {
		t.Errorf("a direct Shutdown before the watcher's view, then a cancel: the OnShutdown hook ran %d times, want 1 (celeris#728)", n)
	}
}

// window728Engine's Listen, once its context is cancelled, waits for release
// before it returns, the way a native engine's Listen runs its teardown.
type window728Engine struct {
	listening chan struct{}
	release   chan struct{}
}

func (e *window728Engine) Listen(ctx context.Context) error {
	close(e.listening)
	<-ctx.Done()
	<-e.release
	return nil
}
func (e *window728Engine) Shutdown(context.Context) error { return nil }
func (e *window728Engine) Metrics() engine.EngineMetrics  { return engine.EngineMetrics{} }
func (e *window728Engine) Type() engine.EngineType        { return engine.Epoll }
func (e *window728Engine) Addr() net.Addr                 { return nil }

// ---- from shutdown_waits_listen_test.go ----

// TestShutdownRunsHooksOnlyAfterListenReturns is the engine-independent half
// of celeris#703 (test/server/shutdown_drain_order_linux_test.go drives the real engines).
// On epoll and io_uring Engine.Shutdown is a no-op and the drain runs in
// Listen once its context is cancelled, so the drain is over only when Listen
// returns. Shutdown used to run the OnShutdown hooks, and return, right after
// cancelling that context. teardownEngine's Listen keeps running after the
// cancel until the test releases it, the way a native engine's does while its
// workers close their connections.
//
// The order is forced: the test releases Listen as soon as a hook starts, or
// after releaseAfter if none does. A Shutdown that does not wait reaches its
// hooks with Listen still held, every time; one that waits cannot reach them
// before the release.
func TestShutdownRunsHooksOnlyAfterListenReturns(t *testing.T) {
	const releaseAfter = 200 * time.Millisecond
	cases := []struct {
		name string
		// run starts the server's Listen the way the entry point does and
		// returns once it has.
		run func(s *Server, ctx context.Context, eng *teardownEngine) error
		// cancelStarts: the shutdown is started by cancelling ctx, and the
		// call that shuts the server down is run itself; otherwise by a
		// direct Server.Shutdown.
		cancelStarts bool
	}{
		{"Start+Shutdown", func(s *Server, _ context.Context, eng *teardownEngine) error {
			return s.listen(context.Background(), eng)
		}, false},
		{"StartWithContext+Shutdown", func(s *Server, ctx context.Context, eng *teardownEngine) error {
			return s.listenUntilCancelled(ctx, eng)
		}, false},
		{"StartWithContext+cancel", func(s *Server, ctx context.Context, eng *teardownEngine) error {
			return s.listenUntilCancelled(ctx, eng)
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Engine: Std, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			eng := newTeardownEngine()
			var hookSawListenReturned atomic.Bool
			hookStarted := make(chan struct{})
			s.OnShutdown(func(context.Context) {
				hookSawListenReturned.Store(eng.returned.Load())
				close(hookStarted)
			})
			s.publishEngine(eng)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runDone := make(chan error, 1)
			go func() { runDone <- tc.run(s, ctx, eng) }()
			<-eng.listening

			// The call that shuts the server down: Shutdown itself, or the
			// Start*Context call whose context is cancelled.
			callDone := runDone
			if tc.cancelStarts {
				cancel()
			} else {
				direct := make(chan error, 1)
				go func() { direct <- s.Shutdown(context.Background()) }()
				callDone = direct
			}
			<-eng.cancelled

			var callErr error
			returned := false
			select {
			case <-hookStarted:
			case callErr = <-callDone:
				returned = true
			case <-time.After(releaseAfter):
			}
			close(eng.release)
			if !returned {
				select {
				case callErr = <-callDone:
				case <-time.After(10 * time.Second):
					t.Fatal("the call that shut the server down did not return after Listen did")
				}
			}
			if callErr != nil {
				t.Errorf("the call that shut the server down returned %v, want nil", callErr)
			}
			select {
			case <-hookStarted:
			default:
				t.Fatal("the OnShutdown hook never ran")
			}
			if !hookSawListenReturned.Load() {
				t.Errorf("%s: the OnShutdown hook ran while Listen was still draining (celeris#703)", tc.name)
			}
			if returned {
				t.Errorf("%s: the call that shut the server down returned while Listen was still draining (celeris#703)", tc.name)
			}
			if !tc.cancelStarts {
				select {
				case err := <-runDone:
					if err != nil {
						t.Errorf("Listen's entry point returned %v, want nil", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("Listen's entry point did not return after Listen did")
				}
			}
		})
	}
}

// TestShutdownWaitForListenIsBoundedByCtx: the wait for the drain is bounded
// by Shutdown's ctx. When ctx is done first the hooks still run, with that
// ctx, and Shutdown returns ctx's error, as std's http.Server.Shutdown does
// when its drain outlives the deadline.
//
// Shutdown runs on its own goroutine with a watchdog: an unbounded wait fails
// this test at 10 s with a message, instead of hanging until the package's
// -timeout panic aborts every other root test. The start time is taken before
// the deadline's clock starts, so elapsed covers the whole 100 ms budget.
func TestShutdownWaitForListenIsBoundedByCtx(t *testing.T) {
	s := New(Config{Engine: Std, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	eng := newTeardownEngine()
	var hookCtxErr atomic.Value
	var hookRuns atomic.Int32
	s.OnShutdown(func(ctx context.Context) {
		hookRuns.Add(1)
		if err := ctx.Err(); err != nil {
			hookCtxErr.Store(err)
		}
	})
	s.publishEngine(eng)

	runDone := make(chan error, 1)
	go func() { runDone <- s.listen(context.Background(), eng) }()
	<-eng.listening

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	shutDone := make(chan error, 1)
	go func() { shutDone <- s.Shutdown(ctx) }()
	var err error
	select {
	case err = <-shutDone:
	case <-time.After(10 * time.Second):
		close(eng.release)
		t.Fatal("Shutdown with Listen still draining did not return within 10s of its 100ms ctx: its wait for the drain is not bounded by ctx")
	}
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown with Listen still draining past ctx's deadline returned %v, want %v", err, context.DeadlineExceeded)
	}
	if elapsed < 100*time.Millisecond {
		t.Errorf("Shutdown returned after %v, before its ctx's 100ms deadline: it did not wait for the drain", elapsed)
	}
	if n := hookRuns.Load(); n != 1 {
		t.Errorf("the hook ran %d times, want 1: the hooks run even when the drain outlives ctx", n)
	}
	if e, _ := hookCtxErr.Load().(error); !errors.Is(e, context.DeadlineExceeded) {
		t.Errorf("the hook saw ctx error %v, want %v: it gets Shutdown's ctx", e, context.DeadlineExceeded)
	}
	if eng.returned.Load() {
		t.Fatal("precondition: Listen returned before the release")
	}
	close(eng.release)
	select {
	case err := <-runDone:
		if err != nil {
			t.Errorf("listen: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("listen did not return after Listen did")
	}
}

// TestStartReturnsOnlyAfterADirectShutdownReturns: a Start* call that a
// direct Shutdown stopped returns only once that Shutdown has returned, its
// OnShutdown hooks included, as it does after a cancel of its context. Once
// Shutdown waited for Listen (celeris#703), the close of listenDone woke the
// Start call and Shutdown's wait at the same moment, and the hooks ran after
// Start had returned: a main that exits when Start returns lost them, on
// every engine.
//
// The order is forced: the hook holds until the Start call returns, or until
// holdHook has passed. A Start that does not wait for the Shutdown returns
// while the hook is held, every time; one that waits cannot return until the
// hook has given up and returned.
//
// It is also the deadlock check for that wait. listen closes listenDone,
// which is all Shutdown waits for, before it waits for Shutdown; the other
// order would leave the two waiting on each other forever (Shutdown's ctx
// here has no deadline), and the case fails at its 10 s bound instead.
func TestStartReturnsOnlyAfterADirectShutdownReturns(t *testing.T) {
	const holdHook = 200 * time.Millisecond
	cases := []struct {
		name string
		run  func(s *Server, eng *teardownEngine) error
	}{
		{"Start", func(s *Server, eng *teardownEngine) error {
			return s.listen(context.Background(), eng)
		}},
		{"StartWithContext", func(s *Server, eng *teardownEngine) error {
			return s.listenUntilCancelled(context.Background(), eng)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Engine: Std, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			eng := newTeardownEngine()
			startReturned := make(chan struct{})
			var hookRuns atomic.Int32
			var returnedDuringHook atomic.Bool
			s.OnShutdown(func(context.Context) {
				hookRuns.Add(1)
				select {
				case <-startReturned:
					returnedDuringHook.Store(true)
				case <-time.After(holdHook):
				}
			})
			s.publishEngine(eng)

			var runErr error
			go func() {
				runErr = tc.run(s, eng)
				close(startReturned)
			}()
			<-eng.listening

			direct := make(chan error, 1)
			go func() { direct <- s.Shutdown(context.Background()) }()
			<-eng.cancelled
			close(eng.release)

			select {
			case err := <-direct:
				if err != nil {
					t.Errorf("Shutdown: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the direct Shutdown did not return within 10s of Listen's release: it and the Start call wait on each other")
			}
			select {
			case <-startReturned:
			case <-time.After(10 * time.Second):
				t.Fatalf("%s did not return within 10s of the Shutdown that stopped it", tc.name)
			}
			if runErr != nil {
				t.Errorf("%s returned %v, want nil", tc.name, runErr)
			}
			if n := hookRuns.Load(); n != 1 {
				t.Errorf("the hook ran %d times, want 1", n)
			}
			if returnedDuringHook.Load() {
				t.Errorf("%s returned while the OnShutdown hook of the Shutdown that stopped it was still running (celeris#703)", tc.name)
			}
		})
	}
}

// ---- from start_context_shutdown_test.go ----

// TestStartWithContextShutsDownWhenListenReturnsFirst pins celeris#673.
//
// StartWithContext and StartWithListenerAndContext start a watcher goroutine
// that is meant to call Server.Shutdown when the caller's context is
// cancelled. It used to wait in one select on ctx.Done() and on listenDone
// (closed once Listen returns) and to return WITHOUT shutting down on
// listenDone. But the context handed to Listen is derived from ctx, so a
// cancel also makes Listen return and close listenDone. When the watcher has
// not yet reached its select by then, both cases are ready, select picks one
// at random, and half the time Shutdown is skipped: no OnShutdown hooks, the
// CPU monitor's file descriptor left open, and the settle re-opener
// (celeris#592) left running for the life of the process. That last one is
// the goroutine TestRouteAdaptive_NoReopenerWhenEngineCreationFails found
// alive on a CI runner.
//
// The order is FORCED rather than waited for. The context is cancelled
// before Start is called, so Listen returns at once, and GOMAXPROCS is 1, so
// the watcher (a new goroutine on the only P) cannot run until the Start
// goroutine blocks. On the unfixed code Start never blocks after spawning it:
// listenDone is closed and Start returns before the watcher has looked at
// either channel, so every iteration presents the watcher with both cases
// ready. The test then asks, per iteration:
//
//   - did Shutdown finish before Start returned (the fix's contract: Start
//     returns once the Shutdown the cancel asked for is done)?
//   - if not, did it run at all within a generous wait (the skip itself)?
//
// With 16 iterations the unfixed code skips Shutdown in about half of them;
// the chance that it skips none is 2^-16.
//
// Since celeris#1589 the context handed to Listen keeps ctx's values but not
// its cancel: a cancel stops Listen through the watcher's Shutdown, so Listen
// no longer returns ahead of it and the two-ready select cannot arise. The
// test still pins the contract: Start returns after that Shutdown.
func TestStartWithContextShutsDownWhenListenReturnsFirst(t *testing.T) {
	const iterations = 16
	// How long an iteration waits, after Start returned without having shut
	// down, for a late Shutdown before calling it skipped. With GOMAXPROCS=1
	// the watcher runs as soon as this goroutine blocks, so a Shutdown that is
	// going to happen at all happens within microseconds; a second is slack
	// for a loaded runner under -race, not a timing assumption.
	const lateWait = time.Second

	entries := []struct {
		name  string
		start func(t *testing.T, s *Server, ctx context.Context) error
	}{
		{"StartWithContext", func(_ *testing.T, s *Server, ctx context.Context) error {
			return s.StartWithContext(ctx)
		}},
		{"StartWithListenerAndContext", func(t *testing.T, s *Server, ctx context.Context) error {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			return s.StartWithListenerAndContext(ctx, ln)
		}},
	}
	for _, entry := range entries {
		t.Run(entry.name, func(t *testing.T) {
			prev := runtime.GOMAXPROCS(1)
			defer runtime.GOMAXPROCS(prev)

			var beforeReturn, late, skipped int
			for range iterations {
				s := New(Config{
					Engine:          Std,
					Addr:            "127.0.0.1:0",
					AsyncHandlers:   true,
					ShutdownTimeout: 5 * time.Second,
					// No log write between spawning the watcher and closing
					// listenDone: a slow stderr write is a syscall the
					// scheduler can hand the P off during, which would let
					// the watcher run early and blur the forced order.
					Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				})
				// An adaptive route, so the settle re-opener starts and the
				// test can also check the goroutine #673 was filed about.
				s.GET("/s", noopHandler)
				if !s.router.adaptiveRoutes["/s"] {
					t.Fatal("precondition: /s must be adaptive, or the re-opener never starts")
				}
				hookRan := make(chan struct{})
				s.OnShutdown(func(context.Context) { close(hookRan) })

				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				if err := entry.start(t, s, ctx); err != nil {
					t.Fatalf("%s returned %v, want nil after a cancel", entry.name, err)
				}

				select {
				case <-hookRan:
					beforeReturn++
					if reopenerRunning(s.router) {
						t.Errorf("Shutdown ran but the settle re-opener is still running")
					}
					continue
				default:
				}
				select {
				case <-hookRan:
					late++
				case <-time.After(lateWait):
					skipped++
					if !reopenerRunning(s.router) {
						t.Errorf("OnShutdown hook never ran but the re-opener was stopped: something other than Shutdown stopped it, so the hook is the wrong witness")
					}
					// Release what the skipped Shutdown left behind, so the
					// iterations do not accumulate goroutines.
					_ = s.Shutdown(context.Background())
				}
			}
			t.Logf("%s: %d/%d iterations shut down before Start returned, %d shut down after it returned, %d never shut down",
				entry.name, beforeReturn, iterations, late, skipped)
			if skipped > 0 {
				t.Errorf("%s: the context was cancelled but Shutdown never ran in %d of %d iterations (celeris#673: the watcher's select took listenDone)",
					entry.name, skipped, iterations)
			}
			if late > 0 {
				t.Errorf("%s: Shutdown ran only after Start had returned in %d of %d iterations: a caller that exits when Start returns loses its OnShutdown hooks",
					entry.name, late, iterations)
			}
		})
	}
}

// reopenerRunning reports whether the settle re-opener is started, reading
// reopenStop under the lock that guards it.
func reopenerRunning(rt *router) bool {
	rt.reopenMu.Lock()
	defer rt.reopenMu.Unlock()
	return rt.reopenStop != nil
}

// TestStartContextWatcherDoesNotRepeatADirectShutdown is the control for the
// guard the celeris#673 fix adds. The watcher now shuts down whenever ctx is
// done, whichever channel woke it, so it must not do so when the caller has
// already called Server.Shutdown during the run: that would run every
// OnShutdown hook a second time.
//
// The order is forced with an engine whose Listen, like the native engines',
// keeps running for a while after its context is cancelled (their worker
// teardown). The caller shuts down directly, and cancels ctx while Listen is
// still tearing down, so the watcher wakes on ctx.Done() with listenDone still
// open: the exact case where only the guard stands between it and a second
// Shutdown. Without the guard the hook runs twice in every run.
//
// Since celeris#703 the direct Shutdown waits for Listen to return before it
// runs the hooks, so it is made on its own goroutine and is still in progress,
// its hooks not yet run, when ctx is cancelled.
func TestStartContextWatcherDoesNotRepeatADirectShutdown(t *testing.T) {
	s := New(Config{Engine: Std, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	var hookRuns atomic.Int32
	s.OnShutdown(func(context.Context) { hookRuns.Add(1) })

	eng := newTeardownEngine()
	s.publishEngine(eng)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.listenUntilCancelled(ctx, eng) }()
	<-eng.listening

	direct := make(chan error, 1)
	go func() { direct <- s.Shutdown(context.Background()) }()
	// The direct Shutdown has claimed the shutdown once it has cancelled
	// Listen's context: it marks itself before it runs anything.
	<-eng.cancelled
	// This mid-run check is a racy witness for the celeris#703 revert, not its
	// detector. A Shutdown that does not wait for Listen runs its hook a few
	// microseconds after cancelling Listen's context, so this read sees 0 only
	// when the hook has not run yet; the race is why it is not deterministic.
	// The deterministic detector is TestShutdownRunsHooksOnlyAfterListenReturns.
	// What this test pins is the final count below, which is deterministic
	// against the watcher guard's removal.
	if n := hookRuns.Load(); n != 0 {
		t.Fatalf("the hook ran %d times while Listen was still tearing down, want 0 (celeris#703)", n)
	}
	// Listen is now tearing down and has not returned, so listenDone is
	// still open when ctx is cancelled.
	cancel()
	// Let the watcher act on the cancel before Listen returns. Its decision
	// needs no I/O, and the assertion below does not depend on this sleep
	// being long enough: without the guard a late watcher still sees ctx done
	// and repeats the Shutdown (the hook count is read after Start returns,
	// and Start waits for the watcher).
	time.Sleep(50 * time.Millisecond)
	close(eng.release)
	select {
	case err := <-direct:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the direct Shutdown did not return after Listen did")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("listenUntilCancelled: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("listenUntilCancelled did not return after Listen did")
	}
	if n := hookRuns.Load(); n != 1 {
		t.Errorf("OnShutdown hook ran %d times, want 1: the watcher repeated a Shutdown the caller had already made", n)
	}
}

// teardownEngine is an engine.Engine whose Listen, once its context is
// cancelled, waits for release before returning, the way a native engine's
// Listen keeps running through its worker teardown. listening is closed when
// Listen starts, cancelled when it has seen its context cancelled, and
// returned is set just before it returns.
type teardownEngine struct {
	listening chan struct{}
	cancelled chan struct{}
	release   chan struct{}
	returned  atomic.Bool
}

func newTeardownEngine() *teardownEngine {
	return &teardownEngine{
		listening: make(chan struct{}),
		cancelled: make(chan struct{}),
		release:   make(chan struct{}),
	}
}

func (e *teardownEngine) Listen(ctx context.Context) error {
	close(e.listening)
	<-ctx.Done()
	close(e.cancelled)
	<-e.release
	e.returned.Store(true)
	return nil
}
func (e *teardownEngine) Shutdown(context.Context) error { return nil }
func (e *teardownEngine) Metrics() engine.EngineMetrics  { return engine.EngineMetrics{} }
func (e *teardownEngine) Type() engine.EngineType        { return engine.Epoll }
func (e *teardownEngine) Addr() net.Addr                 { return nil }

// TestADirectShutdownAfterTheWatchersDoesNotRepeatIt is the other order: the
// cancel comes first, and the direct Shutdown after it (review of #692). A
// caller whose signal handler cancels the Start context and then calls
// Server.Shutdown, or whose main calls Shutdown once Start has returned, did
// exactly this. The watcher's guard read a counter of Shutdown calls, and a
// direct call checked nothing, so the direct call ran every OnShutdown hook a
// second time: during the watcher's Shutdown, and after it had returned.
//
// The direct call now waits for the Shutdown the watcher claimed and returns
// its result. The first hook run holds the watcher's Shutdown open while the
// direct call is made. The result does not depend on when the direct call
// gets to run: the watcher claims the shutdown before it runs the hooks, and
// the call runs any hook it is going to run before it returns.
func TestADirectShutdownAfterTheWatchersDoesNotRepeatIt(t *testing.T) {
	s := New(Config{Engine: Std, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	var hookRuns atomic.Int32
	entered := make(chan struct{})
	releaseHook := make(chan struct{})
	s.OnShutdown(func(context.Context) {
		if hookRuns.Add(1) == 1 {
			close(entered)
			<-releaseHook
		}
	})

	eng := newTeardownEngine()
	s.publishEngine(eng)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.listenUntilCancelled(ctx, eng) }()
	<-eng.listening

	cancel()
	// Since celeris#703 the watcher's Shutdown runs the hooks only once
	// Listen has returned, so let Listen finish its teardown.
	<-eng.cancelled
	close(eng.release)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(releaseHook)
		t.Fatal("the cancel never reached the OnShutdown hook: the watcher did not shut down")
	}
	direct := make(chan error, 1)
	go func() { direct <- s.Shutdown(context.Background()) }()
	close(releaseHook)
	select {
	case err := <-direct:
		if err != nil {
			t.Errorf("the direct Shutdown during the watcher's: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the direct Shutdown did not return after the watcher's Shutdown did")
	}
	if n := hookRuns.Load(); n != 1 {
		t.Errorf("a direct Shutdown during the one the cancel started: the hook ran %d times, want 1", n)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("listenUntilCancelled: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("listenUntilCancelled did not return after Listen did")
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Errorf("a Shutdown after Start returned: %v", err)
	}
	if n := hookRuns.Load(); n != 1 {
		t.Errorf("a Shutdown after Start returned: the hook ran %d times in all, want 1", n)
	}
}

// ---- from start_failure_release_test.go ----

// startFailures are the ways a Start can fail before any engine runs: in
// doPrepare, which returns before Listen is ever called.
func startFailures() []struct {
	name string
	cfg  Config
} {
	return []struct {
		name string
		cfg  Config
	}{
		{"config validation", Config{Engine: Std, MaxHeaderBytes: 100}},
		{"TrustedProxies", Config{Engine: Std, TrustedProxies: []string{"not-an-ip"}}},
		// No factory knows this engine type, so createEngine fails, after
		// doPrepare has opened the CPU monitor.
		{"createEngine", Config{Engine: EngineType(99)}},
	}
}

// listenerStarts are the entry points that take a caller's listener.
func listenerStarts() []struct {
	name  string
	start func(s *Server, ln net.Listener) error
} {
	return []struct {
		name  string
		start func(s *Server, ln net.Listener) error
	}{
		{"StartWithListener", func(s *Server, ln net.Listener) error { return s.StartWithListener(ln) }},
		{"StartWithListenerAndContext", func(s *Server, ln net.Listener) error {
			return s.StartWithListenerAndContext(context.Background(), ln)
		}},
	}
}

// TestFailedStartClosesTheSuppliedListener pins celeris#737. StartWithListener
// and StartWithListenerAndContext tell the caller not to close the listener
// it hands over, and a start that failed before its engine ran returned the
// error with that listener still open: bound and listening, so the kernel kept
// completing handshakes into a backlog nothing would ever accept. It must be
// closed, and a client dialling its address refused.
//
// A second call on the same server returns the first call's error without
// running doPrepare again, and must close the listener it is handed as well.
func TestFailedStartClosesTheSuppliedListener(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, f := range startFailures() {
		for _, entry := range listenerStarts() {
			t.Run(f.name+"/"+entry.name, func(t *testing.T) {
				cfg := f.cfg
				cfg.Logger = quiet
				s := New(cfg)
				for call := 1; call <= 2; call++ {
					ln, err := net.Listen("tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatalf("listen: %v", err)
					}
					addr := ln.Addr().String()
					startErr := entry.start(s, ln)
					if startErr == nil || errors.Is(startErr, ErrAlreadyStarted) {
						_ = ln.Close()
						t.Fatalf("call %d: %s returned %v, want the start failure", call, entry.name, startErr)
					}
					// Dial before anything closes the listener: a listener the
					// failed start left open still completes the handshake into
					// its backlog, so the dial connects. Nothing here closes it
					// first, so this dial is the check that can fail (celeris#737).
					if c, derr := net.DialTimeout("tcp", addr, time.Second); derr == nil {
						_ = c.Close()
						t.Errorf("call %d: after the failed start a dial to the listener's address %s still connected", call, addr)
					}
					// Closing a listener that is already closed reports
					// net.ErrClosed; closing an open one succeeds (and tidies up).
					if cerr := ln.Close(); !errors.Is(cerr, net.ErrClosed) {
						t.Errorf("call %d: %s failed (%v) and left the supplied listener open (celeris#737)", call, entry.name, startErr)
					}
				}
			})
		}
	}
}

// TestErrAlreadyStartedLeavesTheListenerToTheCaller is the boundary of the
// celeris#737 fix: a call that finds the server already started does not own
// the listener it was handed. It may be the listener the running server
// serves on (std uses it directly), so closing it would stop that server.
func TestErrAlreadyStartedLeavesTheListenerToTheCaller(t *testing.T) {
	for _, entry := range listenerStarts() {
		t.Run(entry.name, func(t *testing.T) {
			s := New(Config{})
			s.startOnce.Do(func() {
				var fe engine.Engine = &fakeEngine{}
				s.engineRef.Store(&fe)
			})
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			if err := entry.start(s, ln); !errors.Is(err, ErrAlreadyStarted) {
				_ = ln.Close()
				t.Fatalf("%s on a started server returned %v, want ErrAlreadyStarted", entry.name, err)
			}
			if cerr := ln.Close(); cerr != nil {
				t.Errorf("%s returned ErrAlreadyStarted and closed the caller's listener (Close: %v)", entry.name, cerr)
			}
		})
	}
}

// TestFailedStartClosesTheCPUMonitor pins the other half of celeris#737:
// doPrepare opens the CPU monitor (a /proc/stat descriptor on Linux) before it
// creates the engine, and only Shutdown closed it, which a caller whose Start
// failed has no reason to call. Every entry point shares doPrepare.
func TestFailedStartClosesTheCPUMonitor(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	entries := []struct {
		name  string
		start func(s *Server) error
	}{
		{"Start", func(s *Server) error { return s.Start() }},
		{"StartWithContext", func(s *Server) error { return s.StartWithContext(context.Background()) }},
		{"StartWithListener", func(s *Server) error {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return err
			}
			return s.StartWithListener(ln)
		}},
	}
	for _, entry := range entries {
		t.Run(entry.name, func(t *testing.T) {
			s := New(Config{Engine: EngineType(99), Addr: "127.0.0.1:0", Logger: quiet})
			err := entry.start(s)
			if err == nil {
				t.Fatalf("%s with an unknown engine type returned nil", entry.name)
			}
			s.cpuMonMu.Lock()
			mon := s.cpuMon
			s.cpuMonMu.Unlock()
			if mon != nil {
				t.Errorf("%s failed to create its engine (%v) and left the CPU monitor open (celeris#737)", entry.name, err)
				s.closeCPUMonitor()
			}
		})
	}
}

// TestStartWithoutShutdownReleasesWhatItOpened covers the rest of the
// celeris#737 class: a Start that published its engine and ran Listen, but
// ends with no Shutdown to come. Listen failed (the address is taken), or
// Shutdown was called before Start, so Listen ran on a context that was
// already cancelled and returned at once. doPrepare had opened the CPU monitor
// and started the settle re-opener (celeris#592), and only Shutdown released
// them: a descriptor and a goroutine per such Start, for the life of the
// process. Every Start* entry point now releases both once Listen has
// returned.
func TestStartWithoutShutdownReleasesWhatItOpened(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = busy.Close() }()
	busyAddr := busy.Addr().String()

	closedListener := func(t *testing.T) net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		_ = ln.Close()
		return ln
	}
	openListener := func(t *testing.T) net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		return ln
	}
	cases := []struct {
		name string
		addr string
		// listener, when set, makes the listener handed to start.
		listener func(t *testing.T) net.Listener
		// shutdownFirst: Shutdown is called before Start.
		shutdownFirst bool
		start         func(s *Server, ln net.Listener) error
		wantErr       bool
	}{
		{"Listen fails/Start", busyAddr, nil, false, func(s *Server, _ net.Listener) error { return s.Start() }, true},
		{"Listen fails/StartWithContext", busyAddr, nil, false, func(s *Server, _ net.Listener) error {
			return s.StartWithContext(context.Background())
		}, true},
		{"Listen fails/StartWithListener", "", closedListener, false, func(s *Server, ln net.Listener) error {
			return s.StartWithListener(ln)
		}, true},
		{"Shutdown first/Start", "127.0.0.1:0", nil, true, func(s *Server, _ net.Listener) error { return s.Start() }, false},
		{"Shutdown first/StartWithContext", "127.0.0.1:0", nil, true, func(s *Server, _ net.Listener) error {
			return s.StartWithContext(context.Background())
		}, false},
		{"Shutdown first/StartWithListenerAndContext", "", openListener, true, func(s *Server, ln net.Listener) error {
			return s.StartWithListenerAndContext(context.Background(), ln)
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// AsyncHandlers makes /s an adaptive route, and only adaptive
			// routes start the settle re-opener.
			s := New(Config{Engine: Std, Addr: tc.addr, AsyncHandlers: true, Logger: quiet})
			s.GET("/s", noopHandler)
			if !s.router.adaptiveRoutes["/s"] {
				t.Fatal("precondition: /s must be adaptive, or the re-opener never starts")
			}
			if tc.shutdownFirst {
				if err := s.Shutdown(context.Background()); err != nil {
					t.Fatalf("Shutdown before Start: %v", err)
				}
			}
			var ln net.Listener
			if tc.listener != nil {
				ln = tc.listener(t)
			}
			done := make(chan error, 1)
			go func() { done <- tc.start(s, ln) }()
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Start did not return")
			}
			if tc.wantErr != (err != nil) {
				t.Fatalf("Start returned %v, want an error: %v", err, tc.wantErr)
			}
			if s.loadEngine() == nil {
				t.Fatal("precondition: the engine was never published, so this is not the case under test")
			}
			if reopenerRunning(s.router) {
				t.Errorf("Start returned (%v) with the settle re-opener still running and no Shutdown to come (celeris#737)", err)
				s.router.stopSettleReopener()
			}
			s.cpuMonMu.Lock()
			mon := s.cpuMon
			s.cpuMonMu.Unlock()
			if mon != nil {
				t.Errorf("Start returned (%v) with the CPU monitor still open and no Shutdown to come (celeris#737)", err)
				s.closeCPUMonitor()
			}
		})
	}
}
