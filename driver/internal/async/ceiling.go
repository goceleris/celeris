package async

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// The pool's ceiling at the server's connection limit.
//
// A pool with WaitAtRefusal set treats a dial error the driver classifies as
// the server's connection limit (PostgreSQL's SQLSTATE 53300) as the pool's
// ceiling, not the caller's error, while it holds at least one connection
// open or being opened (a dial in flight). The refused acquirer's semaphore slot stays in the semaphore as
// a held token, so the pool's concurrency becomes MaxOpen minus the held
// tokens; the pool tops the held tokens up to MaxOpen minus the connections it
// has open at that moment, and the acquirer waits on the semaphore exactly as
// Acquire waits at MaxOpen. A release then lets it in, and it takes the
// released connection from the idle lists.
//
// Accounting (every change under ceiling.mu):
//   - len(p.sem) == acquirers holding a slot + held + the connections the
//     health check holds off its lists (one slot each, healthSweep). Each
//     party releases only the slots it took, so the ceiling's own count of
//     held tokens stays exact.
//   - held >= waiting: each acquirer waiting at the ceiling owns one held
//     token, which on a time-out, a close or a probe wake-up becomes the slot
//     that Acquire releases or the acquirer dials with again. Probes, the
//     close and the top-up release only tokens nobody owns (held - waiting).
//   - p.openCount does not count a waiting acquirer: the ceiling does not
//     touch p.openCount. The pool's own dial under it (capDialer, maxopen.go)
//     counts a connection from before its dial, against MaxOpen, and takes
//     the count back when the dial fails, so a refused acquirer is no longer
//     counted while it waits, and its next dial is counted against MaxOpen
//     like any other.
//
// Growing again: a probe lifts the ceiling by one connection
// ceilingProbeFirst after it forms (the intervals run 100, 200, 400, 800,
// 1600 ms, then 2 s while each probe is refused): it releases one held token (or, when every
// held token is owned by a waiter, wakes one waiter to dial). A refused dial
// after a probe doubles the interval, up to ceilingProbeMax; a dial that
// succeeds after a probe resets it and runs the next probe at once, so the
// pool grows one connection per successful dial while the server accepts.
// With no acquirer to use a released token, the held tokens drain one per
// interval and the probes stop at zero.
const (
	ceilingProbeFirst = 100 * time.Millisecond
	ceilingProbeMax   = 2 * time.Second
)

// Pool[C] has no field and no method for the ceiling: its state lives in the
// dial closure (and in the probe timer's), so Pool's layout, its methods and
// their instructions are those of a pool without it. The methods of a generic
// type share one dictionary per instantiation, and a new method or a generic
// call in one would add entries that move the ones Acquire, acquireInner and
// Release load; so WaitAtRefusal is a function and the rest are methods of
// ceiling[C]. Close does not call the ceiling, but it closes p.hcStop when the
// pool runs a health check (HealthCheck > 0): one goroutine per ceiling waits
// on it and releases the ceiling at once (closeLocked). Without a health check
// the probe timer sees the pool closed at its next run (within
// ceilingProbeMax). Either way the waiters return the pool's closed error
// (closedErr: the one WaitAtRefusal was given, or ErrPoolClosed), and the
// callers queued in Acquire behind the held tokens get in and return it too
// (dialAtCeiling checks p.closed before it dials).

type ceiling[C Conn] struct {
	p       *Pool[C]
	refused func(error) bool
	dial    func(ctx context.Context, workerID int) (C, error)
	done    chan struct{} // closed once the pool is seen closed (closeLocked)
	wakeOne chan struct{} // a probe wakes one waiter (buffer 1)

	mu       sync.Mutex
	held     int           // tokens in p.sem that stand for refused connections
	waiting  int           // acquirers waiting at the ceiling (each owns a held token)
	wakeAll  chan struct{} // closed when a refusal finds nothing open
	interval time.Duration // the probe interval
	probed   bool          // a probe ran and no dial has answered since
	armed    bool          // the probe timer is pending
	closed   bool
	timer    *time.Timer

	// closedErr is what a dial returns once the pool is closed: the driver's
	// own sentinel, so that its callers can match it with errors.Is. It is
	// set once, before the pool is used (the last field, so that the others
	// keep their offsets).
	closedErr error
}

// WaitAtRefusal makes the pool wait at the server's connection limit: a dial
// error for which refused reports true, while the pool holds at least one
// connection open or being opened, makes the acquirer wait for a pooled
// connection (under its context, as at MaxOpen) instead of returning the error,
// and the pool keeps the number it has open as its ceiling until a probe finds
// room (see ceiling.go). With none, the error is returned. It
// does nothing on a pool without MaxOpen (no semaphore to wait on): the error
// is returned there. Call it once, before the pool is used.
//
// closedErr is the error a dial returns once the pool is closed, to a caller
// that waits at the ceiling or that was queued in Acquire when Close ran (nil
// means ErrPoolClosed). Such a caller does not dial: a driver passes its own
// sentinel so that the error matches it with errors.Is.
func WaitAtRefusal[C Conn](p *Pool[C], refused func(error) bool, closedErr error) {
	waitAtRefusal(p, refused, closedErr)
}

// waitAtRefusal is WaitAtRefusal; it returns the ceiling (nil when it did
// nothing) for the tests.
func waitAtRefusal[C Conn](p *Pool[C], refused func(error) bool, closedErr error) *ceiling[C] {
	if refused == nil || p.sem == nil {
		return nil
	}
	if closedErr == nil {
		closedErr = ErrPoolClosed
	}
	c := &ceiling[C]{
		p:         p,
		refused:   refused,
		closedErr: closedErr,
		dial:      p.dial,
		done:      make(chan struct{}),
		wakeOne:   make(chan struct{}, 1),
		wakeAll:   make(chan struct{}),
		interval:  ceilingProbeFirst,
	}
	p.dial = c.dialAtCeiling
	if p.hcStop != nil {
		go func() {
			<-p.hcStop
			c.mu.Lock()
			c.closeLocked()
			c.mu.Unlock()
		}()
	}
	return c
}

// dialAtCeiling is the pool's dial when WaitAtRefusal is set. acquireInner
// calls it with a semaphore slot held; every error return leaves nothing
// counted in openCount for the caller (capDialer takes back the count of a
// failed dial) and one slot for Acquire to release.
func (c *ceiling[C]) dialAtCeiling(ctx context.Context, workerID int) (C, error) {
	var zero C
	p := c.p
	if p.closed.Load() {
		return zero, c.closedErr
	}
	for {
		conn, err := c.dial(ctx, workerID)
		if err == nil {
			// conn is a new connection, or, when the pool is at MaxOpen, an
			// idle one that capDialer took instead of dialling. dialed
			// treats both as room: at MaxOpen the pool already has MaxOpen
			// connections open or being dialled, so there is nothing below
			// MaxOpen left to probe for, and a held token would only keep an
			// open connection from being used. Releasing held tokens sooner
			// cannot take the pool over MaxOpen (capDialer counts every dial
			// against it).
			c.dialed(p)
			return conn, nil
		}
		if !c.refused(err) {
			c.failed(p)
			return zero, err
		}
		wakeAll, open, ok := c.hold(p)
		if !ok {
			// Nothing open: the server's error, as before.
			return zero, err
		}
		// This acquirer's slot is now a held token it owns. Wait as
		// Acquire waits at MaxOpen.
		select {
		case p.sem <- struct{}{}:
			c.leave(p, false)
			if closedChan(wakeAll) {
				// Nothing open after all, in the same instant: no dial
				// again. The token this caller held is unowned now; one
				// unowned token goes, and Acquire releases the new slot.
				c.giveBack(p)
				return zero, err
			}
		case <-c.wakeOne:
			c.leave(p, true)
			if closedChan(wakeAll) {
				return zero, err
			}
		case <-wakeAll:
			// Nothing open and no dial in flight any more: the server's
			// error, as with nothing open from the start.
			c.leave(p, true)
			return zero, err
		case <-c.done:
			c.leave(p, true)
			return zero, c.closedErr
		case <-ctx.Done():
			c.leave(p, true)
			return zero, fmt.Errorf("celeris/pool: acquire blocked and timed out (MaxOpen=%d, held at %d open by the server's connection limit): %w (the server refused a new connection: %w)", p.cfg.MaxOpen, open, ctx.Err(), err)
		}
		if p.closed.Load() {
			return zero, c.closedErr
		}
		// A slot: a released connection, or a dial when there is none (one
		// closed instead of coming back, or a probe made room).
		if conn, ok := c.popAnyIdle(workerID); ok {
			return conn, nil
		}
		if ctx.Err() != nil {
			return zero, fmt.Errorf("celeris/pool: acquire blocked and timed out (MaxOpen=%d, held at %d open by the server's connection limit): %w (the server refused a new connection: %w)", p.cfg.MaxOpen, open, ctx.Err(), err)
		}
	}
}

// closedChan reports whether ch is closed (it is only ever closed, never sent
// on).
func closedChan(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// giveBack releases one unowned held token: a waiter that got a new slot and
// leaves with an error gives its old token back.
func (c *ceiling[C]) giveBack(p *Pool[C]) {
	c.mu.Lock()
	c.releaseFree(p, 1)
	c.mu.Unlock()
}

// popAnyIdle takes an idle connection, the hinted worker's first.
func (c *ceiling[C]) popAnyIdle(workerID int) (C, bool) {
	p := c.p
	nw := len(p.perWorker)
	now := time.Now()
	for i := 0; i < nw; i++ {
		if conn, ok := p.popIdle((workerID+i)%nw, now); ok {
			return conn, true
		}
	}
	var zero C
	return zero, false
}

// hold records a refusal. The caller is not counted in openCount (capDialer
// took the count of its refused dial back) and it holds one slot. With at
// least one connection open (established, or a dial in flight whose outcome
// is not known yet: at a cold start every
// connection the server counts may still be in its startup) the slot becomes
// a held token the caller owns, the held tokens are set to MaxOpen minus the
// connections open now (as far as free room and unowned tokens allow), and it
// returns the channel that says "nothing open after all" and the open count.
// With none it gives up: see nothingOpen.
func (c *ceiling[C]) hold(p *Pool[C]) (chan struct{}, int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.closed.Load() {
		c.closeLocked()
	}
	if c.closed {
		return nil, 0, false
	}
	open := atomic.LoadInt64(&p.openCount)
	if open <= 0 {
		c.nothingOpen(p)
		return nil, 0, false
	}
	c.held++
	c.waiting++
	target := p.cfg.MaxOpen - int(open)
	for c.held < target {
		select {
		case p.sem <- struct{}{}:
			c.held++
			continue
		default:
		}
		break
	}
	if c.held > target {
		c.releaseFree(p, c.held-target)
	}
	if c.probed {
		c.probed = false
		c.interval = min(2*c.interval, ceilingProbeMax)
	}
	c.arm(p)
	return c.wakeAll, int(open), true
}

// nothingOpen: the pool has no connection and no dial in flight, so the
// server's refusal is the answer. It releases every unowned held token and
// wakes every waiter, each of which returns its own refusal.
func (c *ceiling[C]) nothingOpen(p *Pool[C]) {
	c.releaseFree(p, c.held)
	if c.waiting > 0 {
		close(c.wakeAll)
		c.wakeAll = make(chan struct{})
	}
}

// failed records a dial that failed with an error that is not a refusal; the
// caller is no longer counted in openCount (capDialer took it back). If it
// was the last dial in flight and nothing is established, the waiters get
// their refusals (nothingOpen).
func (c *ceiling[C]) failed(p *Pool[C]) {
	c.mu.Lock()
	if !c.closed && c.waiting > 0 && atomic.LoadInt64(&p.openCount) <= 0 {
		c.nothingOpen(p)
	}
	c.mu.Unlock()
}

// leave ends a wait. own: the caller's held token becomes its slot again (a
// wake-up, a close, a time-out); otherwise it got a new slot and its token
// stays held, unowned.
func (c *ceiling[C]) leave(p *Pool[C], own bool) {
	c.mu.Lock()
	c.waiting--
	if own {
		c.held--
	}
	if c.closed {
		// After Close no token is held for later: a waiter that got a new
		// slot leaves its old token unowned here.
		c.releaseFree(p, c.held)
	}
	if c.held == 0 {
		c.interval = ceilingProbeFirst
		c.probed = false
	}
	c.mu.Unlock()
}

// dialed records a dial that succeeded: after a probe, the server had room,
// so the next probe runs now.
func (c *ceiling[C]) dialed(p *Pool[C]) {
	c.mu.Lock()
	if c.probed {
		c.probed = false
		c.interval = ceilingProbeFirst
		c.probeLocked(p)
	}
	c.mu.Unlock()
}

// releaseFree releases up to n held tokens that no waiter owns.
func (c *ceiling[C]) releaseFree(p *Pool[C], n int) {
	for ; n > 0 && c.held > c.waiting; n-- {
		select {
		case <-p.sem:
			c.held--
		default:
			return
		}
	}
	if c.held == 0 {
		c.interval = ceilingProbeFirst
		c.probed = false
	}
}

// probeLocked lifts the ceiling by one: it releases an unowned held token (a
// blocked acquirer, or the next one, gets the slot and dials when no
// connection is idle), or wakes one waiter when every held token is owned.
func (c *ceiling[C]) probeLocked(p *Pool[C]) {
	if c.closed || c.held == 0 {
		return
	}
	if c.held > c.waiting {
		c.releaseFree(p, 1)
	} else {
		select {
		case c.wakeOne <- struct{}{}:
		default:
		}
	}
	c.probed = true
}

// arm schedules the next probe if none is pending and tokens are held.
func (c *ceiling[C]) arm(p *Pool[C]) {
	if c.armed || c.closed || c.held == 0 {
		return
	}
	c.armed = true
	if c.timer == nil {
		c.timer = time.AfterFunc(c.interval, func() { c.probe(p) })
		return
	}
	c.timer.Reset(c.interval)
}

// probe is the timer's: one probe, then the next one an interval later; on a
// closed pool, the close.
func (c *ceiling[C]) probe(p *Pool[C]) {
	c.mu.Lock()
	c.armed = false
	if p.closed.Load() {
		c.closeLocked()
	} else {
		c.probeLocked(p)
		c.arm(p)
	}
	c.mu.Unlock()
}

// closeLocked, once the pool is closed: no more probes, the unowned held
// tokens are released and every waiter is woken (each returns closedErr,
// its own token becoming the slot Acquire releases).
func (c *ceiling[C]) closeLocked() {
	if c.closed {
		return
	}
	c.closed = true
	if c.timer != nil {
		c.timer.Stop()
	}
	c.releaseFree(c.p, c.held)
	close(c.done)
}
