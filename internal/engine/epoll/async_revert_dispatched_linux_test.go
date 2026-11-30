//go:build linux

package epoll

import (
	"context"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

// The dispatched flag (celeris#364 on epoll, interleaving viii). A conn that
// ever ran a dispatch goroutine may be named by a detach-queue entry the
// goroutine made (the remainder of a partial flush, a relink hand-back) after
// the goroutine is gone, and a revert makes such a conn inline, where two sites
// pool a connState because a conn with no goroutine has no entry: an inline
// Hijack (hijackConn) and an immediate transplant (detachForTransplant). The
// pool would hand cs, with the entry still naming it, to the next accept. Both
// sites leave a dispatched conn to the garbage collector.
//
// The tests build the state the loop has after a revert, on a bare Loop and a
// socketpair, with a REAL dispatch goroutine that reverts the conn (the route
// resolver reads it as no longer promoted), and put the stale entry in the
// queue as the goroutine does. The loop thread's part is run by the test
// goroutine, which is all the loop is here. Each fails if the flag is not
// consulted: a connState that was pooled has had its parser dropped
// (releaseConnState), and the entry's drain marks it dirty on the loop.

// revertedConn364 starts a dispatch goroutine for a fresh conn whose route has
// de-promoted, lets it answer one request, and returns once it has reverted
// the conn (asyncPromoted and asyncRun false). The conn is registered with l
// as acceptAll leaves it. dispatched is set as the loop sets it at the spawn.
func revertedConn364(t *testing.T, l *Loop, dispatched bool) (int, *connState) {
	t.Helper()
	fd := socketpairFD(t, l)
	cs := acquireConnState(context.Background(), fd, 4096, true)
	cs.protocol = engine.HTTP1
	cs.detected = true
	cs.remoteAddr = "127.0.0.1:9"
	cs.writeFn = l.makeWriteFn(cs)
	l.conns[fd] = cs
	l.addLiveConn(cs)
	l.connCount++
	l.activeConns.Add(1)
	l.initProtocol(cs)
	// The route that promoted the conn has de-promoted.
	cs.h1State.RouteAsync = func(string, string) bool { return false }

	reverted := make(chan struct{})
	hook := func(*connState) { close(reverted) }
	testHookReverted.Store(&hook)
	t.Cleanup(func() { testHookReverted.Store(nil) })

	cs.asyncPromoted.Store(true)
	cs.dispatched = dispatched
	cs.asyncInMu.Lock()
	cs.asyncInBuf = append(cs.asyncInBuf, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"...)
	cs.asyncRun = true
	cs.asyncInMu.Unlock()
	l.asyncWG.Add(1)
	go l.runAsyncHandler(cs, "GET", "/x")

	select {
	case <-reverted:
	case <-time.After(5 * time.Second):
		t.Fatal("celeris364 PREMISE: the dispatch goroutine never reverted the conn")
	}
	if p, run := connPromotedRunning(cs); p || run {
		t.Fatalf("celeris364 PREMISE: after the revert asyncPromoted=%v asyncRun=%v", p, run)
	}
	l.asyncWG.Wait() // the goroutine is gone, as after a revert
	return fd, cs
}

// staleEntry queues cs as a goroutine's earlier entry would still be queued.
func staleEntry(l *Loop, cs *connState) {
	l.enqueueDetach(cs)
}

// TestDispatchedConnIsNeverPooledByAnInlineHijack: a handler that hijacks a
// reverted conn inline does not return its connState to the pool, and the
// stale entry that names it finds a conn that is no longer the loop's.
func TestDispatchedConnIsNeverPooledByAnInlineHijack(t *testing.T) {
	l := shutdownLoop863(t, nil)
	fd, cs := revertedConn364(t, l, true)
	staleEntry(l, cs)

	c, err := l.hijackConn(fd)
	if err != nil {
		t.Fatalf("hijackConn: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	if cs.h1State == nil {
		t.Fatal("the hijacked conn's connState was released to the pool, with a detach-queue entry still naming it")
	}
	if !cs.hijacked.Load() || !cs.hijackSettled {
		t.Fatalf("hijacked=%v hijackSettled=%v, want both true: the loop's part of the hijack is done at the hijack",
			cs.hijacked.Load(), cs.hijackSettled)
	}
	l.drainDetachQueue()
	if cs.dirty || l.dirtyHead != nil {
		t.Fatal("the stale entry put the hijacked conn on the loop's dirty list")
	}
	if l.connCount != 0 || len(l.liveConns) != 0 {
		t.Fatalf("connCount=%d liveConns=%d after the hijack, want 0 and 0", l.connCount, len(l.liveConns))
	}
}

// TestDispatchedConnIsNeverPooledByAnImmediateTransplant: the same for the
// hand-off of a reverted conn to the other engine, which takes the immediate
// branch of tryTransplant (the conn has no goroutine) and used to pool it.
func TestDispatchedConnIsNeverPooledByAnImmediateTransplant(t *testing.T) {
	l := shutdownLoop863(t, nil)
	fd, cs := revertedConn364(t, l, true)
	staleEntry(l, cs)

	target := &countingTarget{}
	t.Cleanup(target.closeAll)
	l.transplant.Store(&transplantState{target: target})
	l.tryTransplant(fd)

	if got := target.count(); got != 1 {
		t.Fatalf("the target was handed %d conns, want 1 (the reverted conn is movable)", got)
	}
	if cs.h1State == nil {
		t.Fatal("the transplanted conn's connState was released to the pool, with a detach-queue entry still naming it")
	}
	if !cs.transplanted {
		t.Fatal("transplanted is not set: a later entry would act on the conn")
	}
	l.drainDetachQueue()
	if cs.dirty || l.dirtyHead != nil {
		t.Fatal("the stale entry put the transplanted conn on the loop's dirty list")
	}
}

// TestSpawnSitesSetDispatched: the flag is set at every spawn of a dispatch
// goroutine and cleared on release. The spawn sites reached by a live engine
// (the promotion, and the read that follows a promotion with no goroutine yet)
// are read after the engine has stopped, which orders the loop's writes before
// the test's reads.
func TestSpawnSitesSetDispatched(t *testing.T) {
	r := newRevertRig(t, 2, nil)
	a := r.dial()
	r.promote(a) // the promotion site
	r.h.async.Store(false)
	b := r.dial()
	b.send("GET /r/split HTTP/1.1\r\nHo") // partial-state promotion, then the feed that spawns
	waitFor(t, "the partial head to promote the conn", func() bool { return r.promotions() == 2 })
	b.send("st: x\r\n\r\n")
	if got, err := b.read(); err != nil || got != "/r/split" {
		t.Fatalf("response: %q, %v", got, err)
	}
	if !r.stop() {
		t.Fatal("the engine did not stop")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.css) != 2 {
		t.Fatalf("%d conns were handed a read, want 2", len(r.css))
	}
	for i, cs := range r.css {
		if !cs.dispatched {
			t.Errorf("conn %d ran a dispatch goroutine and dispatched is not set", i)
		}
	}

	cs := &connState{}
	cs.dispatched = true
	releaseConnState(cs)
	if cs.dispatched {
		t.Error("releaseConnState left dispatched set")
	}
}
