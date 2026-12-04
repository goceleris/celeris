package websocket

import (
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// setSpin sets the package-level spin bound for the rest of the test and
// restores it afterwards. Readers copy the bound when they are constructed,
// so build the reader after calling this. None of the tests in this package
// run in parallel, so the variable is never written while another test
// constructs a reader.
func setSpin(t testing.TB, d time.Duration) {
	t.Helper()
	old := wsSpin
	wsSpin = d
	t.Cleanup(func() { wsSpin = old })
}

// hot marks the reader as having just had a short wait, so its next wait
// spins. White-box: the adaptive rule itself is tested separately.
func hot(r *chanReader) *chanReader {
	r.lastWait = 0
	return r
}

func TestSpinFromEnv(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"1", time.Microsecond},
		{"50", 50 * time.Microsecond},
		{"200", 200 * time.Microsecond},
		{"201", 0},
		{"1000000", 0},
		{"-5", 0},
		{"abc", 0},
		{"50us", 0},
		{" 50", 0},
	} {
		if got := spinFromEnv(tc.in); got != tc.want {
			t.Errorf("spinFromEnv(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// With the spin off the reader keeps no spin state and never enters it.
func TestChanReaderSpinOffNeverSpins(t *testing.T) {
	setSpin(t, 0)
	r := newChanReader(8, 0, 0)
	if r.spin != 0 || r.lastWait != 0 {
		t.Fatalf("off reader has spin state: spin=%v lastWait=%v", r.spin, r.lastWait)
	}
	go func() {
		time.Sleep(5 * time.Millisecond)
		r.Append([]byte("x"))
	}()
	chunk, err := r.next()
	if err != nil || string(chunk) != "x" {
		t.Fatalf("next = %q, %v", chunk, err)
	}
	if r.spinEntered != 0 || r.lastWait != 0 {
		t.Fatalf("spin off but spinEntered=%d lastWait=%v", r.spinEntered, r.lastWait)
	}
}

// A chunk that arrives while the reader is spinning is returned by the spin.
func TestChanReaderSpinChunkArrivesDuringSpin(t *testing.T) {
	setSpin(t, 5*time.Second) // far longer than the test waits: only a chunk can end it
	r := hot(newChanReader(8, 0, 0))
	go func() {
		time.Sleep(10 * time.Millisecond)
		r.Append([]byte("early"))
	}()
	start := time.Now()
	chunk, err := r.next()
	if err != nil || string(chunk) != "early" {
		t.Fatalf("next = %q, %v", chunk, err)
	}
	if r.spinEntered != 1 {
		t.Fatalf("spinEntered = %d, want 1", r.spinEntered)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("returned only after %v: the spin did not deliver the chunk", time.Since(start))
	}
	if r.lastWait == 0 || r.lastWait >= r.spin {
		t.Fatalf("lastWait = %v, want the short real wait", r.lastWait)
	}
}

// A chunk that arrives after the bound still wakes the reader, which has by
// then parked on the channel.
func TestChanReaderSpinChunkArrivesAfterBound(t *testing.T) {
	setSpin(t, 2*time.Millisecond)
	r := hot(newChanReader(8, 0, 0))
	go func() {
		time.Sleep(80 * time.Millisecond)
		r.Append([]byte("late"))
	}()
	start := time.Now()
	chunk, err := r.next()
	if err != nil || string(chunk) != "late" {
		t.Fatalf("next = %q, %v", chunk, err)
	}
	if el := time.Since(start); el < 40*time.Millisecond {
		t.Fatalf("returned after %v, before the chunk was sent", el)
	}
	if r.spinEntered != 1 {
		t.Fatalf("spinEntered = %d, want 1", r.spinEntered)
	}
	if r.lastWait < r.spin {
		t.Fatalf("lastWait = %v after a long wait, want at least the bound %v", r.lastWait, r.spin)
	}
}

// Close during the spin returns the close error.
func TestChanReaderSpinCloseDuringSpin(t *testing.T) {
	setSpin(t, 5*time.Second)
	want := errors.New("engine closed")
	r := hot(newChanReader(8, 0, 0))
	go func() {
		time.Sleep(10 * time.Millisecond)
		r.closeWith(want)
	}()
	start := time.Now()
	chunk, err := r.next()
	if chunk != nil || !errors.Is(err, want) {
		t.Fatalf("next = %q, %v, want the close error", chunk, err)
	}
	if r.spinEntered != 1 {
		t.Fatalf("spinEntered = %d, want 1", r.spinEntered)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("close seen only after %v: the spin did not stop on close", time.Since(start))
	}
	// And the error is sticky, as with the spin off.
	if _, err := r.next(); !errors.Is(err, want) {
		t.Fatalf("second next = %v, want the close error", err)
	}
}

// A chunk placed in the spill while the reader spins (the channel is empty,
// celeris#705's state) ends the spin; it is promoted and delivered, and the
// reader is not left parked on an empty channel with a stranded chunk.
func TestChanReaderSpinSeesSpilledChunk(t *testing.T) {
	setSpin(t, 5*time.Second)
	r := hot(newChanReader(4, 0, 0))
	go func() {
		time.Sleep(10 * time.Millisecond)
		r.spillMu.Lock()
		r.spill = append(r.spill, []byte("spilled"))
		r.spillLen.Store(int64(len(r.spill)))
		r.spillMu.Unlock()
	}()
	start := time.Now()
	chunk, err := r.next()
	if err != nil || string(chunk) != "spilled" {
		t.Fatalf("next = %q, %v", chunk, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("took %v: the spin did not notice the spilled chunk", time.Since(start))
	}
	if r.hasSpill() {
		t.Fatal("spill not drained")
	}
}

// When the spin runs out with nothing arrived, the loop goes round again and
// runs promoteSpill before the reader parks. A chunk that reached the spill
// without the lock-free spillLen showing it (spillChunk between its append and
// its store) is found at that point, not stranded. Falling straight from the
// spin into the blocking select would hang here.
func TestChanReaderSpinEndsThenPromotesSpill(t *testing.T) {
	setSpin(t, 30*time.Millisecond)
	r := hot(newChanReader(4, 0, 0))
	go func() {
		time.Sleep(5 * time.Millisecond)
		r.spillMu.Lock()
		r.spill = append(r.spill, []byte("hidden"))
		r.spillMu.Unlock() // spillLen deliberately left at zero
	}()

	done := make(chan []byte, 1)
	go func() {
		chunk, _ := r.next()
		done <- chunk
	}()
	select {
	case chunk := <-done:
		if string(chunk) != "hidden" {
			t.Fatalf("next = %q", chunk)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader parked with a chunk in the spill")
	}
}

// The adaptive rule: a reader spins only if the wait before its previous
// chunk was shorter than the bound.
func TestChanReaderSpinAdaptiveRule(t *testing.T) {
	const bound = 100 * time.Millisecond
	setSpin(t, bound)

	t.Run("long previous wait does not spin", func(t *testing.T) {
		r := newChanReader(8, 0, 0)
		r.lastWait = 10 * bound
		go func() {
			time.Sleep(2 * time.Millisecond)
			r.Append([]byte("a"))
		}()
		if _, err := r.next(); err != nil {
			t.Fatal(err)
		}
		if r.spinEntered != 0 {
			t.Fatalf("spun after a long wait: spinEntered=%d", r.spinEntered)
		}
	})

	t.Run("short previous wait spins", func(t *testing.T) {
		r := newChanReader(8, 0, 0)
		r.lastWait = bound / 10
		go func() {
			time.Sleep(2 * time.Millisecond)
			r.Append([]byte("a"))
		}()
		if _, err := r.next(); err != nil {
			t.Fatal(err)
		}
		if r.spinEntered != 1 {
			t.Fatalf("did not spin after a short wait: spinEntered=%d", r.spinEntered)
		}
	})

	t.Run("fresh reader starts cold", func(t *testing.T) {
		r := newChanReader(8, 0, 0)
		go func() {
			time.Sleep(2 * time.Millisecond)
			r.Append([]byte("a"))
		}()
		if _, err := r.next(); err != nil {
			t.Fatal(err)
		}
		if r.spinEntered != 0 {
			t.Fatalf("a fresh reader spun: spinEntered=%d", r.spinEntered)
		}
	})

	t.Run("sequence: cold, hot, slow, cold again", func(t *testing.T) {
		r := newChanReader(8, 0, 0)
		step := func(name string, after time.Duration, wantSpins uint64) {
			t.Helper()
			go func() {
				time.Sleep(after)
				r.Append([]byte("x"))
			}()
			if _, err := r.next(); err != nil {
				t.Fatal(err)
			}
			if r.spinEntered != wantSpins {
				t.Fatalf("%s: spinEntered = %d, want %d (lastWait=%v)", name, r.spinEntered, wantSpins, r.lastWait)
			}
		}
		step("first wait is cold and parks", time.Millisecond, 0)
		step("short wait before it: spins", time.Millisecond, 1)
		step("spins again while hot, but the chunk is slow", 3*bound, 2)
		step("the slow wait made it cold: parks", time.Millisecond, 2)
		step("that short wait made it hot: spins", time.Millisecond, 3)
	})
}

// spinScenario drives a reader to a stream of chunks and a close, to be run
// with the spin off and on. The observable result, the sequence of chunks and
// the final error, must be the same in both modes.
type spinScenario struct {
	name string
	run  func(r *chanReader)
	// want is the full expected result: chunks in order, then the error.
	want []string
}

// errSpinTest is the close error of the tests that check the error itself.
// The table scenarios close with nil (io.EOF) instead: the close error can be
// lost to io.EOF by a reader that is awake between closeWith's flag store and
// its error store, which the spin path guards against (see next) and the
// existing, spin-off path does not, so comparing the error value across the
// off column would be a flaky test of old behaviour.
var errSpinTest = errors.New("scenario close error")

// pause lets the reader reach its wait before the producer acts.
func pause() { time.Sleep(3 * time.Millisecond) }

func spinScenarios() []spinScenario {
	return []spinScenario{
		{
			name: "buffered chunks then close, all before next",
			run: func(r *chanReader) {
				r.Append([]byte("one"))
				r.Append([]byte("two"))
				r.Append([]byte("three"))
				r.closeWith(nil)
			},
			want: []string{"one", "two", "three", "ERR:EOF"},
		},
		{
			name: "buffered chunks then EOF close",
			run: func(r *chanReader) {
				r.Append([]byte("a"))
				r.closeWith(nil)
			},
			want: []string{"a", "ERR:EOF"},
		},
		{
			name: "chunks and close land while the reader waits",
			run: func(r *chanReader) {
				pause()
				r.Append([]byte("p"))
				r.Append([]byte("q"))
				r.closeWith(nil)
			},
			want: []string{"p", "q", "ERR:EOF"},
		},
		{
			name: "close only, while the reader waits",
			run: func(r *chanReader) {
				pause()
				r.closeWith(nil)
			},
			want: []string{"ERR:EOF"},
		},
		{
			name: "spill: channel overflows, then close",
			run: func(r *chanReader) {
				for _, c := range []string{"1", "2", "3", "4", "5", "6", "7"} {
					r.Append([]byte(c)) // capacity 4: 5, 6, 7 spill
				}
				r.closeWith(nil)
			},
			want: []string{"1", "2", "3", "4", "5", "6", "7", "ERR:EOF"},
		},
		{
			name: "spill appended while the reader waits",
			run: func(r *chanReader) {
				pause()
				for _, c := range []string{"a", "b", "c", "d", "e", "f"} {
					r.Append([]byte(c))
				}
				r.closeWith(nil)
			},
			want: []string{"a", "b", "c", "d", "e", "f", "ERR:EOF"},
		},
	}
}

func runSpinScenario(t *testing.T, sc spinScenario, spin time.Duration, warm bool) []string {
	t.Helper()
	setSpin(t, spin)
	r := newChanReader(4, 0, 0)
	if warm {
		hot(r)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc.run(r)
	}()
	var got []string
	for {
		chunk, err := r.next()
		if err != nil {
			got = append(got, "ERR:"+err.Error())
			break
		}
		got = append(got, string(chunk))
		r.refillFromSpill() // what Read does after each dequeue
	}
	wg.Wait()
	return got
}

// The ordering and close rules are the same with the spin off and on.
func TestChanReaderSpinOrderingMatchesOff(t *testing.T) {
	for _, sc := range spinScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			off := runSpinScenario(t, sc, 0, false)
			if !reflect.DeepEqual(off, sc.want) {
				t.Fatalf("spin off: got %q, want %q", off, sc.want)
			}
			for _, warm := range []bool{false, true} {
				on := runSpinScenario(t, sc, 50*time.Millisecond, warm)
				if !reflect.DeepEqual(on, off) {
					t.Errorf("spin on (warm=%v): got %q, off gave %q", warm, on, off)
				}
			}
		})
	}
}

// With one P the spinning reader must give the processor up before the
// producer runs. The producer then appends two chunks and closes while the
// reader is off the processor, so the reader can come back to find the close
// flag set with chunks behind it. Both must be delivered before the close
// error. This is the interleaving the poll-then-flag order in spinPoll, and
// the loop going round again after it, exist for.
func TestChanReaderSpinCloseAfterChunksOneP(t *testing.T) {
	old := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(old)
	setSpin(t, 5*time.Second)

	for i := 0; i < 50; i++ {
		r := hot(newChanReader(8, 0, 0))
		go func() {
			r.Append([]byte("x"))
			r.Append([]byte("y"))
			r.closeWith(errSpinTest)
		}()
		var got []string
		for {
			chunk, err := r.next()
			if err != nil {
				if !errors.Is(err, errSpinTest) {
					t.Fatalf("iteration %d: close error = %v, want errSpinTest", i, err)
				}
				got = append(got, "ERR")
				break
			}
			got = append(got, string(chunk))
		}
		if !reflect.DeepEqual(got, []string{"x", "y", "ERR"}) {
			t.Fatalf("iteration %d: got %q", i, got)
		}
	}
}

// busyWait spins for d. time.Sleep is far too coarse for the gaps used by the
// flood test, which are a few microseconds.
func busyWait(d time.Duration) {
	for t := time.Now(); time.Since(t) < d; {
	}
}

// floodSpin runs one producer calling Append and one reader in Read, total
// chunks long, and checks every chunk arrives once, in order. The producer
// honours the pause callback as the engine does. It sends small bursts with a
// short gap (well under the spin bound) between them, so the reader runs dry
// again and again and the spin is entered over and over, and every so often
// it leaves a gap longer than the bound, so the timeout, park and wake path
// runs as well. It returns the number of spins the reader entered.
func floodSpin(t *testing.T, spin time.Duration, total int) (spins uint64) {
	t.Helper()
	setSpin(t, spin)
	r := hot(newChanReader(256, 0, 0))
	var paused atomic.Bool
	r.SetPauser(func() { paused.Store(true) }, func() { paused.Store(false) })

	longGap := 300 * time.Microsecond
	if spin > 0 {
		longGap = 2*spin + 100*time.Microsecond
	}
	prodDone := make(chan struct{})
	go func() {
		defer close(prodDone)
		for i := 0; i < total; i++ {
			for paused.Load() {
				runtime.Gosched()
			}
			chunk := make([]byte, 8)
			binary.BigEndian.PutUint64(chunk, uint64(i))
			if !r.Append(chunk) {
				t.Errorf("Append(%d) rejected", i)
				return
			}
			switch {
			case i%1500 == 1499:
				time.Sleep(longGap)
			case i%(1+i/3%4) == 0:
				busyWait(4 * time.Microsecond)
			}
		}
		r.closeWith(nil)
	}()

	buf := make([]byte, 8)
	for want := 0; ; want++ {
		n, err := io.ReadFull(r, buf)
		if err != nil {
			if want != total || n != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("after %d of %d chunks: n=%d err=%v", want, total, n, err)
			}
			break
		}
		if got := binary.BigEndian.Uint64(buf); got != uint64(want) {
			t.Fatalf("chunk %d arrived as %d: stream reordered or lost", want, got)
		}
	}
	<-prodDone
	if r.Dropped() != 0 {
		t.Fatalf("dropped %d chunks", r.Dropped())
	}
	return r.spinEntered
}

func TestChanReaderSpinFloodOrdering(t *testing.T) {
	total := 200000
	if testing.Short() {
		total = 20000
	}
	t.Run("off", func(t *testing.T) {
		if s := floodSpin(t, 0, total); s != 0 {
			t.Fatalf("spin off but spinEntered=%d", s)
		}
	})
	for _, bound := range []time.Duration{50 * time.Microsecond, 200 * time.Microsecond} {
		t.Run("on-"+bound.String(), func(t *testing.T) {
			spins := floodSpin(t, bound, total)
			t.Logf("spins entered: %d", spins)
			// Guard against the test quietly becoming a spin-off test: the
			// reader must have gone through the spin many times.
			if floor := uint64(total / 100); spins < floor {
				t.Fatalf("spins entered = %d, want at least %d: the flood did not exercise the spin", spins, floor)
			}
		})
	}
}

// BenchmarkChanReaderPingPong measures the wake-up latency of the hand-off.
// Each iteration appends one chunk to a, which an echo goroutine reads in
// next and appends to c, and the benchmark goroutine reads from c in next,
// as an echo connection does. Each side parks on its channel when its spin is
// off or has run out. Compare ns/op across the bounds.
//
// Two shapes. "go" is plain goroutines: the runtime hands a woken goroutine to
// the waker's own processor, so the park/wake round trip is a same-core switch
// and costs about as little as a hand-off can; a spin cannot beat that and
// only adds cross-core traffic. "thread" locks the benchmark goroutine to its
// OS thread, as an engine event loop is, so waking it (and its waking the
// other side) crosses threads the way the engine's Append does. Neither is the
// engine: the numbers are indicative, and a laptop's.
func BenchmarkChanReaderPingPong(b *testing.B) {
	for _, shape := range []string{"go", "thread"} {
		for _, bc := range []struct {
			name string
			spin time.Duration
		}{
			{"off", 0},
			{"spin-20us", 20 * time.Microsecond},
			{"spin-50us", 50 * time.Microsecond},
			{"spin-200us", 200 * time.Microsecond},
		} {
			b.Run(shape+"/"+bc.name, func(b *testing.B) {
				setSpin(b, bc.spin)
				if shape == "thread" {
					runtime.LockOSThread()
					defer runtime.UnlockOSThread()
				}
				a := newChanReader(8, 0, 0)
				c := newChanReader(8, 0, 0)
				chunk := []byte("ping")
				done := make(chan struct{})
				go func() {
					defer close(done)
					for {
						got, err := a.next()
						if err != nil {
							return
						}
						c.Append(got)
					}
				}()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					a.Append(chunk)
					if _, err := c.next(); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()
				a.closeWith(nil)
				<-done
			})
		}
	}
}
