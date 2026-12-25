//go:build linux

package epoll

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// TestLeaveReadEndToDispatch1855: which states of a conn's dispatch goroutine
// keep it open at a read end, for the goroutine to answer and close
// (celeris#1855). Every other closes at once, as before.
func TestLeaveReadEndToDispatch1855(t *testing.T) {
	for _, row := range []struct {
		name                  string
		run, parked, detached bool
		input                 string
		held, closing         bool
		want                  bool
	}{
		{name: "no goroutine"},
		{name: "parked, nothing queued", run: true, parked: true},
		{name: "parked, input queued", run: true, parked: true, input: "GET", want: true},
		{name: "running, the lock not taken", run: true, want: true},
		{name: "running under the lock, nothing queued", run: true, held: true},
		{name: "running under the lock, a request queued behind", run: true, held: true, input: "GET", want: true},
		{name: "closing", run: true, closing: true},
		{name: "detached", run: true, detached: true},
	} {
		cs := acquireConnState(context.Background(), 3, 4096, true)
		cs.asyncRun, cs.asyncParked, cs.asyncDetachUnlocked = row.run, row.parked, row.detached
		cs.asyncInBuf = append(cs.asyncInBuf[:0], row.input...)
		cs.asyncClosed.Store(row.closing)
		if row.held {
			cs.detachMu.Lock()
		}
		if got := cs.leaveReadEndToDispatch(); got != row.want || cs.readEnded != row.want {
			t.Errorf("%s: left = %v, readEnded = %v, want %v", row.name, got, cs.readEnded, row.want)
		}
	}
	sync := acquireConnState(context.Background(), 3, 4096, false)
	sync.asyncRun = true
	if sync.leaveReadEndToDispatch() {
		t.Error("a conn without a dispatch goroutine's machinery was left to it")
	}
}

// TestReleaseConnStateClearsReadEnded1855: a connState taken from the pool
// does not start with the flag of the conn before it.
func TestReleaseConnStateClearsReadEnded1855(t *testing.T) {
	cs := acquireConnState(context.Background(), 3, 4096, true)
	cs.readEnded = true
	releaseConnState(cs)
	if cs.readEnded {
		t.Error("readEnded is still set on a released connState")
	}
}

// TestReadEndLeavesADecidedClose1855: a read end met after the close of the
// conn was decided (the dispatch goroutine's, queued and not yet run) closes
// nothing itself: that close sends what is queued first.
func TestReadEndLeavesADecidedClose1855(t *testing.T) {
	var closed atomic.Bool
	hook := func(int, *connState) { closed.Store(true) }
	testHookCloseOnReadEnd.Store(&hook)
	t.Cleanup(func() { testHookCloseOnReadEnd.Store(nil) })
	cs := acquireConnState(context.Background(), -1, 4096, true)
	cs.asyncClosed.Store(true)
	(&Loop{}).readEnd(-1, cs)
	if closed.Load() {
		t.Error("the read end closed the conn itself")
	}
}

// TestReadEndDoesNotWaitForARunningHandler1855: a read end met while a handler
// runs under detachMu returns at once. Waiting for the lock parked the loop, and
// every conn on it, until the handler returned (celeris#669).
func TestReadEndDoesNotWaitForARunningHandler1855(t *testing.T) {
	cs := acquireConnState(context.Background(), -1, 4096, true)
	cs.asyncRun = true
	cs.detachMu.Lock()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		(&Loop{}).readEnd(-1, cs) // no conn table: closeConn finds nothing
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Error("the read end waits for detachMu")
		cs.detachMu.Unlock()
		<-returned
	}
}
