package celeris

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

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
