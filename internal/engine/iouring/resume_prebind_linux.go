//go:build linux

package iouring

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// A resume of the incoming engine of an adaptive switch re-creates each
// worker's listener on the worker's own thread, some time after ResumeAccept
// returned. A failure there used to shut the worker down and close its
// long-lived connections, after the switch had committed. Now the part of the
// re-create that can fail for a reason outside the process (no descriptor
// left, a bind refused: socket, options, bind) is done before the commit, on
// the switching goroutine (Engine.PrepareResume), and the worker only listens
// (startListening, which has to run on its pinned thread: capweight.join
// records the thread's CPU and noteListenSocket finds the worker by thread)
// and arms accept. A failure after the commit, at listen(2), no longer ends
// the worker either: it keeps its connections, counts and logs, and tries
// again later (listenFailed).

// prebindFault and listenFault are test seams, nil in production. prebindFault
// is read by PrepareResume for each worker before it binds, and listenFault by
// the worker's re-create after it holds a bound socket, before it listens; a
// non-nil error from either is that stage failing for worker id.
var (
	prebindFault atomic.Pointer[func(workerID int) error]
	listenFault  atomic.Pointer[func(workerID int) error]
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

// closePrebound closes the socket PrepareResume left for this worker, if any.
// Any goroutine; the Swap makes exactly one caller the owner.
func (w *Worker) closePrebound() {
	if v := w.prebound.Swap(0); v != 0 {
		closeFD(int(v - 1))
	}
}

// createResumeListener is createListenSocket for the re-create of a resume:
// the socket PrepareResume bound for this worker when there is one, else a full
// create. Worker thread.
func (w *Worker) createResumeListener() (int, error) {
	if w.abandoned.Load() {
		w.closePrebound() // a socket PrepareResume left: nothing will listen on it
		return -1, errAbandonedStart
	}
	var fd int
	if v := w.prebound.Swap(0); v != 0 {
		fd = int(v - 1)
	} else {
		var err error
		if fd, err = bindListenSocket(w.cfg.Addr, !w.cfg.DisableDeferAccept); err != nil {
			return -1, err
		}
	}
	if h := listenFault.Load(); h != nil {
		if err := (*h)(w.id); err != nil {
			closeFD(fd)
			return -1, err
		}
	}
	if err := startListening(fd, w.cfg.Addr); err != nil {
		return -1, err
	}
	return fd, nil
}

// listenRetryDue reports whether the worker may try to re-create its listener
// now: no failure is waiting out its delay, or a resume has left a prepared
// socket. Worker thread; only evaluated while the worker has no listener.
func (w *Worker) listenRetryDue() bool {
	if w.listenRetryAt == 0 || w.prebound.Load() != 0 {
		return true
	}
	return retryNow() >= w.listenRetryAt
}

// listenFailed records a failed re-create: counted every time, logged once per
// attempt (attempts are at least listenRetryBase apart), and the next one is
// delayed. The worker keeps its connections and goes on serving them.
func (w *Worker) listenFailed(what string, err error) {
	w.errs.ListenerRecreate.Add(1)
	w.listenFails++
	delay := listenRetryBase << min(w.listenFails-1, 8)
	if delay <= 0 || delay > listenRetryMax {
		delay = listenRetryMax
	}
	w.listenRetryAt = retryNow() + int64(delay)
	w.logger.Error(what+" failed: the worker keeps its connections, serves them with no listener and retries",
		"worker", w.id, "err", err, "attempt", w.listenFails, "retry_in", delay.String())
}

// PrepareResume binds, on the calling goroutine, the socket each worker's next
// listener will use, so that a failure to make it is known before the engine
// is resumed (adaptive's performSwitchFor calls it before ResumeAccept and
// before it commits the switch). A worker that already holds a prepared socket
// keeps it. On an error nothing it made is left: every socket of this call is
// closed, the engine is untouched, and nothing was resumed. The sockets that
// were not listened on are in the bind table only, so closing them resets no
// client. engine.ResumePreparer.
func (e *Engine) PrepareResume() error {
	if e.abandonCalled.Load() {
		return errors.New("io_uring: the engine was abandoned")
	}
	e.mu.Lock()
	workers := e.workers
	e.mu.Unlock()
	var made []*Worker
	fail := func(err error) error {
		for _, w := range made {
			w.closePrebound()
		}
		e.metrics.errs.ListenerRecreate.Add(1)
		return err
	}
	for _, w := range workers {
		if w == nil || w.exited.Load() || w.prebound.Load() != 0 {
			continue
		}
		if h := prebindFault.Load(); h != nil {
			if err := (*h)(w.id); err != nil {
				return fail(fmt.Errorf("io_uring worker %d: prepare listener: %w", w.id, err))
			}
		}
		fd, err := bindListenSocket(w.cfg.Addr, !w.cfg.DisableDeferAccept)
		if err != nil {
			return fail(fmt.Errorf("io_uring worker %d: prepare listener: %w", w.id, err))
		}
		w.prebound.Store(int32(fd) + 1)
		made = append(made, w)
		// The pair of runWatched's close: a worker that ended meanwhile does
		// not take it, and one of the two closes it.
		if w.exited.Load() {
			w.closePrebound()
		}
	}
	// The pair of Abandon's mark (celeris#1573).
	if e.abandonCalled.Load() {
		return fail(errors.New("io_uring: the engine was abandoned"))
	}
	return nil
}

// AbortResume closes every socket PrepareResume left and no worker has taken:
// a switch that prepared the engine and then did not resume it.
// engine.ResumePreparer.
func (e *Engine) AbortResume() {
	e.mu.Lock()
	workers := e.workers
	e.mu.Unlock()
	closeAllPrebound(workers)
}

// closeAllPrebound closes every worker's prepared socket. Any goroutine.
func closeAllPrebound(workers []*Worker) {
	for _, w := range workers {
		if w != nil {
			w.closePrebound()
		}
	}
}
