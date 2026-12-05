package websocket

import (
	"errors"
	"io"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// closeErrRounds is how many close-while-reading rounds the reproduction
// runs. Each round has up to eight readers (GOMAXPROCS-1) polling next() on
// the reader being closed. On the code before celeris#1518 was fixed, 500000
// rounds on ten cores returned io.EOF between 20 and 220 times in every run;
// with the fix none ever does, whatever the count. The race detector slows
// each round down about tenfold, and the count is lowered to match.
func closeErrRounds() int {
	if raceEnabled {
		return 40000
	}
	return 500000
}

// TestChanReaderCloseErrorVisibleToAwakeReader closes a reader with
// ErrReadLimit from one goroutine while another polls next() on it without
// ever parking (the reader is awake, there is nothing buffered). Every round
// must end with ErrReadLimit: the reader that sees the closed state must see
// the close error with it, never io.EOF (celeris#1518).
func TestChanReaderCloseErrorVisibleToAwakeReader(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		prev := runtime.GOMAXPROCS(2)
		t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	}
	readers := min(max(runtime.GOMAXPROCS(0)-1, 1), 8)
	var eof, other atomic.Int64
	rounds := closeErrRounds()
	for range rounds {
		r := newChanReader(4, 0, 0)
		var start atomic.Bool
		var wg sync.WaitGroup
		for range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !start.Load() {
				}
				_, err := r.next()
				switch {
				case err == nil:
					other.Add(1) // a chunk from an empty reader
				case errors.Is(err, ErrReadLimit):
				case err == io.EOF:
					eof.Add(1)
				default:
					other.Add(1)
				}
			}()
		}
		start.Store(true)
		spinFor(rand.IntN(512))
		r.closeWith(ErrReadLimit)
		wg.Wait()
	}
	if eof.Load() != 0 || other.Load() != 0 {
		t.Errorf("after closeWith(ErrReadLimit), next returned io.EOF in %d and another error in %d of %d reads; want ErrReadLimit every time",
			eof.Load(), other.Load(), rounds*readers)
	}
}

// spinFor burns a few cycles so the closer lands at a varying point of the
// reader's loop.
//
//go:noinline
func spinFor(n int) {
	for i := 0; i < n; i++ {
		runtime.KeepAlive(i)
	}
}

// TestChanReaderCloseFirstCloserWins pins which close is reported when two
// closers run: the first one's error, or io.EOF when the first passed nil.
// A later closeWith never replaces it, in either order.
func TestChanReaderCloseFirstCloserWins(t *testing.T) {
	other := errors.New("engine error")
	cases := []struct {
		name  string
		first error
		later error
		want  error
	}{
		{"nil then error", nil, ErrReadLimit, io.EOF},
		{"error then nil", ErrReadLimit, nil, ErrReadLimit},
		{"error then other error", ErrReadLimit, other, ErrReadLimit},
		{"other error then error", other, ErrReadLimit, other},
		{"nil alone", nil, nil, io.EOF},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newChanReader(4, 0, 0)
			r.closeWith(tc.first)
			r.closeWith(tc.later)
			for i := range 3 {
				if _, err := r.Read(make([]byte, 4)); err != tc.want {
					t.Fatalf("read %d: err = %v, want %v", i, err, tc.want)
				}
			}
		})
	}
}

// TestChanReaderCloseRacingClosersAgree runs closers with different errors at
// once. Exactly one wins, and every reader of the closed state sees that same
// error, including a reader that polls next() while the closers race.
func TestChanReaderCloseRacingClosersAgree(t *testing.T) {
	errs := []error{nil, ErrReadLimit, errors.New("engine error")}
	for range 500 {
		r := newChanReader(4, 0, 0)
		var wg sync.WaitGroup
		for _, e := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r.closeWith(e)
			}()
		}
		var first error
		for {
			_, err := r.next()
			if err != nil {
				first = err
				break
			}
		}
		wg.Wait()
		for i := range 3 {
			if _, err := r.Read(make([]byte, 4)); err != first {
				t.Fatalf("read %d after the close: err = %v, first reported %v", i, err, first)
			}
		}
		ok := false
		for _, e := range errs {
			if e == nil && first == io.EOF || e != nil && e == first {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("reported %v, which no closer passed", first)
		}
	}
}

// TestChanReaderCloseErrorAfterBuffered checks the order celeris#484 needs:
// chunks in the channel and in the spill are all delivered, in order, before
// the close error, and the error then repeats.
func TestChanReaderCloseErrorAfterBuffered(t *testing.T) {
	r := newChanReader(2, 0, 0) // the third and fourth chunks spill
	chunks := []string{"a", "b", "c", "d"}
	for _, c := range chunks {
		if !r.Append([]byte(c)) {
			t.Fatalf("Append(%q) dropped", c)
		}
	}
	if r.spillLen.Load() == 0 {
		t.Fatal("test setup: nothing spilled")
	}
	r.closeWith(ErrReadLimit)
	if r.Append([]byte("late")) {
		t.Fatal("Append after the close was accepted")
	}
	buf := make([]byte, 8)
	for _, want := range chunks {
		n, err := r.Read(buf)
		if err != nil || string(buf[:n]) != want {
			t.Fatalf("Read = %q, %v; want %q, nil (buffered data comes before the close)", buf[:n], err, want)
		}
	}
	for i := range 3 {
		if n, err := r.Read(buf); n != 0 || err != ErrReadLimit {
			t.Fatalf("read %d after draining: n=%d err=%v, want 0, ErrReadLimit", i, n, err)
		}
	}
}

// BenchmarkChanReaderAppendRead is the per-message hot path on one goroutine:
// an Append followed by the Read that consumes it, on an open reader. It is
// portable; the contended chanReader benchmarks are linux-only.
func BenchmarkChanReaderAppendRead(b *testing.B) {
	r := newChanReader(256, 0, 0)
	chunk := make([]byte, 64)
	buf := make([]byte, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		r.Append(chunk)
		if _, err := r.Read(buf); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkChanReaderAppendClosed is Append on a closed reader: the single
// atomic load of its fast path.
func BenchmarkChanReaderAppendClosed(b *testing.B) {
	r := newChanReader(256, 0, 0)
	r.closeWith(ErrReadLimit)
	chunk := make([]byte, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		r.Append(chunk)
	}
}
