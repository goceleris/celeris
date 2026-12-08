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

func init() {
	paceHigh.Store(4 << 20)
	paceLow.Store(1 << 20)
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
// did before the wait existed: before Detach, which is a Send from OnConnect,
// and on an event loop thread, which is a Send from a handler the engine runs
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
