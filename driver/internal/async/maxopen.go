package async

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"
)

// The cap on open connections (MaxOpen).
//
// MaxOpen caps the connections the pool has open: idle, in use, being dialled
// and being closed, all of them counted in p.openCount. The semaphore (p.sem)
// caps the callers that hold a connection or are getting one, and an idle
// connection holds no slot, so the semaphore alone does not cap the open
// count: a caller whose scan of the idle lists missed a connection released
// onto a list it had already passed used to dial one more, and the pool then
// held more than MaxOpen open (#1601).
//
// The pool's dial is capDialer.dial (NewPool installs it, under the ceiling's
// dial when WaitAtRefusal is set). It counts the connection in p.openCount
// BEFORE it dials, and only while the count is below MaxOpen; a failed dial
// takes the count back. A caller at the cap does not dial: it looks again,
// with every worker's idle list locked at once (lookAgain), and takes the idle
// connection it finds there or, when there is none, counts its dial while the
// lists are still locked.
//
// Why the look with the lists locked finds a connection or room, so that a
// caller at the cap never waits for one. Every connection counted in
// p.openCount is on an idle list or belongs to a caller that holds a
// semaphore slot: a connection in use, a dial in flight (counted from before
// the dial), a connection being closed (Release, Discard, popIdle's eviction
// and lookAgain's close it and take the count back before they free the
// slot), or one the health check has taken off its list to ping (the sweep
// holds a slot for each, healthSweep). A slot holder has at most one of them
// per slot, and the ceiling's held tokens are slots with none. The caller at
// the cap holds a slot of its own with none, and there are MaxOpen slots, so
// the others hold at most MaxOpen-1 of them. So while no connection is idle
// the count is at most MaxOpen-1, and it stays there while the caller holds
// the locks, since no connection can become idle without one of them. Either
// the look finds an idle connection, or its count succeeds. Close does not
// break this: it closes each list's connections and takes their count back
// under that list's lock, so the look sees each of them either on its list or
// no longer counted; a Release that races Close leaves its connection on a
// list, where the look sees it too.
//
// So the wait below is not reached by the pool's own code: only by a driver
// that breaks the accounting (a connection released or discarded twice, or
// one the pool did not hand out). There the caller waits a short time and
// looks again, until the count falls, a connection comes back, the pool
// closes (ErrPoolClosed) or its context ends; it never dials past MaxOpen.
//
// Nothing here runs on a pooled hit (Acquire, acquireInner's scan, popIdle) or
// in Release: the cap is checked only on the way to a dial. capDialer is its
// own type, not a method of Pool, for the reason ceiling.go gives.

// capDialer is the pool's dial: the driver's dial counted against MaxOpen.
type capDialer[C Conn] struct {
	p   *Pool[C]
	raw func(ctx context.Context, workerID int) (C, error) // the driver's dial
}

// reserveOpen counts one more connection in *n if the count stays at most
// limit. A limit of zero or less is no cap.
func reserveOpen(n *int64, limit int) bool {
	if limit <= 0 {
		atomic.AddInt64(n, 1)
		return true
	}
	for {
		cur := atomic.LoadInt64(n)
		if cur >= int64(limit) {
			return false
		}
		if atomic.CompareAndSwapInt64(n, cur, cur+1) {
			return true
		}
	}
}

// capWaitMax bounds the wait between two looks in the state the accounting
// rules out (see above); the first wait is 50µs, and each next one doubles.
const capWaitMax = 5 * time.Millisecond

// dial returns a new connection counted in p.openCount, or, at MaxOpen, an
// idle connection. The caller holds a semaphore slot (Acquire). On an error
// nothing is counted for the caller.
func (d *capDialer[C]) dial(ctx context.Context, workerID int) (C, error) {
	var zero C
	p := d.p
	var wait time.Duration
	var timer *time.Timer
	for {
		if reserveOpen(&p.openCount, p.cfg.MaxOpen) {
			return d.dialCounted(ctx, workerID)
		}
		c, res := d.lookAgain(workerID)
		switch res {
		case lookConn:
			return c, nil
		case lookCounted:
			return d.dialCounted(ctx, workerID)
		case lookEvicted:
			continue
		}
		// lookNothing: a state the accounting rules out (see above).
		// Wait, never dial.
		if p.closed.Load() {
			return zero, ErrPoolClosed
		}
		if err := ctx.Err(); err != nil {
			return zero, fmt.Errorf("celeris/pool: acquire blocked and timed out (MaxOpen=%d): %w", p.cfg.MaxOpen, err)
		}
		if wait == 0 {
			wait = 50 * time.Microsecond
		} else {
			wait = min(2*wait, capWaitMax)
		}
		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			timer.Reset(wait)
		}
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
	}
}

// dialCounted dials with the connection already counted, and takes the count
// back if the dial fails.
func (d *capDialer[C]) dialCounted(ctx context.Context, workerID int) (C, error) {
	c, err := d.raw(ctx, workerID)
	if err != nil {
		atomic.AddInt64(&d.p.openCount, -1)
	}
	return c, err
}

const (
	lookNothing = iota // no idle connection and no room (see above)
	lookConn           // an idle connection
	lookCounted        // no idle connection; a dial is counted
	lookEvicted        // an expired connection was closed: look again now
)

// lookAgain locks every worker's idle list at once, in index order (nothing
// else holds two of these locks, so two callers here cannot wait on each
// other), and takes the most recently released connection of the first list
// that has one, the hinted worker's list first. With none it counts a dial
// before it unlocks. An expired connection it took is closed after the unlock.
func (d *capDialer[C]) lookAgain(workerID int) (C, int) {
	var zero C
	p := d.p
	nw := len(p.perWorker)
	for _, s := range p.perWorker {
		s.mu.Lock()
	}
	var c C
	found := false
	for i := 0; i < nw && !found; i++ {
		s := p.perWorker[(workerID+i)%nw]
		if n := len(s.idle); n > 0 {
			c = s.idle[n-1]
			s.idle[n-1] = zero
			s.idle = s.idle[:n-1]
			found = true
		}
	}
	counted := !found && reserveOpen(&p.openCount, p.cfg.MaxOpen)
	for _, s := range p.perWorker {
		s.mu.Unlock()
	}
	switch {
	case counted:
		return zero, lookCounted
	case !found:
		return zero, lookNothing
	}
	now := time.Now()
	if c.IsExpired(now) || c.IsIdleTooLong(now) {
		_ = c.Close()
		atomic.AddInt64(&p.openCount, -1)
		return zero, lookEvicted
	}
	return c, lookConn
}
