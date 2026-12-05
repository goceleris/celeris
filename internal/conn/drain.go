package conn

import (
	"context"
	"errors"
	"sync"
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

// DrainHost is the engine's view of one detached connection for Drain: its
// unsent bytes, and the error that ends a wait (nil while the connection is
// open). Both are read with the connection's detach lock held.
type DrainHost interface {
	DrainState() (unsent int, err error)
}

// Drain is the wait of one detached connection for its unsent bytes to go
// out. It is allocated by the first WaitDrain of the connection and by no
// other call, so a connection that never waits (every WebSocket and SSE
// connection, nearly every stream) carries a nil pointer in H1State and
// nothing else. All of its fields are guarded by the connection's detach lock,
// which is also the lock of its condition: Wait releases it while it sleeps,
// so the event loop and the guarded write hook proceed.
type Drain struct {
	cond    sync.Cond
	host    DrainHost
	waiters int
	want    int // the highest mark any waiter waits for
}

// NewDrain returns the wait of the connection that mu guards.
func NewDrain(mu *sync.Mutex, host DrainHost) *Drain {
	return &Drain{cond: sync.Cond{L: mu}, host: host}
}

// Wait blocks until the host's unsent bytes are at most maxUnsent, the host reports
// an error (the connection ended) or ctx is done, and returns that error or
// ctx's. The detach lock is held on entry and on return.
func (d *Drain) Wait(ctx context.Context, maxUnsent int) error {
	if maxUnsent < 0 {
		maxUnsent = 0
	}
	if done := ctx.Done(); done != nil {
		stop := context.AfterFunc(ctx, func() {
			d.cond.L.Lock()
			d.cond.Broadcast()
			d.cond.L.Unlock()
		})
		defer stop()
	}
	for {
		unsent, err := d.host.DrainState()
		if err != nil {
			return err
		}
		if unsent <= maxUnsent {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		d.waiters++
		if d.waiters == 1 || maxUnsent > d.want {
			d.want = maxUnsent
		}
		d.cond.Wait()
		d.waiters--
	}
}

// Wake wakes the waiters when the connection has ended or its unsent bytes
// have come down to the mark of one of them. The engine calls it with the
// detach lock held after a flush, a send completion or a close.
func (d *Drain) Wake() {
	if d.waiters == 0 {
		return
	}
	if unsent, err := d.host.DrainState(); err != nil || unsent <= d.want {
		d.cond.Broadcast()
	}
}
