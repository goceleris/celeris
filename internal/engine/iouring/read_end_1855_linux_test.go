//go:build linux

package iouring

import (
	"context"
	"testing"
)

// TestLeaveReadEndToDispatch1855: which states of a conn's dispatch goroutine
// keep it open at a read end, for the goroutine to answer and close
// (celeris#1855). Every other closes at once, as before.
func TestLeaveReadEndToDispatch1855(t *testing.T) {
	for _, row := range []struct {
		name                  string
		run, parked, detached bool
		input                 string
		want                  bool
	}{
		{name: "no goroutine"},
		{name: "parked, nothing queued", run: true, parked: true},
		{name: "parked, input queued", run: true, parked: true, input: "GET", want: true},
		{name: "running", run: true, want: true},
		{name: "detached", run: true, detached: true},
	} {
		cs := acquireConnState(context.Background(), 3, 4096, true)
		cs.asyncRun, cs.asyncParked, cs.asyncDetachUnlocked = row.run, row.parked, row.detached
		cs.asyncInBuf = append(cs.asyncInBuf[:0], row.input...)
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
