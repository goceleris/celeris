//go:build linux

package epoll

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/ctxkit"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/internal/abandon"
	"github.com/goceleris/celeris/internal/portcheck"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// stateHandler1573 holds /busy inline until released (announcing itself),
// counts the starts of /plain, and answers "ok".
type stateHandler1573 struct {
	started chan struct{}
	release chan struct{}
	plain   atomic.Int64
	busy    atomic.Int64 // handler starts of /busy
	once    sync.Once
}

func newStateHandler1573() *stateHandler1573 {
	return &stateHandler1573{started: make(chan struct{}, 1), release: make(chan struct{})}
}

func (h *stateHandler1573) unblock() { h.once.Do(func() { close(h.release) }) }

func (h *stateHandler1573) HandleStream(ctx context.Context, s *stream.Stream) error {
	if s.ResponseWriter == nil {
		return nil
	}
	body := []byte("ok")
	switch s.Path {
	case "/who":
		id := int(s.WorkerID)
		if !s.WorkerIDSet {
			id, _ = ctxkit.WorkerIDFrom(ctx)
		}
		body = []byte(fmt.Sprintf("w%d", id%10))
	case "/busy":
		h.busy.Add(1)
		select {
		case h.started <- struct{}{}:
		default:
		}
		<-h.release
	case "/plain":
		h.plain.Add(1)
	}
	return s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", fmt.Sprint(len(body))}}, body)
}

// engine1573 is a started epoll engine on a fixed port.
type engine1573 struct {
	e      *Engine
	addr   string
	h      *stateHandler1573
	cancel context.CancelFunc
	done   chan error
}

// startEngine1573 starts an engine of the given loop count on a fixed port
// (no hold), waiting for it to publish its address unless waitBound is false.
func startEngine1573(t *testing.T, workers int, noDefer, waitBound bool) *engine1573 {
	t.Helper()
	h := newStateHandler1573()
	t.Cleanup(h.unblock)
	addr := freeAddr639(t)
	e, err := New(resource.Config{
		Addr:               addr,
		Protocol:           celerisengine.HTTP1,
		DisableDeferAccept: noDefer,
		Resources:          resource.Resources{Workers: workers},
	}, h)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- e.Listen(ctx) }()
	if waitBound {
		if err := awaitBound(e, done, 5*time.Second); err != nil {
			t.Fatalf("engine never bound: %v", err)
		}
	}
	return &engine1573{e: e, addr: addr, h: h, cancel: cancel, done: done}
}

func (g *engine1573) waitListen(t *testing.T) {
	t.Helper()
	select {
	case err := <-g.done:
		if err != nil {
			t.Errorf("Listen returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Listen never returned")
	}
}

// hold1573 dials addr, sends a request and returns the connection.
func dialSend1573(t *testing.T, addr, req string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("not exercised: dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Write([]byte(req)); err != nil {
		t.Fatalf("not exercised: write: %v", err)
	}
	return c
}

// holdEveryLoop1573 holds EVERY loop of g in /busy: Config accepts no fewer than
// two loops, so a cell that needs one loop in its handler and nothing else
// running holds both. It dials connections, asks each /who (the handler answers
// with its worker id), and sends /busy on the first connection of each worker; it
// returns once every loop is inside its handler; it waits for each /busy to
// start before it dials again. The connections stay open for
// the test's life. Not exercised = FAIL: a loop never got a connection, or a
// handler never started.
func holdEveryLoop1573(t *testing.T, g *engine1573, loops int) {
	t.Helper()
	held := map[string]bool{}
	for i := 0; i < 64 && len(held) < loops; i++ {
		c, err := net.Dial("tcp", g.addr)
		if err != nil {
			t.Fatalf("not exercised: dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if _, err := c.Write([]byte("GET /who HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatalf("not exercised: write: %v", err)
		}
		// A connection that lands on a loop already held in /busy is not
		// answered: a short wait, then the next connection.
		_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		_ = c.SetReadDeadline(time.Time{})
		if held[string(b)] {
			continue
		}
		held[string(b)] = true
		if _, err := c.Write([]byte(reqBusy1573)); err != nil {
			t.Fatalf("not exercised: write /busy: %v", err)
		}
		// Wait for this /busy to start before the next dial. The held loop's
		// epoll batch is fixed once its handler runs; a dial before that could
		// put the listen socket's event in the same batch, and when /busy
		// returned the loop would accept its queue (X included) in an ordinary
		// acceptAll before its next top ran the pause close.
		for dl := time.Now().Add(10 * time.Second); g.h.busy.Load() < int64(len(held)); {
			if time.Now().After(dl) {
				t.Fatalf("not exercised: /busy never started on loop %s (%d of %d loops inside /busy)", b, g.h.busy.Load(), len(held))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if len(held) < loops {
		t.Fatalf("not exercised: connections reached %d of %d loops", len(held), loops)
	}
	for dl := time.Now().Add(10 * time.Second); g.h.busy.Load() < int64(loops); {
		if time.Now().After(dl) {
			t.Fatalf("not exercised: %d of %d loops are inside /busy", g.h.busy.Load(), loops)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const (
	reqBusy1573  = "GET /busy HTTP/1.1\r\nHost: x\r\n\r\n"
	reqPlain1573 = "GET /plain HTTP/1.1\r\nHost: x\r\n\r\n"
)

// noListener1573 asserts that nothing listens on addr: a bind with SO_REUSEADDR,
// as net.Listen sets it, succeeds.
func noListener1573(t *testing.T, addr, when string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Errorf("%s: a listener is left on %s: %v", when, addr, err)
		return
	}
	_ = ln.Close()
}

func expectEndNoBytes1573(t *testing.T, c net.Conn, what string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, rerr := io.ReadAll(c)
	if len(got) != 0 {
		t.Errorf("%s: %d bytes reached the client: %q", what, len(got), got)
	}
	if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
		t.Errorf("%s: the connection was left open: no end of stream or reset within 3 s", what)
	}
}

// TestAbandonDuringListenStart1573 (finding 1): Abandon runs while Listen is
// between its loops' ready and the publication of the address, with a loop stuck
// in a handler. Abandon used to return at port 0 there (nothing published), so
// the loops that already listened kept their listeners and their connections:
// the stuck loop's handler wrote to an unshut socket after Start returned, and a
// listener was left on the address. The port now comes from the listeners the
// loops published, and Listen reads the mark again after it publishes.
//
// Order: the seam holds Listen after every loop is ready; B sends /busy (the loop
// serves from its ready on) and holds its loop; the other loop is free; Shutdown
// and the cancel (an expired shutdown); Abandon runs inside the gap. Asserted
// after it returns: no listener is left on the address (a bind succeeds); once
// the seam and the handler are released, zero bytes reach B and its connection
// ends; Listen returns. Not exercised = FAIL: Listen never reached the seam;
// /busy never started. Expected on 5ad69ab7: Abandon returns at port 0, the
// listener of the stuck loop stays (the bind fails) and the released handler
// answers B (bytes). Expected now: both pass.
func TestAbandonDuringListenStart1573(t *testing.T) {
	reached := make(chan struct{})
	releaseSeam := make(chan struct{})
	var seamOnce sync.Once
	seam := func() {
		seamOnce.Do(func() {
			close(reached)
			<-releaseSeam
		})
	}
	testHookBeforeAddrStore.Store(&seam)
	t.Cleanup(func() { testHookBeforeAddrStore.Store(nil) })
	t.Cleanup(func() {
		seamOnce.Do(func() { close(reached) })
		select {
		case <-releaseSeam:
		default:
			close(releaseSeam)
		}
	})

	g := startEngine1573(t, 2, false, false)
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: Listen never reached the gap before the publication")
	}
	if g.e.Addr() != nil {
		t.Fatal("not exercised: the address was already published")
	}

	b := dialSend1573(t, g.addr, reqBusy1573)
	select {
	case <-g.h.started:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: /busy never started")
	}

	shutCtx, cancelShut := context.WithCancel(context.Background())
	defer cancelShut()
	_ = g.e.Shutdown(shutCtx)
	g.cancel()
	time.Sleep(300 * time.Millisecond)
	g.e.Abandon()
	noListener1573(t, g.addr, "after Abandon in the start gap")

	close(releaseSeam)
	g.h.unblock()
	expectEndNoBytes1573(t, b, "the stuck loop's connection")
	cancelShut()
	g.waitListen(t)
	noListener1573(t, g.addr, "after Listen returned")
}

// TestAbandonDuringPauseAcceptPass1573 (finding 2): the pause's accept pass
// (closeListenerAfterDrain) accepts a connection with a complete request queued
// after Abandon has raised the mark, and the same iteration's epoll_wait used to
// read it and answer it synchronously. Now the pass closes what it registered.
//
// Order: two loops (Config accepts no fewer), no TCP_DEFER_ACCEPT; both loops are
// held in /busy, so that whichever loop X lands on is the one that cannot take it
// before the abandon and the other has nothing to take; X connects and sends a
// complete /plain (it queues on a listener); BeginPauseAccept; Abandon runs
// on a goroutine and is held right after the mark, before it shuts anything;
// /busy is released, so the loop's next top runs the pause close, whose pass
// accepts X. Asserted: the marked pause pass closed at least one connection (not
// exercised otherwise, and the test stops there); zero bytes reach X, its
// connection ends, and ZERO handler starts follow for it (the pass closes what
// it took, so the same iteration's epoll_wait finds no conn). holdEveryLoop1573
// waits for each /busy to start before the next dial, so no held loop's batch
// can hold the listen socket's event: when /busy returns the loop's next top
// runs the pause close with X still queued, and the pass takes X (an ordinary
// acceptAll in the same batch would take it first, and the pass would close
// nothing). Expected on 5ad69ab7: the
// pass registers X, the same iteration's epoll_wait returns its readiness, the
// handler runs and its response reaches X (Abandon is held, nothing is shut).
func TestAbandonDuringPauseAcceptPass1573(t *testing.T) {
	var pauseShut atomic.Int64
	counter := func(site string, n int) {
		if site == "pause" {
			pauseShut.Add(int64(n))
		}
	}
	testHookMarked.Store(&counter)
	t.Cleanup(func() { testHookMarked.Store(nil) })

	marked := make(chan struct{})
	releaseAbandon := make(chan struct{})
	var once sync.Once
	hook := func() {
		once.Do(func() {
			close(marked)
			<-releaseAbandon
		})
	}
	testHookAbandonMarked.Store(&hook)
	t.Cleanup(func() { testHookAbandonMarked.Store(nil) })
	t.Cleanup(func() {
		once.Do(func() { close(marked) })
		select {
		case <-releaseAbandon:
		default:
			close(releaseAbandon)
		}
	})

	g := startEngine1573(t, 2, true, true)
	holdEveryLoop1573(t, g, 2)
	// The listeners' accept queues, read while both loops are held: a loop's
	// listenFD is written only by that loop, and neither runs (the write at its
	// start is ordered before this read by Listen's ready handshake). X is queued
	// when the total has gone up by one; the connections of holdEveryLoop1573 that
	// landed on a held loop are in the baseline.
	queuedNow := func() int {
		n := 0
		for _, l := range g.e.loopSnapshot() {
			n += portcheck.AcceptQueueLen(l.listenFD)
		}
		return n
	}
	queued0 := queuedNow()
	x := dialSend1573(t, g.addr, reqPlain1573)
	for dl := time.Now().Add(10 * time.Second); queuedNow() < queued0+1; {
		if time.Now().After(dl) {
			t.Fatalf("not exercised: X never reached a listener's accept queue (%d queued, %d before)", queuedNow(), queued0)
		}
		time.Sleep(5 * time.Millisecond)
	}
	g.e.BeginPauseAccept()

	abandoned := make(chan struct{})
	go func() {
		g.e.Abandon()
		close(abandoned)
	}()
	select {
	case <-marked:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: Abandon never raised the mark")
	}

	// Release the loops, and hold the abandon until EVERY loop has run its pause
	// close: it is the close, with X queued and the mark up, that the cell
	// forces. A fixed wait here let a slow host (a race and coverage build)
	// release the abandon first, whose listener shut-down resets X before the
	// pass can take it.
	g.h.unblock()
	for dl := time.Now().Add(30 * time.Second); ; {
		closed := 0
		for _, l := range g.e.loopSnapshot() {
			if l.listenFDClosed.Load() {
				closed++
			}
		}
		if closed == len(g.e.loopSnapshot()) {
			break
		}
		if time.Now().After(dl) {
			t.Fatalf("not exercised: %d of %d loops ran their pause close", closed, len(g.e.loopSnapshot()))
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(releaseAbandon)
	select {
	case <-abandoned:
	case <-time.After(10 * time.Second):
		t.Fatal("Abandon did not return")
	}
	if pauseShut.Load() < 1 {
		t.Fatalf("not exercised: the marked pause pass closed no connection (the loop never ran the pause close with X queued)")
	}
	t.Logf("pause pass closed %d connection(s); /plain handler starts: %d", pauseShut.Load(), g.h.plain.Load())
	if n := g.h.plain.Load(); n != 0 {
		t.Errorf("%d /plain handler(s) started for a connection the marked pause pass accepted: it is closed, so its readiness finds no conn", n)
	}
	expectEndNoBytes1573(t, x, "the connection the pause pass accepted")
	g.cancel()
	g.waitListen(t)
}

// TestAbandonWithoutFdinfo1573: where /proc/self/fdinfo cannot be read, the
// walk of the epoll sets does nothing (ok false), and the listeners must still
// be shut and the address free: through the pair every loop published, a
// listener the loop re-created after a pause (cell "resumed") included. The
// connections of a loop stuck in a handler stay open until that handler returns
// (stated in the godoc); a loop that can run shuts its own from its table
// (l.conns, not /proc), so the stuck loop's connection ends once the handler has
// returned. Asserted: no listener after Abandon (a bind succeeds); the stuck
// loop's connection ends after the release (any bytes it got are logged).
// Expected on 5ad69ab7 for "resumed": the re-created listener was never
// republished and no set can be read, so the listener stays and the bind fails.
func TestAbandonWithoutFdinfo1573(t *testing.T) {
	for _, cell := range []string{"plain", "resumed"} {
		t.Run(cell, func(t *testing.T) {
			g := startEngine1573(t, 2, true, true)
			if cell == "resumed" {
				if err := g.e.PauseAccept(); err != nil {
					t.Fatalf("PauseAccept: %v", err)
				}
				if err := g.e.ResumeAccept(); err != nil {
					t.Fatalf("ResumeAccept: %v", err)
				}
				// Both loops have re-created their listeners when a connect
				// reaches each; a few connects are enough to see the address up.
				deadline := time.Now().Add(5 * time.Second)
				for {
					c, err := net.Dial("tcp", g.addr)
					if err == nil {
						_ = c.Close()
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("not exercised: the listeners were not re-created after the resume: %v", err)
					}
					time.Sleep(20 * time.Millisecond)
				}
				time.Sleep(700 * time.Millisecond) // every loop's turn (500 ms waits while paused)
			}
			b := dialSend1573(t, g.addr, reqBusy1573)
			select {
			case <-g.h.started:
			case <-time.After(10 * time.Second):
				t.Fatal("not exercised: /busy never started")
			}
			abandon.FdinfoUnreadableForTest.Store(true)
			t.Cleanup(func() { abandon.FdinfoUnreadableForTest.Store(false) })
			shutCtx, cancelShut := context.WithCancel(context.Background())
			defer cancelShut()
			_ = g.e.Shutdown(shutCtx)
			g.cancel()
			time.Sleep(300 * time.Millisecond)
			g.e.Abandon()
			noListener1573(t, g.addr, "after Abandon with /proc unreadable ("+cell+")")

			g.h.unblock()
			_ = b.SetReadDeadline(time.Now().Add(3 * time.Second))
			got, rerr := io.ReadAll(b)
			t.Logf("cell=%s: the stuck loop's connection got %d bytes after the handler returned (err %v)", cell, len(got), rerr)
			if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
				t.Errorf("the stuck loop did not end its connection after the handler returned")
			}
			cancelShut()
			g.waitListen(t)
		})
	}
}

// TestAbandonAdoptedConnWithCarry1573 (finding 4): a connection adopted from
// another engine after Abandon's walk is in no table or set the walk reached,
// and its carried request used to be replayed inline, its response written to a
// socket nobody had shut. attachFD now reads the mark after the registration and
// shuts the socket without replaying. Asserted: zero bytes, the connection ends,
// the handler never started for the carried request; the adoption site's count
// is at least one (not exercised otherwise). Expected on 5ad69ab7: the response
// reaches the client.
func TestAbandonAdoptedConnWithCarry1573(t *testing.T) {
	var adopted atomic.Int64
	counter := func(site string, n int) {
		if site == "adopt" {
			adopted.Add(int64(n))
		}
	}
	testHookMarked.Store(&counter)
	t.Cleanup(func() { testHookMarked.Store(nil) })

	g := startEngine1573(t, 2, true, true)
	g.e.Abandon() // the walk has run: nothing of this engine is left to reach

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	srv, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	tc := srv.(*net.TCPConn)
	rc, err := tc.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	nfd := -1
	var derr error
	if err := rc.Control(func(fd uintptr) { nfd, derr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0) }); err != nil || derr != nil {
		t.Fatalf("dup: %v %v", err, derr)
	}
	_ = unix.SetNonblock(nfd, true)
	_ = tc.Close() // the duplicate keeps the socket

	if err := g.e.AdoptConn(nfd, celerisengine.Carryover{Buffered: []byte(reqPlain1573), RemoteAddr: "127.0.0.1:1"}); err != nil {
		t.Fatalf("AdoptConn: %v", err)
	}
	expectEndNoBytes1573(t, client, "the adopted connection")
	// The client sees the end of the stream when the loop shuts the socket, a
	// few instructions before it calls the hook: wait for the count.
	for dl := time.Now().Add(2 * time.Second); adopted.Load() < 1 && time.Now().Before(dl); {
		time.Sleep(5 * time.Millisecond)
	}
	if adopted.Load() < 1 {
		t.Errorf("not exercised: the adoption never saw the mark")
	}
	if n := g.h.plain.Load(); n != 0 {
		t.Errorf("the handler started %d time(s) for the carried request after the abandon", n)
	}
	g.cancel()
	g.waitListen(t)
}
