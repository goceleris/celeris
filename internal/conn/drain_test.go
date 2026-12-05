package conn

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// fakeDrainHost is a connection as PollDrain sees it, guarded by mu.
type fakeDrainHost struct {
	mu     sync.Mutex
	unsent int
	err    error
}

func (h *fakeDrainHost) DrainState() (int, error) { return h.unsent, h.err }

func (h *fakeDrainHost) set(unsent int, err error) {
	h.mu.Lock()
	h.unsent, h.err = unsent, err
	h.mu.Unlock()
}

func pollAsync(ctx context.Context, h *fakeDrainHost, mark int) chan error {
	ch := make(chan error, 1)
	go func() { ch <- PollDrain(ctx, mark, &h.mu, h) }()
	return ch
}

// A wait ends when the queue is at the mark, not before, and a drained
// connection does not wait at all.
func TestPollDrainWaitsForTheMark(t *testing.T) {
	h := &fakeDrainHost{unsent: 100}
	ch := pollAsync(context.Background(), h, 10)
	time.Sleep(30 * time.Millisecond)
	h.set(50, nil)
	select {
	case err := <-ch:
		t.Fatalf("returned %v above the mark", err)
	case <-time.After(80 * time.Millisecond):
	}
	h.set(10, nil)
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("at the mark: %v", err)
		}
	case <-time.After(drainPollCeiling + time.Second):
		t.Fatal("not ended within the ceiling after the queue reached the mark")
	}
	start := time.Now()
	if err := PollDrain(context.Background(), 10, &h.mu, h); err != nil || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("a drained connection: %v after %v", err, time.Since(start))
	}
}

// The ends: the host's error (a close), ctx cancel and deadline, a ctx done
// before the call, and a negative mark that means 0. A close is noticed within the
// ceiling.
func TestPollDrainEnds(t *testing.T) {
	errEnd := errors.New("ended")
	h := &fakeDrainHost{unsent: 100}
	ch := pollAsync(context.Background(), h, 0)
	time.Sleep(30 * time.Millisecond)
	closedAt := time.Now()
	h.set(100, errEnd)
	select {
	case err := <-ch:
		if !errors.Is(err, errEnd) {
			t.Fatalf("after the host ended: %v", err)
		}
		if d := time.Since(closedAt); d > drainPollCeiling+time.Second {
			t.Fatalf("a close was noticed after %v, want within the ceiling %v", d, drainPollCeiling)
		}
	case <-time.After(drainPollCeiling + 2*time.Second):
		t.Fatal("a close did not end the wait")
	}

	h = &fakeDrainHost{unsent: 100}
	ctx, cancel := context.WithCancel(context.Background())
	ch = pollAsync(ctx, h, 0)
	time.Sleep(30 * time.Millisecond)
	cancel()
	if err := <-ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("after cancel: %v", err)
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer dcancel()
	if err := PollDrain(dctx, 0, &h.mu, h); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
	if err := PollDrain(ctx, 0, &h.mu, h); !errors.Is(err, context.Canceled) {
		t.Fatalf("done before the call: %v", err)
	}
	emptyHost := &fakeDrainHost{}
	if err := PollDrain(context.Background(), -7, &emptyHost.mu, emptyHost); err != nil {
		t.Fatalf("negative mark on a drained host: %v", err)
	}
}

// The interval follows the drain: a queue draining at a steady rate is looked
// at about when it will reach the mark, not at every millisecond, and a stalled
// one settles at the ceiling.
func TestPollDrainIntervalFollowsTheDrain(t *testing.T) {
	var polls atomic.Int64
	DrainPollHook = func() { polls.Add(1) }
	defer func() { DrainPollHook = nil }()

	// 1000 bytes drain at 10 KB/s: 100 ms to the mark at 0.
	h := &fakeDrainHost{unsent: 1000}
	start := time.Now()
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			el := time.Since(start)
			h.set(max(0, 1000-int(el.Seconds()*10000)), nil)
		}
	}()
	err := PollDrain(context.Background(), 0, &h.mu, h)
	close(stop)
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if n := polls.Load(); n > 12 {
		t.Errorf("%d looks for a 100 ms drain, want a handful (the first few at the floor, then one about when it empties)", n)
	}
	if took > 100*time.Millisecond+drainPollCeiling+200*time.Millisecond {
		t.Errorf("took %v for a 100 ms drain", took)
	}

	// A stalled peer: nothing drains. The looks settle at the ceiling: about
	// 20 a second, not 1000.
	polls.Store(0)
	stalled := &fakeDrainHost{unsent: 1000}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := PollDrain(ctx, 0, &stalled.mu, stalled); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if n := polls.Load(); n > 45 {
		t.Errorf("%d looks in 1.5 s at a stall, want at most about 30 (20 a second at the ceiling)", n)
	}
}

// H1State is allocated one per connection. It holds pointers and is over 512
// bytes, so the allocator adds an 8-byte header and the object is size+8 bytes:
// 696+8 is exactly the 704-byte Go size class, and one more word makes it 712,
// the 768 class, 64 more bytes for every connection of the server. Put a new
// field into a hole, or raise this bound on purpose, with a measurement.
func TestH1StateStaysInItsSizeClass(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("size classes below are the 64-bit ones")
	}
	const class = 704
	if sz := unsafe.Sizeof(H1State{}) + 8; sz > class { // the allocator's header
		t.Fatalf("H1State is %d bytes with its malloc header, over its %d-byte size class", sz, class)
	}
}

// clampDelay never hands a value out of the int64 range to the conversion: NaN,
// the infinities, 1e300 and everything else extreme land on the floor or the
// ceiling, never on the other end (on amd64 an unclamped float64 past the range
// converts to the most negative int64, which is the floor).
func TestClampDelayAtExtremes(t *testing.T) {
	for _, c := range []struct {
		name string
		in   float64
		want time.Duration
	}{
		{"NaN", math.NaN(), drainPollCeiling},
		{"+Inf", math.Inf(1), drainPollCeiling},
		{"-Inf", math.Inf(-1), drainPollFloor},
		{"1e300", 1e300, drainPollCeiling},
		{"past int64", 9.3e18, drainPollCeiling},
		{"max int64 as float", float64(math.MaxInt64), drainPollCeiling},
		{"2^63", 1 << 63, drainPollCeiling},
		{"-1", -1, drainPollFloor},
		{"-1e300", -1e300, drainPollFloor},
		{"0", 0, drainPollFloor},
		{"1e-300", 1e-300, drainPollFloor},
		{"the floor", float64(drainPollFloor), drainPollFloor},
		{"just over the floor", float64(drainPollFloor) + 1, drainPollFloor + 1},
		{"1 ms", 1e6, time.Millisecond},
		{"just under the ceiling", float64(drainPollCeiling) - 1000, drainPollCeiling - 1000},
		{"the ceiling", float64(drainPollCeiling), drainPollCeiling},
	} {
		if got := clampDelay(c.in); got != c.want {
			t.Errorf("clampDelay(%s = %v) = %v, want %v", c.name, c.in, got, c.want)
		}
	}
}

// nextDelay at ordinary and extreme inputs: always in [floor, ceiling]; the
// estimate when there is progress; the doubling when there is none.
func TestNextDelay(t *testing.T) {
	ms := time.Millisecond
	for _, c := range []struct {
		name               string
		prev               time.Duration
		over, gone         int
		elapsed, want, tol time.Duration
	}{
		{"steady drain: 1000 over, 1000 gone in 10 ms", drainPollFloor, 1000, 1000, 10 * ms, 10 * ms, 0},
		{"half the way: 500 over, 500 gone in 10 ms", drainPollFloor, 500, 500, 10 * ms, 10 * ms, 0},
		{"fast: 10 over, 1e6 gone in 1 ms", drainPollFloor, 10, 1_000_000, ms, drainPollFloor, 0},
		{"slow: 1e6 over, 1 gone in 1 s", drainPollFloor, 1_000_000, 1, time.Second, drainPollCeiling, 0},
		{"1 byte per 2.3 minutes, 7 MiB to go", drainPollFloor, 7 << 20, 1, 140 * time.Second, drainPollCeiling, 0},
		{"max int over, 1 gone, max elapsed", drainPollFloor, math.MaxInt, 1, time.Duration(math.MaxInt64), drainPollCeiling, 0},
		{"1 over, max int gone, 1 ns", drainPollFloor, 1, math.MaxInt, 1, drainPollFloor, 0},
		{"no progress doubles", 100 * time.Microsecond, 1000, 0, 10 * ms, 200 * time.Microsecond, 0},
		{"no progress from the floor", drainPollFloor, 1000, -5, 10 * ms, 2 * drainPollFloor, 0},
		{"no progress at the ceiling stays", drainPollCeiling, 1000, 0, 10 * ms, drainPollCeiling, 0},
		{"no progress past half the ceiling", 40 * ms, 1000, 0, 10 * ms, drainPollCeiling, 0},
		{"no elapsed time", 100 * time.Microsecond, 1000, 10, 0, 200 * time.Microsecond, 0},
		{"nothing over the mark", 100 * time.Microsecond, 0, 10, 10 * ms, 200 * time.Microsecond, 0},
		{"negative over", 100 * time.Microsecond, -7, 10, 10 * ms, 200 * time.Microsecond, 0},
		{"zero prev", 0, 1000, 0, 10 * ms, drainPollFloor, 0},
		{"negative prev", -time.Second, 1000, 0, 10 * ms, drainPollFloor, 0},
		{"huge prev", time.Duration(math.MaxInt64), 1000, 0, 10 * ms, drainPollCeiling, 0},
	} {
		got := nextDelay(c.prev, c.over, c.gone, c.elapsed)
		if got < drainPollFloor || got > drainPollCeiling {
			t.Errorf("%s: nextDelay = %v, outside [%v, %v]", c.name, got, drainPollFloor, drainPollCeiling)
		}
		if d := got - c.want; d < -c.tol || d > c.tol {
			t.Errorf("%s: nextDelay = %v, want %v", c.name, got, c.want)
		}
	}
}
