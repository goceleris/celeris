//go:build linux

package adaptive

import (
	"errors"
	"fmt"
	"sync"

	"github.com/goceleris/celeris/internal/engine"
)

// PauseAccept stops accepting new connections on every sub-engine the
// adaptive engine has built: the active one and the standby. Each sub-engine
// pauses as its own PauseAccept does (internal/engine.AcceptController):
// connections already accepted are served, those queued in the kernel's
// accept queue are drained and served, and, while TCP_DEFER_ACCEPT is on, the
// listen sockets stay open for about 1.5 s first. The two pause in parallel,
// so the call blocks for that long, not twice that long.
//
// The pause stays in force across an engine switch. A switch that finds one
// does not resume the incoming engine, so the engine that becomes active
// stays paused, and it pauses the outgoing one as it always does. It does not
// build a missing standby while the pause is in force: the new engine would
// listen, and accept, until it was paused. The switch is refused instead (one
// log line per pause) and the controller recommends it again after the
// resume. A standby that is already built is switched to.
//
// A second PauseAccept finds the listeners closed and returns at once.
// PauseAccept after Shutdown returns nil: there is nothing to pause.
//
// An error from a sub-engine is returned, wrapped with the sub-engine's name;
// when both fail, the errors are joined with the active engine's first. The
// pause is then still recorded, so a ResumeAccept undoes it and a switch
// keeps the engine that became active paused.
//
// PauseAccept and ResumeAccept do not run at the same time: a ResumeAccept
// called while a PauseAccept is waiting for the linger waits for it to
// return, where on the epoll and io_uring engines it ends the wait early.
func (e *Engine) PauseAccept() error {
	e.acceptMu.Lock()
	defer e.acceptMu.Unlock()

	e.mu.Lock()
	if e.shuttingDown {
		e.mu.Unlock()
		return nil
	}
	e.userPaused = true
	active := *e.active.Load()
	subs := [2]engine.Engine{active, e.otherSlotLocked(active)}
	e.mu.Unlock()

	// Outside mu: the wait takes the linger, and a switch or Shutdown must not
	// wait behind it. acceptMu, held across it, keeps ResumeAccept from
	// landing between the flag above and a sub-engine's pause, which would
	// leave that engine paused after the resume.
	var errs [2]error
	var wg sync.WaitGroup
	for i, sub := range subs {
		ac, ok := sub.(engine.AcceptController)
		if !ok {
			continue // an empty slot: the standby is built lazily
		}
		wg.Go(func() {
			if err := ac.PauseAccept(); err != nil {
				errs[i] = fmt.Errorf("adaptive: pause accept on %s sub-engine: %w", sub.Type(), err)
			}
		})
	}
	wg.Wait()
	return joinFirst(errs[:])
}

// ResumeAccept resumes accepting after PauseAccept, on the active engine. The
// standby is not resumed: it is paused in normal operation, after every
// switch, and resuming it would put both engines in the SO_REUSEPORT group, so
// that new connections were split between them. A ResumeAccept restores the
// state from before the PauseAccept; the next switch resumes the standby when
// it makes it active, as it always does.
//
// Without a PauseAccept in force it does nothing and returns nil. It returns
// the active engine's error, wrapped with its name; the pause is withdrawn
// either way.
//
// Each of the active engine's workers binds its listen socket again on its
// own thread after the call (engine.AcceptController).
func (e *Engine) ResumeAccept() error {
	e.acceptMu.Lock()
	defer e.acceptMu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.userPaused {
		return nil
	}
	e.userPaused = false
	e.pauseRefusalLogged = false
	active := *e.active.Load()
	ac, ok := active.(engine.AcceptController)
	if !ok {
		return nil
	}
	if err := ac.ResumeAccept(); err != nil {
		return fmt.Errorf("adaptive: resume accept on %s sub-engine: %w", active.Type(), err)
	}
	return nil
}

// otherSlotLocked returns the sub-engine slot that is not active, nil (an
// empty interface) while the lazy standby is not built. The caller holds mu.
func (e *Engine) otherSlotLocked(active engine.Engine) engine.Engine {
	if active == e.primary {
		return e.secondary
	}
	return e.primary
}

// refuseBuildWhilePausedLocked reports whether performSwitch must give up
// because it would build a standby while PauseAccept is in force: the new
// engine listens before it can be paused, and would accept. It logs the first
// refusal of a pause. Nothing else is touched: no counter moves and the
// controller keeps no record, so it recommends the switch again, and gets the
// same answer until the resume. The caller holds mu.
func (e *Engine) refuseBuildWhilePausedLocked(want engine.EngineType) bool {
	if !e.userPaused {
		return false
	}
	if !e.pauseRefusalLogged {
		e.pauseRefusalLogged = true
		e.logger.Info("refusing engine switch: accepting is paused and the standby is not built; "+
			"it would listen before it could be paused",
			"standby", want.String())
	}
	return true
}

// joinFirst returns nil for no error, the error itself for one, and the
// errors joined in order for several.
func joinFirst(errs []error) error {
	var out []error
	for _, err := range errs {
		if err != nil {
			out = append(out, err)
		}
	}
	switch len(out) {
	case 0:
		return nil
	case 1:
		return out[0]
	}
	return errors.Join(out...)
}
