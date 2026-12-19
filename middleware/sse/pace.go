package sse

import (
	"errors"
	"runtime"
	"sync/atomic"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/conn"
)

// How far ahead of the client a Client paces itself on the epoll, io_uring and
// Adaptive engines over HTTP/1.1 (see [Client.Send]): once more than paceHigh
// bytes are unsent the writer waits until at most paceLow are, so the engine
// never holds more than paceHigh plus one event for a client, far below the
// 64 MiB at which it cuts a stream ([celeris.ErrStreamRefused]). They are
// variables only so that a test can make a short stream exercise the wait.
var paceHigh, paceLow atomic.Int64

// paceDefaultPolicy is the one switch of the Broker drain's pacing. True: the
// drain of every subscriber on a paced stream waits for a client that is behind,
// so the slow-subscriber policy runs for it, and so does the default one (no
// OnSlowSubscriber: Drop, or Close for a Broker with a ReplayStore). False: only a Broker with OnSlowSubscriber set paces
// its drains, and one without it is as it was before the wait existed. The
// condition is in Broker.drain and nowhere else.
const paceDefaultPolicy = true

// paceEvery is how many bytes a [Broker] subscriber's drain writes between two
// looks at how far its client is behind (see drainPaced). A variable for the
// same reason as the marks.
var paceEvery atomic.Int64

func init() {
	paceHigh.Store(4 << 20)
	paceLow.Store(1 << 20)
	paceEvery.Store(1 << 20)
}

// waitRoom is what a paced Client does before it writes: it waits, if more than
// paceHigh bytes of its response are unsent, for the engine to send the
// client's backlog down to paceLow. It returns nil when the write may go ahead
// and the error that ended the wait otherwise: c.ctx's (the client left, the
// handler returned, [Client.Close]), an error wrapping net.ErrClosed (the
// connection ended, the write timeout among the causes) or
// [celeris.ErrStreamRefused] (the engine cut the response).
//
// It is called with c.mu held, as every use of the StreamWriter is. A
// [Client.Close] that finds the lock taken cancels c.ctx first (see Close), so
// the wait never holds it past the end of the stream.
//
// Where a wait cannot help, the answer is nil and the write goes ahead as it
// did before the wait existed: before Detach (a Send before the stream has
// started is held and does not come here, celeris#1595), and on an event loop
// thread, which is a Send from a handler the engine runs
// inline on another route.
func (c *Client) waitRoom() error {
	if c.sw.Unsent() <= int(paceHigh.Load()) {
		return nil
	}
	c.waiting.Store(true)
	err := c.sw.WaitDrain(c.ctx, int(paceLow.Load()))
	c.waiting.Store(false)
	if err == nil || errors.Is(err, celeris.ErrWaitOnLoop) || errors.Is(err, celeris.ErrWaitBeforeDetach) {
		return nil
	}
	return err
}

// lockContended takes c.mu after a TryLock of it has failed (the callers write
// `if !c.mu.TryLock() { err := c.lockContended() ... }`, so the uncontended path
// is the same atomic step as Lock, with no call). The lock is the one every write
// to the stream is made under. A paced Send or drain holds it while it waits for
// the client, which can be long, so a caller on an event loop thread (a handler
// the engine runs inline, on another route) must not queue behind such a wait:
// the loop would stand still for it. It gets [celeris.ErrWaitOnLoop] at once, as
// from a full queue under [ClientPolicyBlock]; while the lock is held for an
// ordinary write, which is short, it yields and tries again. Any other caller
// waits for the lock as it always did.
func (c *Client) lockContended() error {
	if !c.paced || !conn.OnLoopThread() {
		c.mu.Lock()
		return nil
	}
	for !c.mu.TryLock() {
		if c.waiting.Load() {
			return celeris.ErrWaitOnLoop
		}
		runtime.Gosched()
	}
	return nil
}

// drainPaced is the drain of a [Broker] subscriber whose stream is paced (the
// epoll, io_uring and Adaptive engines over HTTP/1.1: see Client.paced), where
// the engine takes every write at once and the subscriber's queue would never
// fill for a slow client, so the slow-subscriber policy would never run. The
// wait belongs here, in the subscriber's own goroutine: Publish never waits.
//
// It does not look at the client's backlog per event. It counts the bytes it
// is about to write, and once per paceEvery (1 MiB) of them it takes the same
// look as a paced Send does (waitRoom): when more than paceHigh are unsent it
// waits for the engine to send the backlog down to paceLow. The queue behind
// it then fills, and the policy chosen for the Broker (Drop by default, Close by
// default with a ReplayStore, Remove) does its work. What the engine holds for one subscriber is bounded by
// paceHigh plus paceEvery plus an event, a few MiB, not by the 64 MiB at which
// it cuts a stream. A subscriber that keeps up pays, per event, one subtraction
// and one branch on a local counter; nothing is added to the subscriber or the
// Client, and Publish is untouched.
//
// The loop ends as the unpaced one does: the queue is closed (what is queued
// is written first, still paced), a write fails, or the wait ends in an error
// (the client left, the connection ended, the engine cut the stream, c's
// context is done: Client.Close and a policy Close cancel it, which frees a
// parked wait at once). A queue closed by the policy Remove, or by
// Broker.Close, does not end a wait in progress: the drain finishes what is
// queued at the client's pace, and a handler's unsubscribe joins it, as on std,
// where the write itself blocks; the server's WriteTimeout ends it for a
// client that takes nothing.
func (b *Broker) drainPaced(c *Client, s *brokerSubscriber) {
	every := paceEvery.Load()
	left := every
	for pe := range s.queue {
		left -= int64(len(pe.bytes))
		if left <= 0 {
			left = every
			if !c.waitForClient() {
				return
			}
		}
		if err := c.writePrepared(pe); err != nil {
			return
		}
	}
}

// waitForClient is the rare look of a paced Broker drain: under the Client's
// lock, as every use of the StreamWriter is, it waits for the client to read
// if it is more than paceHigh behind. It reports false when the drain must
// end: the Client is closed, or the wait ended in an error, in which case it
// cancels the Client's context as a failed write does, so the handler sees it.
func (c *Client) waitForClient() bool {
	c.mu.Lock()
	if c.state != clientOpen {
		// Before the start nothing is sent, so there is nothing to look at:
		// the drain goes on, and its next write waits for the start
		// (awaitStart, celeris#1595).
		ok := c.state == clientStarting
		c.mu.Unlock()
		return ok
	}
	err := c.waitRoom()
	c.mu.Unlock()
	if err != nil {
		c.cancel()
		return false
	}
	return true
}
