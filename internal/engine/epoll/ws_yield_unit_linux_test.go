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
// then asks for the yield when the read completed a small message (the frame
// tracker, engine.WSFrameTracker): a read that ends inside a frame does not
// ask, nor does any read of a message larger than the buffer, whatever its
// size. A connection promoted to its dispatch goroutine never asks, and its
// reads are delivered all the same.
func TestWrapWSDeliveryRule(t *testing.T) {
	if !engine.WSYieldAsk {
		t.Skip("built with -tags yieldoff: the placement control never asks")
	}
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
	asks := func(b []byte) bool {
		l.wsPending = false
		w(b)
		return l.wsPending
	}
	frame := func(n int) []byte { // a masked client binary frame, zero key
		var h []byte
		switch {
		case n <= 125:
			h = []byte{0x82, 0x80 | byte(n)}
		case n <= 0xffff:
			h = []byte{0x82, 0x80 | 126, byte(n >> 8), byte(n)}
		default:
			h = []byte{0x82, 0x80 | 127, 0, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
		}
		return append(append(h, 0, 0, 0, 0), make([]byte, n)...)
	}
	f4087, f4088, f8185, f16k := frame(4087), frame(4088), frame(8185), frame(16384)
	steps := []struct {
		b    []byte
		asks bool
		why  string
	}{
		{frame(256), true, "a small frame"},
		{frame(1), true, "a one byte frame"},
		{f4087, true, "4087 bytes, one read under half the buffer"},
		{f4088, true, "4088 bytes, one read of exactly half the buffer: asks too"},
		{frame(8184), true, "8184 bytes, 8192 on the wire: the largest small message"},
		{f8185[:buf], false, "8185 bytes is over the buffer: its first read"},
		{f8185[buf:], false, "and its tail"},
		{f16k[:buf], false, "a 16 KiB message: full read"},
		{f16k[buf : 2*buf], false, "full read"},
		{f16k[2*buf:], false, "the tail of a large message does not ask"},
		{f4087[:1448], false, "a small frame the kernel cut: first piece"},
		{f4087[1448:2896], false, "second piece"},
		{f4087[2896:], true, "the piece that completes it asks"},
		{append(frame(7), frame(7)...), true, "two small frames in one read"},
		{append(frame(7), f4088[:100]...), true, "a small frame and the start of the next"},
		{f4088[100:], true, "the rest of that one"},
	}
	for i, s := range steps {
		if got := asks(s.b); got != s.asks {
			t.Fatalf("step %d (%s, %d bytes): asks = %v, want %v", i, s.why, len(s.b), got, s.asks)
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
	for _, n := range []int{1, 256, 4088} {
		if asks(frame(n)) {
			t.Fatalf("a promoted connection asked for the yield on a frame of %d bytes", n)
		}
	}
	if delivered != before+3 {
		t.Fatal("a promoted connection's reads must still be delivered")
	}
	// Reverted or not, a connection the tracker lost sight of never asks again.
	cs.asyncPromoted.Store(false)
	if asks(frame(7)) {
		t.Fatal("a connection that was promoted asked for the yield after it")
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
