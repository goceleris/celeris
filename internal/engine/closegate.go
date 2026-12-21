package engine

import (
	"sync/atomic"
	"time"
)

// CloseGate lets the engine an adaptive switch pauses (the outgoing one) ask,
// at the end of its linger, whether it may close its listeners yet. The switch
// has already made the other engine the active one and resumed it, and that
// engine's loops re-create their listeners on their own threads; a re-create
// that fails (a descriptor limit, listen(2)) leaves the loop serving the
// connections it holds with no listener, and the port would be left with
// nothing accepting once the outgoing listeners closed. The gate holds them
// open, on the outgoing engine's own loops, for as long as the incoming engine
// is meant to accept and has no listener at all; the outgoing loops check again
// at their own pace, and close when the incoming engine has one. Nothing is
// reverted: the active engine stays the active engine.
//
// The function is set by the adaptive engine at each switch pause
// (CloseGateSetter), and is read on the loops' threads at the linger's end, off
// the request path.
type CloseGate struct {
	fn         atomic.Pointer[func() bool]
	extensions atomic.Uint64
	logAt      atomic.Int64 // monotonic ns (closeGateClock) after which Extended says to log
}

// CloseGateLogPeriod is how often a held listener is logged: one line per
// period for the whole engine, however many loops hold and however often they
// check again. A variable so a test can shorten it.
var CloseGateLogPeriod = 30 * time.Second

var closeGateEpoch = time.Now()

func closeGateClock() int64 { return int64(time.Since(closeGateEpoch)) + 1 }

// Set installs fn, or removes the gate with nil.
func (g *CloseGate) Set(fn func() bool) {
	if fn == nil {
		g.fn.Store(nil)
		return
	}
	g.fn.Store(&fn)
}

// Hold reports whether the listeners must stay open now.
func (g *CloseGate) Hold() bool {
	if g == nil {
		return false
	}
	if f := g.fn.Load(); f != nil {
		return (*f)()
	}
	return false
}

// Extended counts one extension (a loop kept its listener open at the end of
// its linger) and reports whether the caller should log it: true at most once
// per CloseGateLogPeriod.
func (g *CloseGate) Extended() (logIt bool) {
	g.extensions.Add(1)
	now := closeGateClock()
	for {
		at := g.logAt.Load()
		if now < at {
			return false
		}
		if g.logAt.CompareAndSwap(at, now+int64(CloseGateLogPeriod)) {
			return true
		}
	}
}

// Extensions is the number of extensions counted.
func (g *CloseGate) Extensions() uint64 { return g.extensions.Load() }

// CloseGateSetter is implemented by an engine that can hold its listeners open
// past a pause's linger (the epoll and io_uring engines). The adaptive engine
// calls SetCloseGate with the outgoing engine at each switch.
type CloseGateSetter interface {
	SetCloseGate(fn func() bool)
}

// ListenerWatcher is implemented by an engine that can say whether it is meant
// to accept and has no listener at all (the incoming engine of a switch).
type ListenerWatcher interface {
	// ListenerCount is the number of the engine's loops that hold an open
	// listener, derived from the loops' own flags.
	ListenerCount() int
	// LacksListener is true when the engine is not paused, has started loops and
	// none of them holds a listener. A paused engine (a user's PauseAccept) is
	// not meant to accept, so it never lacks one.
	LacksListener() bool
}
