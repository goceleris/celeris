package conn

import (
	"testing"
)

// The stream gate's own states (celeris#1577), which need the adapter's gate word:
// the tests of what the gate is for are in h1_detach_inflight_1577_test.go.

// The roll-back of a Detach that panicked (SwapStreamHooks with detached false)
// gives the adapter back to ordinary requests: its calls are counted again, run
// on the restored hook, and a later Detach waits for them again.
func TestRolledBackDetachReopensTheGate1577(t *testing.T) {
	r := newRig1577(0)
	q := &qB1577{}
	r.state.SetWriteErrQuery(q)
	if err := r.state.rw.WriteHeader(nil, 200, nil); err != nil {
		t.Fatal(err)
	}
	swapHooks1577(r.state, r.new, &qB1577{}, true)
	if err := r.state.rw.Write(nil, []byte("x")); err != nil || r.newCalls.Load() != 1 {
		t.Fatalf("after the Detach: err=%v new hook %d calls, want 1", err, r.newCalls.Load())
	}
	swapHooks1577(r.state, r.old, q, false) // the roll-back
	if err := r.state.rw.Write(nil, []byte("y")); err != nil {
		t.Fatal(err)
	}
	if r.oldCalls.Load() != 2 || r.newCalls.Load() != 1 {
		t.Errorf("after the roll-back: old hook %d calls, new %d, want 2 and 1", r.oldCalls.Load(), r.newCalls.Load())
	}
	if g := r.state.rw.gate.Load(); g != 0 {
		t.Errorf("gate is %#x after a call on the restored side, want 0", g)
	}
	swapHooks1577(r.state, r.new, &qB1577{}, true) // and the next Detach works
	if err := r.state.rw.Write(nil, []byte("z")); err != nil || r.newCalls.Load() != 2 {
		t.Errorf("after the second Detach: err=%v new hook %d calls, want 2", err, r.newCalls.Load())
	}
}

// The gate never counts a call that ended: after any mix of calls (the refused
// ones, the ones that return early) it is back to zero, or the swap would wait
// for a count nobody holds.
func TestStreamGateIsBalanced1577(t *testing.T) {
	r := newRig1577(0)
	a := &r.state.rw
	_ = a.WriteHeader(nil, 200, nil)
	_ = a.Write(nil, nil)
	_ = a.Write(nil, []byte("a"))
	_ = a.Flush(nil)
	a.writeErr = refuse1577{}
	_ = a.Write(nil, []byte("b"))
	_ = a.Close(nil)
	_ = a.Close(nil)
	if g := a.gate.Load(); g != 0 {
		t.Fatalf("gate is %#x after the calls, want 0", g)
	}
}
