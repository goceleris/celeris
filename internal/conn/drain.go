package conn

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrWaitOnLoop is what a wait for a response to drain returns when it is
// asked where it cannot wait: on an event-loop thread (a handler the engine
// runs inline), which is the thread that sends the bytes, or on HTTP/2 from a
// handler that is not on the worker pool (a route not marked Async), whose
// Write buffers instead of waiting for the peer's window. The call returns at
// once and waits for nothing.
var ErrWaitOnLoop = errors.New("celeris: WaitDrain on an event loop would stall every connection of that loop: wait from a goroutine, or mark the route .Async()")

// ErrWaitBeforeDetach is what a wait for a response to drain returns on an
// HTTP/1 connection of the native engines before Context.Detach: nothing is
// sent while the handler runs, so waiting could not make progress. The call
// returns at once and waits for nothing.
var ErrWaitBeforeDetach = errors.New("celeris: WaitDrain before Detach cannot make progress: the response is sent after the handler returns, Detach the Context and write from a goroutine")

// DrainQuery is what an engine's write-error query (WriteErrQuery) adds to say
// how much of an HTTP/1 response it holds unsent and to wait for it to go
// out. The query of a connection that is not detached answers Unsent with what
// it has staged and WaitDrain with ErrWaitBeforeDetach; the detached one
// waits.
type DrainQuery interface {
	Unsent() int
	WaitDrain(ctx context.Context, maxUnsent int) error
}

// DrainHost is the engine's view of one detached connection for PollDrain: its
// unsent bytes, and the error that ends a wait (nil while the connection is
// open). Both are read with the connection's detach lock held.
type DrainHost interface {
	DrainState() (unsent int, err error)
}

// The sleeps of PollDrain. A fast drain is looked at again after drainPollFloor
// (50 microseconds at the least); a slow one after the time its queue needs to
// fall to the mark, at most drainPollCeiling. A connection that ends while a waiter
// sleeps is noticed when the sleep ends: at most drainPollCeiling late, which is
// what WaitDrain's godoc promises. At the ceiling a waiter costs the engine 20
// short lock acquisitions a second, whatever its client does; each wait starts
// with a ramp from the floor (about ten looks in its first 100 milliseconds).
const (
	drainPollFloor   = 50 * time.Microsecond
	drainPollCeiling = 50 * time.Millisecond
)

// DrainPollHook is called once per look of PollDrain at its host when it is
// not nil: a hook for the tests that count looks, which production leaves nil.
var DrainPollHook func()

// PollDrain waits for a detached connection to drain: it returns nil once
// host's unsent bytes are at most maxUnsent (a negative mark is 0), the error
// the host reports when the connection ends, or ctx's error. It reads the host
// under mu, the connection's detach lock, and sleeps between reads without
// holding it. The send paths of the engines know nothing of it: there is no
// wake to call from them, so a connection whose handler never waits carries
// nothing for it, and a waiting one costs the engine a short lock per look.
//
// The interval follows the drain. From the bytes that went out since the wait
// began it estimates the rate, and sleeps about the time the queue needs to
// fall to the mark: a client that takes 1 MiB/s with 7 MiB to go is looked at
// every few tens of milliseconds, not every millisecond. With no progress seen
// yet the sleep doubles from drainPollFloor to drainPollCeiling, which is where a
// stalled peer's waiter settles.
func PollDrain(ctx context.Context, maxUnsent int, mu *sync.Mutex, host DrainHost) error {
	if maxUnsent < 0 {
		maxUnsent = 0
	}
	var (
		timer    *time.Timer
		start    time.Time
		first    int
		delay    = drainPollFloor
		needRate bool
	)
	for {
		mu.Lock()
		unsent, err := host.DrainState()
		mu.Unlock()
		if h := DrainPollHook; h != nil {
			h()
		}
		if err != nil {
			return err
		}
		if unsent <= maxUnsent {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		now := time.Now()
		if !needRate {
			start, first, needRate = now, unsent, true
		} else {
			delay = nextDelay(delay, unsent-maxUnsent, first-unsent, now.Sub(start))
		}
		if timer == nil {
			timer = time.NewTimer(delay)
			defer timer.Stop()
		} else {
			timer.Reset(delay)
		}
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// nextDelay is the sleep after a look that found over bytes above the mark, gone
// bytes taken since the wait began, elapsed ago, and prev the last sleep. With
// progress it is the time the rest needs at the rate seen so far; without it
// (nothing taken yet, or nothing measurable) the last sleep doubled. Always in
// [drainPollFloor, drainPollCeiling].
//
// The estimate is a float64 and is clamped as one, before it becomes a
// time.Duration: converting a float64 past the int64 range is not defined, and
// on amd64 gives the most negative int64, which would put a stalled peer's wait
// at the floor (20,000 looks a second) instead of at the ceiling.
func nextDelay(prev time.Duration, over, gone int, elapsed time.Duration) time.Duration {
	if gone <= 0 || elapsed <= 0 || over <= 0 {
		if prev >= drainPollCeiling/2 {
			return drainPollCeiling
		}
		return max(prev*2, drainPollFloor)
	}
	return clampDelay(float64(over) * float64(elapsed) / float64(gone))
}

// clampDelay converts a sleep in nanoseconds to a Duration in [drainPollFloor,
// drainPollCeiling]: NaN and anything past the ceiling (+Inf included) is the
// ceiling, anything below the floor (negative and -Inf included) the floor. The
// comparisons are on the float64, so the conversion only ever sees a value in
// range.
func clampDelay(ns float64) time.Duration {
	switch {
	case ns != ns || ns >= float64(drainPollCeiling):
		return drainPollCeiling
	case ns <= float64(drainPollFloor):
		return drainPollFloor
	}
	return time.Duration(ns)
}
