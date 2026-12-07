package engine

import (
	"testing"
	"unsafe"
)

const (
	shortYield = WSYieldBound     // the longest yield that counts as short
	longYield  = WSYieldBound + 1 // the shortest that counts as long
)

// The zero value yields, and short yields never start a back-off.
func TestWSYieldBackoffZeroValueYields(t *testing.T) {
	var b WSYieldBackoff
	for i := range 1000 {
		if b.Skip() {
			t.Fatalf("ask %d skipped with no long yield before it", i)
		}
		b.Took(int64(i % (shortYield + 1)))
	}
	if b.Engaged() || b.Pending() != 0 {
		t.Fatalf("short yields left the back-off on: engaged=%v pending=%d", b.Engaged(), b.Pending())
	}
}

// runOfSkips counts the asks skipped before the next one that yields.
func runOfSkips(b *WSYieldBackoff) int {
	n := 0
	for b.Skip() {
		n++
		if n > 1<<20 {
			panic("the back-off never ends")
		}
	}
	return n
}

// Each long yield in a row doubles the run of skipped asks after it, from 1 up
// to WSYieldCap, and stays at the cap; the bound itself is short.
func TestWSYieldBackoffDoublesToTheCap(t *testing.T) {
	var b WSYieldBackoff
	want := 1
	for i := range 20 {
		b.Took(longYield)
		if !b.Engaged() {
			t.Fatalf("long yield %d: back-off not engaged", i)
		}
		if got := runOfSkips(&b); got != want {
			t.Fatalf("long yield %d in a row: %d asks skipped, want %d", i+1, got, want)
		}
		want = min(2*want, WSYieldCap)
	}
	if want != WSYieldCap {
		t.Fatalf("20 long yields did not reach the cap: %d", want)
	}
}

// One short yield ends the back-off at once, wherever it was: the next ask
// yields, and the next long yield starts again from a run of 1.
func TestWSYieldBackoffShortYieldReleases(t *testing.T) {
	for _, longs := range []int{1, 2, 5, 9, 30} {
		var b WSYieldBackoff
		for range longs {
			b.Took(longYield)
			runOfSkips(&b)
		}
		b.Took(shortYield)
		if b.Engaged() || b.Pending() != 0 {
			t.Fatalf("after %d long yields, a short one left engaged=%v pending=%d", longs, b.Engaged(), b.Pending())
		}
		if b.Skip() {
			t.Fatalf("after %d long yields and a short one, the next ask skipped", longs)
		}
		b.Took(longYield)
		if got := runOfSkips(&b); got != 1 {
			t.Fatalf("a long yield after a release skipped %d asks, want 1 (the run starts again)", got)
		}
	}
}

// A clock read that goes backwards (a negative duration) counts as short.
func TestWSYieldBackoffNegativeIsShort(t *testing.T) {
	var b WSYieldBackoff
	b.Took(longYield)
	runOfSkips(&b)
	b.Took(-5)
	if b.Engaged() {
		t.Fatal("a negative duration kept the back-off on")
	}
}

// A run of yields that take long, then short, as a loop under a run queue
// that grows and drains sees them: every ask is accounted for, and the yields
// made while the queue was long are few against the asks.
func TestWSYieldBackoffEngagesAndReleasesOverAScript(t *testing.T) {
	var b WSYieldBackoff
	asks, yields := 0, 0
	// Long queue: every yield is long, 2000 asks.
	for range 2000 {
		asks++
		if b.Skip() {
			continue
		}
		yields++
		b.Took(10 * WSYieldBound)
	}
	// 1, 2, 4, ..., WSYieldCap: one yield per run, then one per WSYieldCap+1
	// asks. Count the yields the runs allow in 2000 asks.
	want, left, run := 0, 2000, 1
	for left > 0 {
		want++
		left -= 1 + run
		run = min(2*run, WSYieldCap)
	}
	if yields != want {
		t.Fatalf("under a long queue %d of %d asks yielded, want %d", yields, asks, want)
	}
	// The queue drains: the next yield that is made is short, and from then on
	// every ask yields.
	released := -1
	for i := range 2*WSYieldCap + 2 {
		if b.Skip() {
			continue
		}
		b.Took(WSYieldBound / 10)
		if released < 0 {
			released = i
		}
	}
	if released < 0 || released > WSYieldCap {
		t.Fatalf("released after %d asks, want at most %d (one run at the cap)", released, WSYieldCap)
	}
	for i := range 100 {
		if b.Skip() {
			t.Fatalf("ask %d after the release skipped", i)
		}
		b.Took(WSYieldBound / 10)
	}
}

// The record fits in the four bytes of padding the loops keep beside their
// wsPending flag (the layout tests of epoll and iouring check where it sits).
func TestWSYieldBackoffSize(t *testing.T) {
	var b WSYieldBackoff
	if s, a := unsafe.Sizeof(b), unsafe.Alignof(b); s != 4 || a != 2 {
		t.Fatalf("WSYieldBackoff is %d bytes aligned to %d, want 4 aligned to 2", s, a)
	}
	if WSYieldCap*2 > 1<<16-1 {
		t.Fatal("the cap doubled must fit the uint16 counters")
	}
}

func BenchmarkWSYieldBackoff(b *testing.B) {
	b.Run("short", func(b *testing.B) {
		var bo WSYieldBackoff
		for range b.N {
			if !bo.Skip() {
				bo.Took(shortYield)
			}
		}
	})
	b.Run("long", func(b *testing.B) {
		var bo WSYieldBackoff
		for range b.N {
			if !bo.Skip() {
				bo.Took(longYield)
			}
		}
	})
}
