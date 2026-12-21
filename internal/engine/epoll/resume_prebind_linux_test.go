//go:build linux

package epoll

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// Item 98, the resume rule: a resume whose listener re-create fails must not
// close live connections, and the failures that are likely are known before the
// switch commits (Engine.PrepareResume). These tests drive the epoll engine
// alone; adaptive's own tests drive the switch.

// errLines98 counts the records at Error level that a logger wrote.
type errLines98 struct{ n atomic.Int64 }

func (h *errLines98) Enabled(context.Context, slog.Level) bool { return true }
func (h *errLines98) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		h.n.Add(1)
	}
	return nil
}
func (h *errLines98) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *errLines98) WithGroup(string) slog.Handler      { return h }

type prebindRig98 struct {
	e      *Engine
	addr   string
	cancel context.CancelFunc
	exited chan struct{}
	errs   *errLines98
}

// startPrebindRig starts an epoll engine with two loops and
// DisableDeferAccept, so that a pause closes each listener at once.
func startPrebindRig98(t *testing.T) *prebindRig98 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	errs := &errLines98{}
	e, err := New(resource.Config{
		Addr:               addr,
		Protocol:           engine.HTTP1,
		Resources:          resource.Resources{Workers: 2},
		Logger:             slog.New(errs),
		DisableDeferAccept: true,
	}, idleRespHandler662{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	exited := make(chan struct{})
	go func() {
		_ = e.Listen(ctx)
		close(exited)
	}()
	r := &prebindRig98{e: e, addr: addr, cancel: cancel, exited: exited, errs: errs}
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			t.Error("engine did not stop within 10s")
		}
	})
	for dl := time.Now().Add(5 * time.Second); e.Addr() == nil && time.Now().Before(dl); {
		time.Sleep(5 * time.Millisecond)
	}
	if e.Addr() == nil {
		t.Fatal("engine never bound")
	}
	return r
}

func (r *prebindRig98) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	select {
	case <-r.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("engine did not stop within 10s")
	}
}

// openFDs98 is the number of descriptors this process has open.
func openFDs98(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	return len(ents)
}

// getOK98 sends one request on a fresh connection and reports whether it was
// answered 200.
func getOK98(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Write([]byte(queuedReq662)); err != nil {
		return false
	}
	return readOutcome662(c) == "200"
}

// eventually98 polls cond until it holds or d passes.
func eventually98(d time.Duration, cond func() bool) bool {
	for dl := time.Now().Add(d); ; time.Sleep(5 * time.Millisecond) {
		if cond() {
			return true
		}
		if time.Now().After(dl) {
			return false
		}
	}
}

func preboundCount98(e *Engine) int {
	n := 0
	for _, l := range loops662(e) {
		if l.prebound.Load() != 0 {
			n++
		}
	}
	return n
}

// TestPrepareResumeHandsTheSocketToTheLoop: after a pause, PrepareResume binds
// a socket per loop and nobody accepts on them (a dial is refused, no
// connection is queued); ResumeAccept makes the loops listen on those sockets
// (no descriptor is added beyond one listener per loop) and new connections are
// served. The slots are empty once the loops took them.
func TestPrepareResumeHandsTheSocketToTheLoop(t *testing.T) {
	r := startPrebindRig98(t)
	if !getOK98(r.addr) {
		t.Fatal("premise: the engine does not answer")
	}
	if err := r.e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	n0 := openFDs98(t)
	if err := r.e.PrepareResume(); err != nil {
		t.Fatalf("PrepareResume: %v", err)
	}
	if got := preboundCount98(r.e); got != 2 {
		t.Fatalf("slots filled = %d, want 2", got)
	}
	if got := openFDs98(t); got != n0+2 {
		t.Errorf("descriptors after PrepareResume = %d, want %d (one bound socket per loop)", got, n0+2)
	}
	if !refusedL662(r.addr) {
		t.Errorf("a dial after PrepareResume was accepted: a bound socket must not listen, nothing may queue on it")
	}
	if err := r.e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	if !eventually98(5*time.Second, func() bool { return getOK98(r.addr) }) {
		t.Fatal("no connection was served after the resume")
	}
	if !eventually98(2*time.Second, func() bool { return preboundCount98(r.e) == 0 }) {
		t.Errorf("slots still filled after the resume: %d", preboundCount98(r.e))
	}
	// The served connection's own descriptor goes with its close, a moment after
	// the client's.
	if !eventually98(2*time.Second, func() bool { return openFDs98(t) == n0+2 }) {
		t.Errorf("descriptors after the resume = %d, want %d: the loops listened on the prepared sockets", openFDs98(t), n0+2)
	}
}

// TestPrepareResumePrebindFaultLeavesNothing: a prepare that fails for the
// second loop closes the first loop's socket, leaves the engine un-resumed and
// the descriptor count as it was, and counts the failure. A later resume
// without a prepare still works.
func TestPrepareResumePrebindFaultLeavesNothing(t *testing.T) {
	r := startPrebindRig98(t)
	if err := r.e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	n0 := openFDs98(t)
	var calls atomic.Int32
	f := func(id int) error {
		calls.Add(1)
		if id == 1 {
			return errors.New("injected: no descriptor left")
		}
		return nil
	}
	prebindFault.Store(&f)
	t.Cleanup(func() { prebindFault.Store(nil) })
	err := r.e.PrepareResume()
	if err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("PrepareResume = %v, want the injected failure", err)
	}
	if got := openFDs98(t); got != n0 {
		t.Errorf("descriptors after a failed PrepareResume = %d, want %d: a socket was left", got, n0)
	}
	if got := preboundCount98(r.e); got != 0 {
		t.Errorf("slots filled after a failed PrepareResume = %d, want 0", got)
	}
	if got := r.e.Metrics().ErrorListenerRecreate; got != 1 {
		t.Errorf("ErrorListenerRecreate = %d, want 1", got)
	}
	if !refusedL662(r.addr) {
		t.Errorf("the engine accepts after a failed PrepareResume: nothing was resumed")
	}
	prebindFault.Store(nil)
	if err := r.e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	if !eventually98(5*time.Second, func() bool { return getOK98(r.addr) }) {
		t.Fatal("a resume without a prepare did not serve after a failed prepare")
	}
}

// TestResumeListenFailureKeepsTheConnections (rule: a failed re-create must not
// close live connections): keep-alive connections held across a pause are still
// served when every loop's re-create fails at listen(2); the failure is counted
// and logged once per attempt, new connections are refused while it lasts, and
// the loops listen again once the fault is gone, without a restart.
func TestResumeListenFailureKeepsTheConnections(t *testing.T) {
	oldBase, oldMax := listenRetryBase, listenRetryMax
	listenRetryBase, listenRetryMax = 60*time.Millisecond, 240*time.Millisecond
	t.Cleanup(func() { listenRetryBase, listenRetryMax = oldBase, oldMax })

	r := startPrebindRig98(t)
	const nconn = 8
	conns := make([]net.Conn, 0, nconn)
	readers := make([]*bufio.Reader, 0, nconn)
	for range nconn {
		c, err := net.DialTimeout("tcp", r.addr, time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		conns = append(conns, c)
		readers = append(readers, bufio.NewReader(c))
	}
	serve := func(i int) error {
		_ = conns[i].SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := conns[i].Write([]byte(queuedReq662)); err != nil {
			return err
		}
		resp, err := http.ReadResponse(readers[i], nil)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			return errors.New(resp.Status)
		}
		return nil
	}
	for i := range conns {
		if err := serve(i); err != nil {
			t.Fatalf("premise: connection %d: %v", i, err)
		}
	}

	if err := r.e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	var fail atomic.Bool
	fail.Store(true)
	f := func(int) error {
		if fail.Load() {
			return errors.New("injected: listen failed")
		}
		return nil
	}
	listenFault.Store(&f)
	t.Cleanup(func() { listenFault.Store(nil) })
	before := r.errs.n.Load()
	if err := r.e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	if !eventually98(5*time.Second, func() bool { return r.e.Metrics().ErrorListenerRecreate >= 2 }) {
		t.Fatalf("ErrorListenerRecreate = %d: the failed re-creates were not counted", r.e.Metrics().ErrorListenerRecreate)
	}
	for i := range conns {
		if err := serve(i); err != nil {
			t.Errorf("connection %d, held across the failed resume, was not served: %v", i, err)
		}
	}
	for _, l := range loops662(r.e) {
		if l.exited.Load() {
			t.Errorf("loop %d ended: a failed re-create must not shut the loop down", l.id)
		}
	}
	if !refusedL662(r.addr) {
		t.Errorf("a new connection was accepted while every loop failed to listen")
	}

	fail.Store(false)
	if !eventually98(5*time.Second, func() bool { return getOK98(r.addr) }) {
		t.Fatal("the loops did not listen again after the fault ended")
	}
	for i := range conns {
		if err := serve(i); err != nil {
			t.Errorf("connection %d not served after the loops listened again: %v", i, err)
		}
	}
	n := r.e.Metrics().ErrorListenerRecreate
	if lines := r.errs.n.Load() - before; lines > int64(n) || lines < 2 {
		t.Errorf("Error lines = %d for %d counted failures: want one line per failed attempt (at least 2, never more than the count)", lines, n)
	}
}

// TestPreparedSocketIsClosedAtEveryEnd: a bound socket nobody listened on holds
// the port's bind and is not in the listening group, so every end must close it
// (HARD: a port not freed). Each subtest ends a prepared engine one way.
func TestPreparedSocketIsClosedAtEveryEnd(t *testing.T) {
	t.Run("AbortResume", func(t *testing.T) {
		r := startPrebindRig98(t)
		if err := r.e.PauseAccept(); err != nil {
			t.Fatalf("PauseAccept: %v", err)
		}
		n0 := openFDs98(t)
		if err := r.e.PrepareResume(); err != nil {
			t.Fatalf("PrepareResume: %v", err)
		}
		r.e.AbortResume()
		if got := openFDs98(t); got != n0 || preboundCount98(r.e) != 0 {
			t.Errorf("after AbortResume: descriptors %d (want %d), slots %d (want 0)", got, n0, preboundCount98(r.e))
		}
	})
	t.Run("LoopExit", func(t *testing.T) {
		before := openFDs98(t)
		r := startPrebindRig98(t)
		if err := r.e.PauseAccept(); err != nil {
			t.Fatalf("PauseAccept: %v", err)
		}
		if err := r.e.PrepareResume(); err != nil {
			t.Fatalf("PrepareResume: %v", err)
		}
		r.stop(t)
		if !eventually98(2*time.Second, func() bool { return openFDs98(t) == before }) {
			t.Errorf("descriptors after the loops ended = %d, want %d: a prepared socket outlived its loop", openFDs98(t), before)
		}
		ln, err := net.Listen("tcp", r.addr) // no SO_REUSEPORT: a socket left bound refuses it
		if err != nil {
			t.Errorf("the port is not free after the engine ended: %v", err)
		} else {
			_ = ln.Close()
		}
	})
	t.Run("ListenEnd", func(t *testing.T) {
		// What Listen's deferred sweep calls: closeAllPrebound on loops that have
		// ended, with a socket still in a slot.
		e := &Engine{}
		a, b := &Loop{id: 0}, &Loop{id: 1}
		e.loops = []*Loop{a, b}
		n0 := openFDs98(t)
		for _, l := range e.loops {
			fd, err := bindListenSocket("127.0.0.1:0", false)
			if err != nil {
				t.Fatalf("bindListenSocket: %v", err)
			}
			l.prebound.Store(int32(fd) + 1)
			l.exited.Store(true)
		}
		if got := openFDs98(t); got != n0+2 {
			t.Fatalf("premise: descriptors %d, want %d", got, n0+2)
		}
		e.closeAllPrebound()
		if got := openFDs98(t); got != n0 || a.prebound.Load() != 0 || b.prebound.Load() != 0 {
			t.Errorf("after the sweep: descriptors %d (want %d), slots %d/%d", got, n0, a.prebound.Load(), b.prebound.Load())
		}
	})
	t.Run("Abandon", func(t *testing.T) {
		r := startPrebindRig98(t)
		if err := r.e.PauseAccept(); err != nil {
			t.Fatalf("PauseAccept: %v", err)
		}
		n0 := openFDs98(t)
		if err := r.e.PrepareResume(); err != nil {
			t.Fatalf("PrepareResume: %v", err)
		}
		r.e.Abandon() // never waits for a loop: the slots are closed by Abandon itself
		if got := preboundCount98(r.e); got != 0 {
			t.Errorf("slots after Abandon = %d, want 0", got)
		}
		if got := openFDs98(t); got != n0 {
			t.Errorf("descriptors after Abandon = %d, want %d", got, n0)
		}
		if err := r.e.PrepareResume(); err == nil {
			t.Errorf("PrepareResume after Abandon succeeded: it must refuse, and leave nothing")
		}
		if got := preboundCount98(r.e); got != 0 || openFDs98(t) != n0 {
			t.Errorf("a refused PrepareResume left a socket: slots %d, descriptors %d (want %d)", got, openFDs98(t), n0)
		}
	})
	t.Run("LoopTakes", func(t *testing.T) {
		// The fifth end: the loop takes the socket and listens on it, covered by
		// TestPrepareResumeHandsTheSocketToTheLoop; here the loop that takes it is
		// one that ended before the prepare (the exit pair), which closes it.
		r := startPrebindRig98(t)
		r.stop(t)
		n0 := openFDs98(t)
		if err := r.e.PrepareResume(); err != nil {
			t.Fatalf("PrepareResume after the engine ended: %v", err)
		}
		if got := openFDs98(t); got != n0 || preboundCount98(r.e) != 0 {
			t.Errorf("a prepare after the loops ended left a socket: descriptors %d (want %d), slots %d", got, n0, preboundCount98(r.e))
		}
	})
}

// TestResumeFieldsAreAtTheEnd logs the layout of the fields this series added
// (the layout diff against main: every field of main's table keeps its offset,
// TestLoopFieldOffsetsAreMains) and holds them at or after main's size.
func TestResumeFieldsAreAtTheEnd(t *testing.T) {
	typ := reflect.TypeFor[Loop]()
	t.Logf("Loop size %d (main %d)", typ.Size(), loopMainSize)
	for _, n := range []string{"prebound", "listenFails", "listenRetryAt"} {
		f, ok := typ.FieldByName(n)
		if !ok {
			t.Fatalf("no field %s", n)
		}
		t.Logf("Loop.%s offset %d size %d", n, f.Offset, f.Type.Size())
		if f.Offset < loopMainSize {
			t.Errorf("Loop.%s is at %d, inside main's %d bytes", n, f.Offset, loopMainSize)
		}
	}
}
