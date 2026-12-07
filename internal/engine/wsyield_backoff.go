package engine

// The bound of the WebSocket yield.
//
// The yield (wsyield.go) puts the loop goroutine on the global run queue. When
// few goroutines are runnable it is back at once and the woken reader has had
// a processor at once. When many are runnable the loop waits behind them: a
// server with 512 churning goroutine pairs beside its echo (16 processors)
// delivered a few hundred messages a second, and the yield made that two to
// three times worse, while at 64 to 256 pairs it made the echo 1.2 to 30 times
// faster. The run queue's length is not visible to the loop, but the time its
// own yield took is: the loop reads the monotonic clock before and after
// runtime.Gosched, and a yield that took longer than WSYieldBound says the
// loop waited behind a long run queue.
//
// The bound is one forced-preemption slice of the Go scheduler (10 ms): a
// yield that took longer waited behind goroutines that ran whole slices. A
// yield with a short run queue takes microseconds (under 0.25 ms at the 99.9th
// percentile and 1.1 ms at most, measured in a virtual machine); in the
// measurements where the yield won, each echo, one yield included, took about
// 3 to 12 ms; where it lost, about 500 ms.
//
// After a long yield the loop skips the yields of the next batches that ask
// for one (WSYieldBackoff): 1 after the first long yield, then 2, 4, and so on
// up to WSYieldCap, and then yields once again to look. A yield within the
// bound ends the back-off: the next batch that asks yields. Counting batches,
// not time, scales the look-again interval with the loop's own pace: a starved
// loop runs few batches a second and looks again rarely, a loop whose queue has
// drained runs its skipped batches quickly and is back to yielding soon.

// WSYieldBound is the longest yield, in nanoseconds on the monotonic clock,
// that ends the back-off. A longer one starts or doubles it.
const WSYieldBound = 10_000_000

// WSYieldCap is the longest run of skipped yields.
const WSYieldCap = 1024

// WSYieldBackoff is a loop's record of its last yields: how many of the next
// batches that ask for a yield skip it, and how long the next run of skips is
// when a yield is long again. The zero value yields. Four bytes, so that it
// fits in the padding beside the loop's wsPending flag. Loop thread only.
type WSYieldBackoff struct {
	skip uint16 // batches that ask and still skip the yield
	next uint16 // length of the current run of skips: 0 after a short yield, else 1, 2, 4, up to WSYieldCap
}

// Skip reports whether the batch that asked for a yield skips it, and counts
// the skip.
func (b *WSYieldBackoff) Skip() bool {
	if b.skip == 0 {
		return false
	}
	b.skip--
	return true
}

// Took records how long the yield just made took, in nanoseconds: within
// WSYieldBound it ends the back-off; longer, it doubles the run of skips (the
// first long yield skips one), up to WSYieldCap.
func (b *WSYieldBackoff) Took(d int64) {
	if d <= WSYieldBound {
		b.next = 0
		return
	}
	n := min(max(2*b.next, 1), WSYieldCap)
	b.next, b.skip = n, n
}

// Engaged reports whether the back-off is on: the last yield was long. For
// tests and diagnostics.
func (b *WSYieldBackoff) Engaged() bool { return b.next != 0 }

// Pending is the number of batches that ask and will still skip the yield.
// For tests and diagnostics.
func (b *WSYieldBackoff) Pending() int { return int(b.skip) }
