// Package limit is the server-wide connection limit behind Config.MaxConns.
//
// One [Limiter] exists per server. Every engine loop (epoll), worker
// (io_uring) and listener (std), and both sub-engines of the adaptive engine,
// share it, so the limit is on the connections open in the whole server and a
// switch of engines can neither reset nor double the count. A server whose
// Config.MaxConns is 0 has no limiter at all: [New] returns nil and the engines
// test the pointer, the only cost of the feature on that path.
//
// The count is the number of slots held. A slot is taken with [Limiter.TryAcquire]
// before a connection is accepted (epoll, std) or at its accept completion
// (io_uring, while there is headroom) and given back with [Limiter.Release] when
// the connection ends: when the engine closes it, when the net.Conn of a
// hijacked connection is closed ([WrapConn]), or when an accept that took a slot
// found no connection. A connection handed between engines keeps its slot.
//
// A loop that finds no slot stops accepting and waits in the kernel's accept
// queue for a wake: it registers a [Waiter] and is woken by the Release that
// takes the count from the limit to one below it.
package limit

import (
	"sync"
	"sync/atomic"
)

// Limiter counts open connections against a maximum. The zero value is not
// usable; build one with [New]. All methods are safe for concurrent use.
type Limiter struct {
	max   int64
	count atomic.Int64

	// waiters is the copy-on-write list of registered waiters, read by the
	// Release that crosses the limit and written (under mu) by NewWaiter and
	// Waiter.Close.
	waiters atomic.Pointer[[]*Waiter]
	mu      sync.Mutex
}

// New returns a limiter for n open connections, or nil when n is not
// positive (no limit). Callers hold the nil and test it; no method is safe on
// a nil Limiter.
func New(n int) *Limiter {
	if n <= 0 {
		return nil
	}
	return &Limiter{max: int64(n)}
}

// Max reports the limit.
func (l *Limiter) Max() int64 { return l.max }

// Count reports the slots held now.
func (l *Limiter) Count() int64 { return l.count.Load() }

// Headroom reports how many slots are free now (never negative).
func (l *Limiter) Headroom() int64 {
	if h := l.max - l.count.Load(); h > 0 {
		return h
	}
	return 0
}

// TryAcquire takes a slot and reports whether there was one: a compare and
// swap that never takes the count above the limit, so two loops crossing the
// limit together cannot both pass it.
func (l *Limiter) TryAcquire() bool {
	for {
		n := l.count.Load()
		if n >= l.max {
			return false
		}
		if l.count.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// Release gives a slot back. It is called once for each successful
// TryAcquire. The Release that takes the count from the limit to one below it
// wakes the waiters that are gated; any other Release is one atomic add and a
// compare.
func (l *Limiter) Release() {
	if l.count.Add(-1) == l.max-1 {
		l.wake()
	}
}

// wake wakes every gated waiter (the gated flag is cleared first, by the
// waker, so a waiter is woken once per gate).
func (l *Limiter) wake() {
	p := l.waiters.Load()
	if p == nil {
		return
	}
	for _, w := range *p {
		if w.gated.CompareAndSwap(true, false) {
			w.wake()
		}
	}
}

// Waiter is one acceptor's place in the limiter's wake list: an epoll loop, an
// io_uring worker, a std listener. Its Gate, Gated and Close are for that
// acceptor's goroutine; the wake callback runs on whichever goroutine released
// the slot and must not block (an eventfd write, a non-blocking channel send).
type Waiter struct {
	l     *Limiter
	wake  func()
	gated atomic.Bool
}

// NewWaiter registers an acceptor. wake is called, from the releasing
// goroutine, each time the waiter is gated and a slot frees. Close it when
// the acceptor ends.
func (l *Limiter) NewWaiter(wake func()) *Waiter {
	w := &Waiter{l: l, wake: wake}
	l.mu.Lock()
	var next []*Waiter
	if p := l.waiters.Load(); p != nil {
		next = append(next, *p...)
	}
	next = append(next, w)
	l.waiters.Store(&next)
	l.mu.Unlock()
	return w
}

// Gate is what an acceptor calls when TryAcquire has failed. It publishes the
// gate and then tries once more, which closes the window in which the Release
// that frees a slot runs between the failed TryAcquire and the publication
// (that Release would find no gated waiter, and the acceptor would sleep with
// a slot free). It reports true if the retry took a slot (the acceptor goes on,
// holding it) and false if the acceptor is gated: it must stop accepting until
// the wake, or until [Waiter.Gated] reads false.
func (w *Waiter) Gate() bool {
	w.gated.Store(true)
	if w.l.TryAcquire() {
		// A Release may have cleared the gate and woken us already; the wake
		// is then spurious, which is harmless.
		w.gated.Store(false)
		return true
	}
	return false
}

// Gated reports whether the waiter is gated and not yet woken.
func (w *Waiter) Gated() bool { return w.gated.Load() }

// Close takes the waiter out of the wake list. Idempotent.
func (w *Waiter) Close() {
	w.l.mu.Lock()
	defer w.l.mu.Unlock()
	p := w.l.waiters.Load()
	if p == nil {
		return
	}
	next := make([]*Waiter, 0, len(*p))
	for _, o := range *p {
		if o != w {
			next = append(next, o)
		}
	}
	w.l.waiters.Store(&next)
	w.gated.Store(false)
}
