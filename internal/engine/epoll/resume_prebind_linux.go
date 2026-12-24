//go:build linux

package epoll

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/engine"
)

// A resume of the incoming engine of an adaptive switch re-creates each loop's
// listener on the loop's own thread, some time after ResumeAccept returned. A
// failure there used to shut the loop down and close its long-lived
// connections, after the switch had committed. Now the part of the re-create
// that can fail for a reason outside the process (no descriptor left, a bind
// refused: socket, options, bind) is done before the commit, on the switching
// goroutine (Engine.PrepareResume), and the loop only listens (startListening,
// which has to run on its pinned thread: capweight.join records the thread's
// CPU), registers the descriptor and goes on. A failure after the commit, at
// listen(2) or epoll_ctl, no longer ends the loop either: it keeps its
// connections, counts and logs, and tries again later (listenFailed).

// prebindFault and listenFault are test seams, nil in production. prebindFault
// is read by PrepareResume for each loop before it binds, and listenFault by
// the loop's re-create after it holds a bound socket, before it listens; a
// non-nil error from either is that stage failing for loop id.
var (
	prebindFault atomic.Pointer[func(loopID int) error]
	listenFault  atomic.Pointer[func(loopID int) error]
)

// listenRetryBase and listenRetryMax bound the retry of a listener that failed
// to re-create: base, then twice that, and so on, up to max. Variables so a
// test can shorten them.
var (
	listenRetryBase = 5 * time.Second
	listenRetryMax  = 30 * time.Second
)

// retryEpoch and retryNow give listenRetryAt its clock: nanoseconds of monotonic
// time since the package started, kept as an int64 so that the field costs 8
// bytes in the struct (a time.Time costs 24).
var retryEpoch = time.Now()

func retryNow() int64 { return int64(time.Since(retryEpoch)) + 1 }

// closePrebound closes the socket PrepareResume left for this loop, if any.
// Any goroutine; the Swap makes exactly one caller the owner.
func (l *Loop) closePrebound() {
	if v := l.prebound.Swap(0); v != 0 {
		_ = unix.Close(int(v - 1))
	}
}

// createResumeListener is createListenSocket for the re-create of a resume:
// the socket PrepareResume bound for this loop when there is one, else a full
// create. Loop thread.
func (l *Loop) createResumeListener() (int, error) {
	var fd int
	if v := l.prebound.Swap(0); v != 0 {
		fd = int(v - 1)
	} else {
		var err error
		if fd, err = bindListenSocket(l.cfg.Addr, !l.cfg.DisableDeferAccept); err != nil {
			return -1, err
		}
	}
	if h := listenFault.Load(); h != nil {
		if err := (*h)(l.id); err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
	}
	if err := startListening(fd, l.cfg.Addr); err != nil {
		return -1, err
	}
	return fd, nil
}

// listenRetryDue reports whether the loop may try to re-create its listener
// now: no failure is waiting out its delay, or a resume has left a prepared
// socket. Loop thread; only evaluated while the loop has no listener.
func (l *Loop) listenRetryDue() bool {
	if l.listenRetryAt == 0 || l.prebound.Load() != 0 {
		return true
	}
	return retryNow() >= l.listenRetryAt
}

// listenFailed records a failed re-create: counted every time, logged once per
// attempt (attempts are at least listenRetryBase apart), and the next one is
// delayed. The loop keeps its connections and goes on serving them.
func (l *Loop) listenFailed(what string, err error) {
	l.errs.ListenerRecreate.Add(1)
	l.listenFails++
	delay := listenRetryBase << min(l.listenFails-1, 8)
	if delay <= 0 || delay > listenRetryMax {
		delay = listenRetryMax
	}
	l.listenRetryAt = retryNow() + int64(delay)
	l.logger.Error(what+" failed: the loop keeps its connections, serves them with no listener and retries",
		"loop", l.id, "err", err, "attempt", l.listenFails, "retry_in", delay.String())
}

// PrepareResume binds, on the calling goroutine, the socket each loop's next
// listener will use, so that a failure to make it is known before the engine
// is resumed (adaptive's performSwitchFor calls it before ResumeAccept and
// before it commits the switch). A loop that already holds a prepared socket
// keeps it. On an error nothing it made is left: every socket of this call is
// closed, the engine is untouched, and nothing was resumed. The sockets that
// were not listened on are in the bind table only, so closing them resets no
// client. engine.ResumePreparer.
func (e *Engine) PrepareResume() error {
	if e.abandoned.Load() {
		return errors.New("epoll: the engine was abandoned")
	}
	var made []*Loop
	fail := func(err error) error {
		for _, l := range made {
			l.closePrebound()
		}
		e.metrics.errs.ListenerRecreate.Add(1)
		return err
	}
	for _, l := range e.loopSnapshot() {
		if l == nil || l.exited.Load() || l.prebound.Load() != 0 {
			continue
		}
		if h := prebindFault.Load(); h != nil {
			if err := (*h)(l.id); err != nil {
				return fail(fmt.Errorf("epoll loop %d: prepare listener: %w", l.id, err))
			}
		}
		fd, err := bindListenSocket(l.cfg.Addr, !l.cfg.DisableDeferAccept)
		if err != nil {
			return fail(fmt.Errorf("epoll loop %d: prepare listener: %w", l.id, err))
		}
		l.prebound.Store(int32(fd) + 1)
		made = append(made, l)
		// The pair of runWatched's close: a loop that ended meanwhile does not
		// take it, and one of the two closes it.
		if l.exited.Load() {
			l.closePrebound()
		}
	}
	// The pair of Abandon's mark (celeris#1573), as recreateListenSocket's.
	if e.abandoned.Load() {
		return fail(errors.New("epoll: the engine was abandoned"))
	}
	return nil
}

// AbortResume closes every socket PrepareResume left and no loop has taken:
// a switch that prepared the engine and then did not resume it. engine.ResumePreparer.
func (e *Engine) AbortResume() {
	e.closeAllPrebound()
}

// closeAllPrebound closes every loop's prepared socket. Any goroutine.
func (e *Engine) closeAllPrebound() {
	for _, l := range e.loopSnapshot() {
		if l != nil {
			l.closePrebound()
		}
	}
}

// holdRecheck is how long a loop that kept its listener open at the end of its
// linger waits before it asks the gate again. A variable so a test can shorten
// it.
var holdRecheck = 250 * time.Millisecond

// holdListenerOpen is the end of a pause's linger on a loop of the engine an
// adaptive switch left: when the gate says the incoming engine is meant to
// accept and has no listener, the loop keeps its own open (it goes on accepting
// and serving, as a lingering loop does), counts the extension, logs it once per
// period, and asks again after holdRecheck. Never once the loop's context is
// cancelled (a shutdown closes listeners without asking). Loop thread.
//
// Once the gate opens, a listener that was held in a hand-over waits
// deferlinger.HandOverGrace more before it closes (celeris#1794): the incoming
// engine's join is what steers new connections away from it, so a connection it
// took just before is still in progress. A pause that is no longer a hand-over
// waits for nothing.
func (l *Loop) holdListenerOpen(ctx context.Context) bool {
	if l.gate == nil || ctx.Err() != nil || l.listenFD < 0 {
		return false
	}
	if !l.gate.Hold() {
		if l.handOver&deferlinger.HandOverOwed == 0 || !l.pause.IsHandOver() {
			return false
		}
		l.handOver = deferlinger.HandOverWaiting
		l.lingerUntil = deferlinger.After(deferlinger.HandOverGrace())
		return true
	}
	l.handOver = deferlinger.HandOverOwed
	l.lingerUntil = deferlinger.After(holdRecheck)
	if l.gate.Extended() {
		l.logger.Warn("a paused engine keeps its listeners open: the engine a switch made active has no listener (its loops could not re-create theirs); they close when it has one",
			"loop", l.id, "recheck", holdRecheck.String())
	}
	return true
}

// SetCloseGate installs the function the loops ask at the end of a pause's
// linger (engine.CloseGateSetter); nil removes it.
func (e *Engine) SetCloseGate(fn func() bool) { e.closeGate.Set(fn) }

// CloseGateExtensions is the number of times a loop kept its listener open at
// the end of a linger because the gate said so.
func (e *Engine) CloseGateExtensions() uint64 { return e.closeGate.Extensions() }

// ListenerCount is the number of loops that hold an open listener, from the
// loops' own flags (engine.ListenerWatcher).
func (e *Engine) ListenerCount() int {
	n := 0
	for _, l := range e.loopSnapshot() {
		if l != nil && l.hasListener.Load() {
			n++
		}
	}
	return n
}

// LacksListener is true when the engine is not paused, has loops and none of
// them holds a listener (engine.ListenerWatcher).
func (e *Engine) LacksListener() bool {
	return !e.acceptPaused.Load() && len(e.loopSnapshot()) > 0 && e.ListenerCount() == 0
}

var (
	_ engine.CloseGateSetter = (*Engine)(nil)
	_ engine.ListenerWatcher = (*Engine)(nil)
)
