package limit

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewZeroAndNegativeAreNil(t *testing.T) {
	for _, n := range []int{0, -1, -1 << 30} {
		if l := New(n); l != nil {
			t.Fatalf("New(%d) = %v, want nil (no limit)", n, l)
		}
	}
	if New(1) == nil {
		t.Fatal("New(1) = nil")
	}
}

func TestAcquireReleaseExact(t *testing.T) {
	l := New(3)
	for i := range 3 {
		if !l.TryAcquire() {
			t.Fatalf("acquire %d refused below the limit", i)
		}
	}
	if l.TryAcquire() {
		t.Fatal("acquire succeeded at the limit")
	}
	if got := l.Count(); got != 3 {
		t.Fatalf("Count = %d, want 3", got)
	}
	if h := l.Headroom(); h != 0 {
		t.Fatalf("Headroom = %d at the limit", h)
	}
	l.Release()
	if h := l.Headroom(); h != 1 {
		t.Fatalf("Headroom = %d, want 1", h)
	}
	if !l.TryAcquire() {
		t.Fatal("acquire refused after a release")
	}
	for range 3 {
		l.Release()
	}
	if got := l.Count(); got != 0 {
		t.Fatalf("Count = %d after all releases, want 0", got)
	}
}

// Two goroutines per slot race to cross the limit together: never more than
// max are held at once.
func TestCrossTogetherNeverExceedsLimit(t *testing.T) {
	const lim = 7
	l := New(lim)
	var held, peak atomic.Int64
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 2000 {
				if !l.TryAcquire() {
					continue
				}
				n := held.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				held.Add(-1)
				l.Release()
			}
		}()
	}
	wg.Wait()
	if p := peak.Load(); p > lim {
		t.Fatalf("peak holders %d above the limit %d", p, lim)
	}
	if c := l.Count(); c != 0 {
		t.Fatalf("Count = %d after the run, want 0", c)
	}
}

func TestReleaseWakesGatedWaitersOnce(t *testing.T) {
	l := New(1)
	var a, b atomic.Int32
	wa := l.NewWaiter(func() { a.Add(1) })
	wb := l.NewWaiter(func() { b.Add(1) })
	if !l.TryAcquire() {
		t.Fatal("first acquire refused")
	}
	if wa.Gate() || wb.Gate() {
		t.Fatal("Gate took a slot at the limit")
	}
	if !wa.Gated() || !wb.Gated() {
		t.Fatal("waiters are not gated")
	}
	l.Release() // limit -> limit-1: wakes both, once
	if a.Load() != 1 || b.Load() != 1 {
		t.Fatalf("wakes = %d, %d, want 1, 1", a.Load(), b.Load())
	}
	if wa.Gated() || wb.Gated() {
		t.Fatal("a woken waiter still reads gated")
	}
	// A release that does not cross the limit wakes nobody.
	if !l.TryAcquire() {
		t.Fatal("acquire after the wake refused")
	}
	if l.TryAcquire() {
		t.Fatal("second acquire passed the limit of 1")
	}
	l.Release()
	wa.Close()
	wb.Close()
}

func TestGateRetryTakesAFreedSlot(t *testing.T) {
	l := New(1)
	w := l.NewWaiter(func() {})
	if !l.TryAcquire() {
		t.Fatal("acquire")
	}
	l.Release() // the slot frees "between" a failed TryAcquire and the Gate
	if !w.Gate() {
		t.Fatal("Gate did not take the slot that was free")
	}
	if w.Gated() {
		t.Fatal("waiter gated while holding a slot")
	}
	w.Close()
	l.Release()
}

// The lost-wake hunt: acceptors that gate and sleep until woken must all make
// progress while releasers free slots one at a time.
func TestNoLostWake(t *testing.T) {
	const slots, acceptors, rounds = 2, 16, 400
	l := New(slots)
	var wg sync.WaitGroup
	done := make(chan struct{})
	for range acceptors {
		wg.Add(1)
		ch := make(chan struct{}, 1)
		w := l.NewWaiter(func() {
			select {
			case ch <- struct{}{}:
			default:
			}
		})
		go func() {
			defer wg.Done()
			defer w.Close()
			for range rounds {
				for !l.TryAcquire() {
					if w.Gate() {
						break
					}
					select {
					case <-ch:
					case <-time.After(5 * time.Second):
						t.Error("acceptor slept with a slot free: lost wake")
						return
					}
				}
				time.Sleep(time.Microsecond)
				l.Release()
			}
		}()
	}
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("acceptors did not finish")
	}
	if c := l.Count(); c != 0 {
		t.Fatalf("Count = %d, want 0", c)
	}
}

func TestWaiterCloseIdempotent(t *testing.T) {
	l := New(1)
	w := l.NewWaiter(func() { t.Error("woken after Close") })
	w.Close()
	w.Close()
	l.TryAcquire()
	l.Release()
}

type fakeConn struct {
	net.Conn
	closes atomic.Int32
}

func (f *fakeConn) Close() error { f.closes.Add(1); return nil }

func TestWrapConnNilIsIdentity(t *testing.T) {
	f := &fakeConn{}
	if got := WrapConn(f, nil); got != net.Conn(f) {
		t.Fatal("WrapConn with a nil limiter wrapped the conn")
	}
}

func TestWrapConnReleasesOnceOnClose(t *testing.T) {
	l := New(2)
	if !l.TryAcquire() {
		t.Fatal("acquire")
	}
	f := &fakeConn{}
	c := WrapConn(f, l)
	_ = c.Close()
	_ = c.Close()
	if f.closes.Load() != 2 {
		t.Fatalf("underlying Close calls = %d, want 2 (every call forwarded)", f.closes.Load())
	}
	if got := l.Count(); got != 0 {
		t.Fatalf("Count = %d, want 0: the slot is given back once", got)
	}
}

// BenchmarkAcquireRelease is the cost the accept and close paths pay for the
// limit: one compare and swap at the accept, one atomic add and a compare at
// the close. "nil" is a server with no MaxConns: the engines test the pointer
// and call nothing (the loop below tests it as they do).
func BenchmarkAcquireRelease(b *testing.B) {
	b.Run("nil", func(b *testing.B) {
		var l *Limiter
		var n int
		for range b.N {
			if l != nil && l.TryAcquire() {
				n++
				l.Release()
			}
		}
		_ = n
	})
	b.Run("limit-far-above/1-goroutine", func(b *testing.B) {
		l := New(1 << 20)
		for range b.N {
			l.TryAcquire()
			l.Release()
		}
	})
	b.Run("limit-far-above/parallel", func(b *testing.B) {
		l := New(1 << 20)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				l.TryAcquire()
				l.Release()
			}
		})
	})
}
