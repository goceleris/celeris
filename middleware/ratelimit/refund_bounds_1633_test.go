package ratelimit

import (
	"context"
	"testing"
	"time"
)

// The bounds in the Config.RPS and Config.SlidingWindow godocs exclude
// requests refunded by SkipFailedRequests or SkipSuccessfulRequests, because
// a refund (undo) gives capacity back. These tests show the bound does not
// hold when every admitted request is refunded, which is why the godocs say
// the exclusion.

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
