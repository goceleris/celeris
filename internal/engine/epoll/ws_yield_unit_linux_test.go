//go:build linux

package epoll

import (
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/goceleris/celeris/internal/engine"
)

// The yield runs the hook, clears the flag and returns; one batch yields once.
func TestYieldAfterWSBatch(t *testing.T) {
	var n int
	f := func(net.Addr) { n++ }
	testHookWSYield.Store(&f)
	t.Cleanup(func() { testHookWSYield.Store(nil) })
	l := &Loop{wsPending: true}
	l.yieldAfterWSBatch()
	if l.wsPending {
		t.Fatal("the yield must clear the flag")
	}
	if n != 1 {
		t.Fatalf("one delivered batch: %d yields, want 1", n)
	}
}

// The yield gives up the processor: with one processor, a goroutine that is
// runnable runs while yieldAfterWSBatch is in runtime.Gosched. Removing the
// call fails this test every time (the hook cannot see that): with one
// processor and nothing else to wait for, the goroutine cannot run.
//
// With the call it can still miss on one try, by the scheduler's own rule: about
// once in 61 ticks it takes a goroutine from the global queue, where the yielding
// goroutine has just been put, before the local one, so the yielder resumes first.
// The yield is tried again, up to 20 times, until the goroutine has run; 20
// misses in a row do not happen.
func TestYieldAfterWSBatchGivesUpTheProcessor(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	var ran atomic.Bool
	done := make(chan struct{})
	go func() {
		ran.Store(true)
		close(done)
	}()
	l := &Loop{}
	tries := 0
	for tries < 20 && !ran.Load() {
		l.wsPending = true
		l.yieldAfterWSBatch()
		tries++
	}
	got := ran.Load()
	<-done
	if !got {
		t.Fatalf("a goroutine that was runnable did not run in %d yields: the loop did not give up its processor", tries)
	}
}

// wrapWSDelivery hands every read to the connection's own callback first, and
// then applies the rule: a read of at least half the buffer does not ask for
// the yield and marks the connection; the next read that is not big clears the
// mark and does not ask either; any other read asks. A connection promoted to
// its dispatch goroutine never asks, and its reads are delivered all the same.
func TestWrapWSDeliveryRule(t *testing.T) {
	const buf = 8192
	l := &Loop{}
	l.resolved.BufferSize = buf
	cs := &connState{}
	var delivered, pendingAtDelivery int
	deliver := func([]byte) {
		delivered++
		if l.wsPending {
			pendingAtDelivery++
		}
	}
	w := l.wrapWSDelivery(cs, deliver)
	asks := func(n int) bool {
		l.wsPending = false
		w(make([]byte, n))
		return l.wsPending
	}
	steps := []struct {
		n    int
		asks bool
		why  string
	}{
		{256, true, "a small frame"},
		{1, true, "a one byte read"},
		{buf/engine.WSBigReadDiv - 1, true, "one byte under half the buffer"},
		{buf / engine.WSBigReadDiv, false, "exactly half the buffer is big"},
		{100, false, "the next small read clears the mark and does not ask"},
		{100, true, "and the one after it asks"},
		{buf, false, "a full buffer is big"},
		{buf, false, "another one"},
		{buf, false, "and another one"},
		{8, false, "the tail of the message clears the mark"},
		{8, true, "the next small frame asks again"},
	}
	for i, s := range steps {
		if got := asks(s.n); got != s.asks {
			t.Fatalf("step %d (%s, %d bytes): asks = %v, want %v", i, s.why, s.n, got, s.asks)
		}
	}
	if delivered != len(steps) {
		t.Fatalf("delivered %d reads, want %d", delivered, len(steps))
	}
	if pendingAtDelivery != 0 {
		t.Fatalf("the flag was already set when %d reads were delivered: the callback runs first", pendingAtDelivery)
	}

	cs.asyncPromoted.Store(true)
	before := delivered
	for _, n := range []int{1, 256, buf} {
		if asks(n) {
			t.Fatalf("a promoted connection asked for the yield on a read of %d bytes", n)
		}
	}
	if delivered != before+3 {
		t.Fatal("a promoted connection's reads must still be delivered")
	}
}

// wsPending sits in padding of Loop: the field after it is where it was
// without it (the layout rule for Loop: no pre-existing field moves).
func TestWSPendingSitsInLoopPadding(t *testing.T) {
	var l Loop
	if got, want := unsafe.Offsetof(l.wsPending), unsafe.Offsetof(l.fdCapWarned)+1; got != want {
		t.Fatalf("wsPending is at offset %d, want %d (the byte after fdCapWarned)", got, want)
	}
	if got, want := unsafe.Offsetof(l.dirtyHead), unsafe.Offsetof(l.fdCapWarned)+8; got != want {
		t.Fatalf("dirtyHead is at offset %d, want %d: a field was added ahead of it; wsPending is to sit in the padding after fdCapWarned", got, want)
	}
}
