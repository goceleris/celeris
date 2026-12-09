package ratelimit

import (
	"context"
	"testing"
	"time"
)

// The bounds in the Config.RPS and Config.SlidingWindow godocs hold only when
// neither SkipFailedRequests nor SkipSuccessfulRequests is set. With either
// set, a refund gives capacity back that later requests can use, and no bound
// holds. The tests below refund every request at once, which admits far more
// than the no-refund bound, and show that a refund still takes effect; the
// late-refund test shows kept requests exceed the bound.

// refundDense: one request every 10 us for 100 ms, each admitted request
// refunded at once. Returns how many were admitted.
func refundDense(allow func(now int64) bool, undo func()) int {
	start := int64(1_700_000_000_000_000_000)
	n := 0
	for now := start; now < start+int64(100*time.Millisecond); now += int64(10 * time.Microsecond) {
		if allow(now) {
			n++
			undo()
		}
	}
	return n
}

// TestRefundsBreakTheTokenBucketBound: burst 20 at 200/s over 100 ms admits
// at most 20 + 200*0.1 = 40 without refunds; with every request refunded the
// bucket is never empty and admits far more.
func TestRefundsBreakTheTokenBucketBound(t *testing.T) {
	const bound = 20 + 200*0.1
	lim := newShardedLimiter(context.Background(), 1, 200, 20, time.Hour)
	got := refundDense(func(now int64) bool {
		ok, _, _ := lim.allow("refund", now)
		return ok
	}, func() { lim.undo("refund") })
	t.Logf("token bucket with every request refunded: admitted %d in 100 ms (bound without refunds %.0f)", got, bound)
	if float64(got) <= bound+1 {
		t.Fatalf("admitted %d with refunds, not above the no-refund bound %.0f: the godoc exclusion would be unnecessary", got, bound)
	}
}

// TestRefundsBreakTheSlidingWindowBound: limit 20 at 200/s, a 100 ms window
// interval admits at most 2 x 20 = 40 without refunds; with every request
// refunded the count in the window is never full and admits far more.
func TestRefundsBreakTheSlidingWindowBound(t *testing.T) {
	const bound = 2 * 20
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lim := newSlidingWindowLimiter(ctx, 1, 200, 20, time.Hour)
	got := refundDense(func(now int64) bool {
		ok, _, _ := lim.allow("refund", now)
		return ok
	}, func() { lim.undo("refund") })
	t.Logf("sliding window with every request refunded: admitted %d in 100 ms (bound without refunds %d)", got, bound)
	if got <= bound+1 {
		t.Fatalf("admitted %d with refunds, not above the no-refund bound %d: the godoc exclusion would be unnecessary", got, bound)
	}
}

// TestSlidingWindowLateRefundExceedsBound: limit 1 at 1 request/s, no
// concurrency. A is kept-admitted at t0 and refunded late, after C was
// admitted. B and C are admitted in the next two windows and D is admitted
// 1 ms after C: the refund of A took the capacity from C's window, so the
// kept requests B, C and D lie within 3 ms, above the no-refund bound of
// 2 x limit = 2 for a window-long interval.
func TestSlidingWindowLateRefundExceedsBound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lim := newSlidingWindowLimiter(ctx, 1, 1, 1, time.Hour)
	W := lim.windowNano
	t0 := int64(1_700_000_000_000_000_000)
	ms := int64(time.Millisecond)
	a, _, _ := lim.allow("late", t0)
	b, _, _ := lim.allow("late", t0+2*W-ms)
	c, _, _ := lim.allow("late", t0+2*W+ms)
	lim.undo("late") // A's refund lands after C was admitted
	d, _, _ := lim.allow("late", t0+2*W+2*ms)
	kept := 0
	for _, ok := range []bool{b, c, d} {
		if ok {
			kept++
		}
	}
	t.Logf("A=%v B=%v C=%v D=%v: kept requests within 3 ms: %d (no-refund bound 2 x limit = 2)", a, b, c, d, kept)
	if !a {
		t.Fatal("A was not admitted, so the refund could not be applied")
	}
	if kept <= 2 {
		t.Fatalf("kept requests within 3 ms = %d, not above the no-refund bound 2", kept)
	}
}
