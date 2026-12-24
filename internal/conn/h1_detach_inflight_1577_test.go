package conn

import (
	"encoding/binary"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// celeris#1577: on the native HTTP/1 engines a goroutine that is inside a
// StreamWriter call (WriteHeader, Write, Flush, Close) while the handler calls
// Detach raced with Detach's switch of the adapter's write hook, write-error
// query and chunk scratch. These tests run the order (a goroutine already
// calling the adapter, then the swap an engine's OnDetach makes) under the race
// detector, one test for each field the detector named on main:
//
//	write            H1State.UpdateWriteFn (s.rw.write = fn)        against Write, WriteHeader, Close
//	scratchDetached  UpdateWriteFn (s.rw.scratchDetached = true)    against Write
//	chunkBuf         UpdateWriteFn (s.rw.chunkBuf = nil)            against Write
//	writeErr         SetWriteErrQuery (s.rw.writeErr = q)           against askWriteErr (Write, Close, ...)
//
// and check what the race detector cannot: that no call of the old hook is
// running when the swap returns, or starts after it. The tests go through
// H1State.SwapStreamHooks and H1State.UpdateWriteFn, the two entry points an
// engine has; swapHooks1577 is the former, so that this file also compiles on a
// tree that has the two setters only (see swap_hooks_main_1577_test.go there).

// rig1577 is an adapter with an "old" write hook that stands for the engine's
// pre-Detach hook (it appends, holds no lock, and is slow enough for a swap to
// find a call inside it) and a "new" one for the guarded hook.
type rig1577 struct {
	state    *H1State
	oldIn    atomic.Int32 // calls inside the old hook now
	oldCalls atomic.Int64
	oldAfter atomic.Int64 // calls that entered the old hook after the swap returned
	newCalls atomic.Int64
	swapped  atomic.Bool // set by the test after the swap returned
	spin     int         // iterations the old hook holds a call for (only the old hook's caller touches sink)
	sink     int
}

func newRig1577(spin int) *rig1577 {
	r := &rig1577{state: NewH1State(), spin: spin}
	r.state.rw.keepAlive = true
	r.state.rw.write = r.old
	return r
}

func (r *rig1577) old([]byte) {
	r.oldIn.Add(1)
	if r.swapped.Load() {
		r.oldAfter.Add(1)
	}
	r.oldCalls.Add(1)
	for i := 0; i < r.spin; i++ {
		r.sink++
	}
	r.oldIn.Add(-1)
}

func (r *rig1577) new([]byte) { r.newCalls.Add(1) }

// refuse1577 is a write-error query that refuses every chunk: a Write that asks
// it returns after reading scratchDetached and chunkBuf and before the write
// hook, so a test of those fields does not also race on the hook.
type refuse1577 struct{}

func (refuse1577) StreamWriteErr(n int) error {
	if n > 0 {
		return ErrWriteRefused
	}
	return nil
}

// qA1577 and qB1577 are two types of query, so that a torn read of the adapter's
// interface (the type of one, the data of the other) would be a crash.
type qA1577 struct {
	afterSwap *atomic.Int64
	swapped   *atomic.Bool
}

func (q *qA1577) StreamWriteErr(int) error {
	if q.swapped.Load() {
		q.afterSwap.Add(1)
	}
	return nil
}

type qB1577 struct{ asked atomic.Int64 }

func (q *qB1577) StreamWriteErr(int) error { q.asked.Add(1); return nil }

// inflight1577 runs op in a goroutine in a loop, calls swap once the goroutine has
// made some calls, lets it make more on the new side, and stops it. It returns
// the number of calls made after the swap.
func inflight1577(t *testing.T, r *rig1577, op func(a *h1ResponseAdapter), swap func()) int64 {
	t.Helper()
	var stop atomic.Bool
	var calls atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		a := &r.state.rw
		for !stop.Load() {
			op(a)
			calls.Add(1)
		}
	}()
	waitCalls := func(n int64) {
		deadline := time.Now().Add(20 * time.Second)
		for calls.Load() < n {
			if time.Now().After(deadline) {
				stop.Store(true)
				t.Fatalf("the writing goroutine made %d calls in 20 s, want %d", calls.Load(), n)
			}
			runtime.Gosched()
		}
	}
	waitCalls(20)
	swapDone := make(chan struct{})
	go func() { swap(); close(swapDone) }()
	select {
	case <-swapDone:
	case <-time.After(20 * time.Second):
		stop.Store(true)
		t.Fatal("the swap did not return in 20 s with a goroutine writing flat out")
	}
	if n := r.oldIn.Load(); n != 0 {
		t.Errorf("the swap returned with %d call(s) still inside the old hook", n)
	}
	r.swapped.Store(true)
	at := calls.Load()
	waitCalls(at + 20)
	stop.Store(true)
	<-done
	return calls.Load() - at
}

func TestDetachSwapsTheWriteHookWhileACallIsInFlight1577(t *testing.T) {
	r := newRig1577(300)
	// Each call is a fresh head: a second final head sends nothing (celeris#1770), so the
	// response is reset between the calls (the goroutine that writes is this one).
	n := inflight1577(t, r, func(a *h1ResponseAdapter) { a.streamBegun = false; _ = a.WriteHeader(nil, 200, nil) },
		func() { r.state.UpdateWriteFn(r.new) })
	if r.oldAfter.Load() != 0 {
		t.Errorf("%d call(s) entered the old hook after the swap returned", r.oldAfter.Load())
	}
	if r.newCalls.Load() == 0 || n == 0 {
		t.Errorf("no call took the new hook (%d new, %d calls after the swap)", r.newCalls.Load(), n)
	}
	if r.oldCalls.Load() == 0 {
		t.Error("no call took the old hook: the test did not run the order")
	}
}

// scratchCall1577 is a Write that the query refuses before the hook: it reads
// scratchDetached and chunkBuf (and writes chunkBuf when the scratch is too
// small), and nothing else of what the swap writes.
func scratchCall1577(a *h1ResponseAdapter) {
	a.werr = nil // the adapter latches the refusal; the goroutine that owns the writer clears it
	_ = a.Write(nil, make([]byte, 100))
}

func TestDetachSwapsTheScratchFlagWhileAWriteIsInFlight1577(t *testing.T) {
	r := newRig1577(0)
	// A scratch under chunkScratchKeep: the swap reads its capacity and writes
	// nothing but the flag.
	if err := r.state.rw.Write(nil, make([]byte, 100)); err != nil || cap(r.state.rw.chunkBuf) > chunkScratchKeep {
		t.Fatalf("setup: err=%v scratch=%d", err, cap(r.state.rw.chunkBuf))
	}
	r.state.rw.writeErr = refuse1577{}
	inflight1577(t, r, scratchCall1577, func() { r.state.UpdateWriteFn(r.new) })
	if !r.state.rw.scratchDetached {
		t.Error("the swap did not mark the writer detached")
	}
}

func TestDetachDropsTheScratchWhileAWriteIsInFlight1577(t *testing.T) {
	r := newRig1577(0)
	if err := r.state.rw.Write(nil, make([]byte, 6000)); err != nil || cap(r.state.rw.chunkBuf) <= chunkScratchKeep {
		t.Fatalf("setup: err=%v scratch=%d", err, cap(r.state.rw.chunkBuf))
	}
	r.state.rw.writeErr = refuse1577{}
	inflight1577(t, r, scratchCall1577, func() { r.state.UpdateWriteFn(r.new) })
	if c := cap(r.state.rw.chunkBuf); c > chunkScratchKeep {
		t.Errorf("a %d-byte scratch is left after the swap, want at most %d", c, chunkScratchKeep)
	}
}

func TestDetachSwapsTheErrorQueryWhileACallIsInFlight1577(t *testing.T) {
	r := newRig1577(0)
	var afterSwapA atomic.Int64
	qa := &qA1577{afterSwap: &afterSwapA, swapped: &r.swapped}
	qb := &qB1577{}
	r.state.SetWriteErrQuery(qa)
	inflight1577(t, r, func(a *h1ResponseAdapter) { _ = a.Write(nil, []byte("x")) },
		func() { swapHooks1577(r.state, r.new, qb, true) })
	if n := afterSwapA.Load(); n != 0 {
		t.Errorf("the old query was asked %d time(s) after the swap returned", n)
	}
	if qb.asked.Load() == 0 {
		t.Error("the new query was never asked")
	}
}

// swapHooks1577 is H1State.SwapStreamHooks; a tree without it gets a file that
// defines the method from the two setters it has.
func swapHooks1577(s *H1State, write func([]byte), q WriteErrQuery, detached bool) {
	s.SwapStreamHooks(write, q, detached)
}

// The model of an engine: one send buffer; the old hook appends to it with no
// lock; the new one, the guarded hook, appends under mu; and once the handler is
// out of the way a flusher takes what is there under mu, as the loop does. A
// stale call of the old hook running beside the new one or beside the flusher
// loses or repeats records. The goroutine writes numbered records flat out
// across the swap (nothing parks it: it never waits on the peer, as the
// engine's pre-Detach path never does), and every record must come out once, in
// order.
func TestDetachWhileAGoroutineWritesFlatOut1577(t *testing.T) {
	for range 5 {
		detachFlatOut1577(t)
	}
}

func detachFlatOut1577(t *testing.T) {
	t.Helper()
	state := NewH1State()
	state.rw.keepAlive = true
	var mu sync.Mutex
	var buf []byte
	state.rw.write = func(p []byte) { buf = append(buf, p...) } // pre-Detach: no lock
	guarded := func(p []byte) {
		mu.Lock()
		buf = append(buf, p...)
		mu.Unlock()
	}
	if err := state.rw.WriteHeader(nil, 200, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	buf = buf[:0] // the head is not a record
	mu.Unlock()

	var n, preDetach, postDetach atomic.Int64
	var detached atomic.Bool
	var stop atomic.Bool
	wdone := make(chan struct{})
	go func() {
		defer close(wdone)
		var rec [8]byte
		for i := uint64(0); !stop.Load(); i++ {
			binary.BigEndian.PutUint64(rec[:], i)
			if err := state.rw.Write(nil, rec[:]); err != nil {
				t.Errorf("Write %d: %v", i, err)
				return
			}
			n.Add(1)
			if detached.Load() {
				postDetach.Add(1)
			} else {
				preDetach.Add(1)
			}
		}
	}()
	for n.Load() < 200 {
		runtime.Gosched()
	}
	t0 := time.Now()
	swapDone := make(chan struct{})
	go func() {
		swapHooks1577(state, guarded, nil, true)
		close(swapDone)
	}()
	select {
	case <-swapDone:
	case <-time.After(20 * time.Second):
		stop.Store(true)
		t.Fatal("Detach did not return in 20 s with a goroutine writing flat out")
	}
	took := time.Since(t0)
	detached.Store(true)
	// The loop's part: flush what is there, under mu, while the goroutine goes on.
	var out []byte
	flush := func() {
		mu.Lock()
		out = append(out, buf...)
		buf = buf[:0]
		mu.Unlock()
	}
	for post0 := n.Load(); n.Load() < post0+500; {
		flush()
		runtime.Gosched()
	}
	stop.Store(true)
	<-wdone
	flush()

	// The bytes are chunk frames: hex length, CRLF, the 8-byte record, CRLF.
	var want uint64
	for len(out) > 0 {
		if len(out) < 3+8+2 || string(out[:3]) != "8\r\n" || string(out[11:13]) != "\r\n" {
			t.Fatalf("the stream is not whole after %d records: %.40q", want, out)
		}
		if got := binary.BigEndian.Uint64(out[3:11]); got != want {
			t.Fatalf("record %d arrived where record %d belongs (lost or repeated bytes)", got, want)
		}
		want++
		out = out[13:]
	}
	if int64(want) != n.Load() {
		t.Fatalf("%d records came out, the goroutine wrote %d", want, n.Load())
	}
	if preDetach.Load() == 0 || postDetach.Load() == 0 {
		t.Errorf("the writes did not straddle the swap: %d before, %d after", preDetach.Load(), postDetach.Load())
	}
	t.Logf("Detach took %v; %d records before it, %d after", took, preDetach.Load(), postDetach.Load())
}

// A call inside the old hook holds the swap off, and a call that begins while
// the swap waits does not enter the old hook: it waits, and runs on the new
// side. Nothing is lost, and the wait ends when the call inside returns.
func TestDetachWaitsForTheCallInsideAndHoldsTheNextOne1577(t *testing.T) {
	state := NewH1State()
	state.rw.keepAlive = true
	inHook := make(chan struct{})
	release := make(chan struct{})
	var oldCalls, newCalls atomic.Int64
	state.rw.write = func([]byte) {
		oldCalls.Add(1)
		inHook <- struct{}{}
		<-release
	}
	newHook := func([]byte) { newCalls.Add(1) }

	first := make(chan error, 1)
	go func() { first <- state.rw.WriteHeader(nil, 200, nil) }()
	<-inHook // the first call is inside the old hook

	swapDone := make(chan struct{})
	go func() { swapHooks1577(state, newHook, nil, true); close(swapDone) }()
	select {
	case <-swapDone:
		t.Fatal("the swap returned while a call was inside the old hook")
	case <-time.After(150 * time.Millisecond):
	}

	second := make(chan error, 1)
	// A chunk, not a second head (a second final head sends nothing, celeris#1770):
	// any write that reaches the hook shows the same hold.
	go func() { second <- state.rw.Write(nil, []byte("x")) }()
	select {
	case err := <-second:
		t.Fatalf("a call that began while the swap waited was not held (it returned %v)", err)
	case <-time.After(150 * time.Millisecond):
	}
	if oldCalls.Load() != 1 {
		t.Fatalf("%d calls entered the old hook, want the one that began before the swap", oldCalls.Load())
	}

	close(release)
	for _, c := range []chan error{first, second} {
		select {
		case err := <-c:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a call did not finish after the old hook returned")
		}
	}
	select {
	case <-swapDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the swap did not finish after the old hook returned")
	}
	if oldCalls.Load() != 1 || newCalls.Load() != 1 {
		t.Errorf("old hook %d calls, new hook %d calls, want 1 and 1", oldCalls.Load(), newCalls.Load())
	}
}

// A write hook that panics (the call is recovered by whoever made it) does not
// leave the call counted: a Detach after it does not wait for it.
func TestDetachDoesNotWaitForACallThatPanicked1577(t *testing.T) {
	state := NewH1State()
	state.rw.keepAlive = true
	state.rw.write = func([]byte) { panic("engine fault in the write hook") }
	func() {
		defer func() { _ = recover() }()
		_ = state.rw.WriteHeader(nil, 200, nil)
		t.Error("the hook did not panic")
	}()
	done := make(chan struct{})
	go func() { swapHooks1577(state, func([]byte) {}, nil, true); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Detach waits for a call whose hook panicked")
	}
}
