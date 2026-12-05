package std

import (
	"net"
	"sync"

	"github.com/goceleris/celeris/internal/limit"
)

// limitListener is the std engine's side of Config.MaxConns: a slot of the
// server-wide limiter is taken before Accept is called, so that at the limit
// nothing is accepted: the connections wait in the kernel's accept queue (and
// the handshakes of those that no longer fit in it are dropped by the kernel,
// which the clients retry) until a connection closes. The connection Accept
// returns is wrapped so that closing it gives the slot back, which is also what
// holds the slot of a hijacked one until the user closes it.
//
// Accept blocks in the wait for a slot; Close wakes it with net.ErrClosed, so
// a shutdown that closes the listener ends it (net/http's Serve returns
// ErrServerClosed).
type limitListener struct {
	net.Listener
	lim  *limit.Limiter
	w    *limit.Waiter
	wake chan struct{}
	done chan struct{}
	once sync.Once
}

func newLimitListener(ln net.Listener, lim *limit.Limiter) *limitListener {
	l := &limitListener{
		Listener: ln,
		lim:      lim,
		wake:     make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	l.w = lim.NewWaiter(func() {
		select {
		case l.wake <- struct{}{}:
		default:
		}
	})
	return l
}

// Accept waits for a slot, then for a connection.
func (l *limitListener) Accept() (net.Conn, error) {
	for {
		select {
		case <-l.done:
			return nil, net.ErrClosed
		default:
		}
		if l.lim.TryAcquire() || l.w.Gate() {
			break
		}
		select {
		case <-l.wake:
		case <-l.done:
			return nil, net.ErrClosed
		}
	}
	c, err := l.Listener.Accept()
	if err != nil {
		l.lim.Release()
		return nil, err
	}
	return limit.WrapConn(c, l.lim), nil
}

// Close closes the listener, ends a wait for a slot, and takes the listener
// out of the limiter's wake list.
func (l *limitListener) Close() error {
	l.once.Do(func() {
		close(l.done)
		l.w.Close()
	})
	return l.Listener.Close()
}

// ConnLimiter returns the server-wide connection limiter of Config.MaxConns,
// nil when the user set none.
func (e *Engine) ConnLimiter() *limit.Limiter { return e.limiter }
