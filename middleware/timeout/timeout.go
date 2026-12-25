package timeout

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/safefmt"
)

var chanPool = sync.Pool{New: func() any { return make(chan error, 1) }}

// New creates a timeout middleware with the given config.
func New(config ...Config) celeris.HandlerFunc {
	cfg := defaultConfig
	if len(config) > 0 {
		cfg = config[0]
	}
	cfg = applyDefaults(cfg)

	var skip celeris.SkipHelper
	skip.Init(cfg.SkipPaths, cfg.Skip)

	dur := cfg.Timeout
	timeoutFunc := cfg.TimeoutFunc
	errHandler := cfg.ErrorHandler
	preemptive := cfg.Preemptive
	timeoutErrors := cfg.TimeoutErrors

	if preemptive {
		return preemptiveHandler(&skip, dur, timeoutFunc, errHandler, timeoutErrors)
	}

	return func(c *celeris.Context) error {
		if skip.ShouldSkip(c) {
			return c.Next()
		}

		d := dur
		if timeoutFunc != nil {
			if td := timeoutFunc(c); td > 0 {
				d = td
			}
		}

		// Lazy-deadline wrap: avoids the eager [context.WithTimeout]
		// timer allocation when the handler completes synchronously
		// without observing ctx.Done(). Promotes to a real
		// context.WithDeadline on first Done() access (e.g. by an
		// http.Client or downstream goroutine watching for cancel),
		// preserving full semantics for handlers that need it.
		origCtx := c.Context()
		lazy := newLazyDeadlineCtx(origCtx, time.Now().Add(d))
		c.SetContext(lazy)

		// A panic in the handler unwinds through here to whatever recovers
		// it above: the request context must not stay the lazy one, and a
		// timer the handler promoted by reading Done() must not run out its
		// deadline (celeris#888). The normal path restores and releases
		// explicitly, before the reads below, and clears the flag.
		unwinding := true
		defer func() {
			// Not for a detached request: see below.
			if unwinding && ctxkit.DetachedHeaders(c) == nil {
				c.SetContext(origCtx)
				lazy.release()
			}
		}()

		err := c.Next()

		unwinding = false
		// A detached request (DetachedHeaders is not nil) has handed its
		// Context, and the request context on it, to a goroutine that may
		// still be running: neither is written here. Releasing the context
		// would end an SSE stream the moment its handler returned. The
		// context is not pooled, and a timer it armed ends by itself at the
		// deadline, which ends what still runs on it.
		detached := ctxkit.DetachedHeaders(c) != nil
		if !detached {
			c.SetContext(origCtx)
			lazy.release()
		}

		// A request detached or taken over below, with nothing buffered, is
		// no longer this middleware's to answer, past the deadline or not:
		// an error of its own marks a detached request failed and cuts its
		// stream.
		if ctxkit.TakenUnbuffered(c) {
			return err
		}

		// Done() may have promoted lazy.realCtx; trust its Err first.
		// Otherwise fall back to wall-clock check so a handler that
		// merely overran the deadline (without observing Done()) still
		// reports as a timeout.
		var late bool
		switch {
		case detached:
			// Under the lock: the goroutine may be arming the timer.
			late = lazy.Err() == context.DeadlineExceeded
		case lazy.realCtx != nil:
			late = lazy.realCtx.Err() == context.DeadlineExceeded
		default:
			late = lazy.expired()
		}
		if late {
			if committed(c) {
				return ErrServiceUnavailable
			}
			return safeErrHandler(c, context.DeadlineExceeded, errHandler)
		}

		if err != nil && isTimeoutError(err, timeoutErrors) {
			if committed(c) {
				return ErrServiceUnavailable
			}
			return safeErrHandler(c, err, errHandler)
		}

		return err
	}
}

// committed reports whether the response is under way, so the timeout can no
// longer be answered. A response "written" only because the handler took a
// StreamWriter it never used has sent nothing: it is given back and is still
// ours to answer (celeris#835, #888). Called only once the handler has
// returned, and only on the paths that answer the timeout.
func committed(c *celeris.Context) bool {
	return c.IsWritten() && !ctxkit.ReclaimUnusedStreamWriter(c)
}

// safeErrHandler calls the error handler with panic recovery. If the error
// handler itself panics, a generic 503 is returned (mirroring the nested
// recovery pattern used by recovery middleware).
func safeErrHandler(c *celeris.Context, triggerErr error, handler func(*celeris.Context, error) error) (retErr error) {
	defer func() {
		if r := recover(); r != nil {
			retErr = ErrServiceUnavailable
		}
	}()
	return handler(c, triggerErr)
}

// isTimeoutError checks if err matches any of the configured timeout-like errors.
func isTimeoutError(err error, timeoutErrors []error) bool {
	for _, te := range timeoutErrors {
		if errors.Is(err, te) {
			return true
		}
	}
	return false
}

// flushOrReturn handles the error handler result in preemptive mode.
// If the error handler wrote a buffered response (returned nil), flush it.
// If it returned an error, propagate the error without flushing.
func flushOrReturn(c *celeris.Context, err error) error {
	if err != nil {
		return err
	}
	return c.FlushResponse()
}

// Concurrency invariant for preemptive mode:
//
// The handler goroutine and the middleware goroutine share a single
// *celeris.Context. Safety is ensured by the done channel acting as a
// synchronization barrier:
//
//   - The handler goroutine sends exactly one value on done (either the
//     handler's return error or a panic-wrapped error), then exits.
//   - The middleware goroutine blocks on either <-done or <-childCtx.Done().
//   - On the timeout path (<-childCtx.Done()), the middleware immediately
//     blocks on <-done, waiting for the handler goroutine to finish. Only
//     after <-done returns does the middleware access c again.
//
// This guarantees: the middleware never accesses c after <-done returns
// concurrently with the handler goroutine, ensuring no concurrent Context
// access post-return.
func preemptiveHandler(
	skip *celeris.SkipHelper,
	dur time.Duration,
	timeoutFunc func(*celeris.Context) time.Duration,
	errHandler func(*celeris.Context, error) error,
	timeoutErrors []error,
) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		if skip.ShouldSkip(c) {
			return c.Next()
		}

		d := dur
		if timeoutFunc != nil {
			if td := timeoutFunc(c); td > 0 {
				d = td
			}
		}

		childCtx, cancel := context.WithTimeout(c.Context(), d)

		origCtx := c.Context()
		c.SetContext(childCtx)
		// As in cooperative mode: a request detached below keeps its context
		// and its timer. The goroutine that owns c may be reading it; the
		// timer ends at its deadline.
		defer func() {
			if ctxkit.DetachedHeaders(c) == nil {
				c.SetContext(origCtx)
				cancel()
			}
		}()

		c.BufferResponse()

		done := chanPool.Get().(chan error)
		// Drain any stale value left from a previous pool cycle.
		select {
		case <-done:
		default:
		}

		go func() {
			defer func() {
				if r := recover(); r != nil {
					done <- celeris.NewHTTPError(500, "panic: "+safefmt.Sprint(r))
				}
			}()
			done <- c.Next()
		}()

		select {
		case err := <-done:
			chanPool.Put(done)
			// Detached or taken over below with nothing buffered: nothing to
			// flush or to answer.
			if ctxkit.TakenUnbuffered(c) {
				return err
			}
			if err != nil && isTimeoutError(err, timeoutErrors) {
				return flushOrReturn(c, safeErrHandler(c, err, errHandler))
			}
			if flushErr := c.FlushResponse(); flushErr != nil {
				return flushErr
			}
			return err
		case <-childCtx.Done():
			// See concurrency invariant above: <-done serializes access
			// to c. The handler goroutine has exited once <-done returns.
			err := <-done
			chanPool.Put(done)
			// Detached or taken over below with nothing buffered: the
			// deadline is not answered.
			if ctxkit.TakenUnbuffered(c) {
				return err
			}
			// The handler may have buffered a stale response. We do NOT
			// need to explicitly discard it: errHandler's response methods
			// (JSON, String, etc.) overwrite the captured fields while
			// bufferDepth > 0, replacing the stale data. flushOrReturn
			// then flushes the errHandler's response (or propagates its
			// error without flushing).
			return flushOrReturn(c, safeErrHandler(c, context.DeadlineExceeded, errHandler))
		}
	}
}
