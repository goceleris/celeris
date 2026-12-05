package conn

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
	"unsafe"
)

// fakeDrainHost is a connection as Drain sees it, guarded by mu.
type fakeDrainHost struct {
	mu     sync.Mutex
	unsent int
	err    error
}

func (h *fakeDrainHost) DrainState() (int, error) { return h.unsent, h.err }

func (h *fakeDrainHost) set(d *Drain, unsent int, err error) {
	h.mu.Lock()
	h.unsent, h.err = unsent, err
	d.Wake()
	h.mu.Unlock()
}

func TestDrainWaitsForTheMarkAndEnds(t *testing.T) {
	h := &fakeDrainHost{unsent: 100}
	d := NewDrain(&h.mu, h)
	wait := func(ctx context.Context, mark int) chan error {
		ch := make(chan error, 1)
		go func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			ch <- d.Wait(ctx, mark)
		}()
		return ch
	}
	ch := wait(context.Background(), 10)
	time.Sleep(20 * time.Millisecond)
	h.set(d, 50, nil)
	select {
	case err := <-ch:
		t.Fatalf("returned %v above the mark", err)
	case <-time.After(30 * time.Millisecond):
	}
	h.set(d, 10, nil)
	if err := <-ch; err != nil {
		t.Fatalf("at the mark: %v", err)
	}

	errEnd := errors.New("ended")
	h.set(d, 100, nil)
	ch = wait(context.Background(), 0)
	time.Sleep(20 * time.Millisecond)
	h.set(d, 100, errEnd)
	if err := <-ch; !errors.Is(err, errEnd) {
		t.Fatalf("after the host ended: %v", err)
	}

	h.set(d, 100, nil)
	ctx, cancel := context.WithCancel(context.Background())
	ch = wait(ctx, 0)
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("after cancel: %v", err)
	}
	if d.waiters != 0 {
		t.Fatalf("%d waiters left registered", d.waiters)
	}
}

// Two waiters with different marks: the wake serves the one that is due, and the
// other keeps waiting.
func TestDrainTwoWaiters(t *testing.T) {
	h := &fakeDrainHost{unsent: 100}
	d := NewDrain(&h.mu, h)
	run := func(mark int) chan error {
		ch := make(chan error, 1)
		go func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			ch <- d.Wait(context.Background(), mark)
		}()
		return ch
	}
	low, high := run(10), run(60)
	time.Sleep(30 * time.Millisecond)
	h.set(d, 50, nil)
	if err := <-high; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-low:
		t.Fatalf("the waiter of mark 10 returned %v at 50", err)
	case <-time.After(30 * time.Millisecond):
	}
	h.set(d, 0, nil)
	if err := <-low; err != nil {
		t.Fatal(err)
	}
}

// A connection that never waits holds a nil pointer and wakes nothing; the first
// Drain makes the state, once.
func TestH1StateDrainIsLazy(t *testing.T) {
	s := NewH1State()
	if s.drain != nil {
		t.Fatal("a new H1State holds a drain")
	}
	s.WakeDrain() // no state: nothing to wake
	h := &fakeDrainHost{}
	d := s.Drain(&h.mu, h)
	if d == nil || s.Drain(&h.mu, h) != d {
		t.Fatal("Drain did not make the state once")
	}
}

// H1State is allocated one per connection, and 704 bytes is the Go size class
// that its pointer to the drain state fits in exactly (696 before it was added):
// one more field makes it 768, 9 percent more memory for every connection of
// the server, whether or not it ever waits. Put a new field into a hole, or
// raise this bound on purpose.
func TestH1StateStaysInItsSizeClass(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("size classes below are the 64-bit ones")
	}
	const class = 704
	if sz := unsafe.Sizeof(H1State{}); sz > class {
		t.Fatalf("H1State is %d bytes, over its %d-byte size class", sz, class)
	}
}
