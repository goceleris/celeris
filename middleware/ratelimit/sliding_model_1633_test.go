package ratelimit

import (
	"context"
	"testing"
	"time"
)

// Steady demand on the sliding-window limiter: one request every 10 us of a
// synthetic clock for d, one key, RPS 200. The model is the configured rate
// over the window: rate x d admitted, within a stated slack of 2 requests.
// Under steady demand, no interval of one window length holds more than limit
// admitted requests; the check below covers steady demand from the first
// request only (the boundary burst is covered by sliding_burst_1633_test.go).
func TestSlidingWindowSteadyDemandModel(t *testing.T) {
	const (
		rps   = 200.0
		d     = 2 * time.Second
		step  = int64(10 * time.Microsecond)
		start = int64(1_700_000_000_000_000_000)
	)
	for _, limit := range []int{1, 2, 20} {
		ctx, cancel := context.WithCancel(context.Background())
		l := newSlidingWindowLimiter(ctx, 1, rps, limit, time.Hour)
		var admitted []int64
		end := start + int64(d)
		for now := start; now < end; now += step {
			if ok, _, _, _ := l.allow("steady", now); ok {
				admitted = append(admitted, now)
			}
		}
		cancel()

		// Under steady demand: for each admitted request, the admitted requests
		// in (t-W, t] number at most limit.
		w := l.windowNano
		lo := 0
		for i, t0 := range admitted {
			for admitted[lo] <= t0-w {
				lo++
			}
			if n := i - lo + 1; n > limit {
				t.Fatalf("limit %d: %d admitted in one sliding window ending at +%dus (max %d)",
					limit, n, (t0-start)/1000, limit)
			}
		}

		model := rps * d.Seconds()
		const slack = 2
		got := len(admitted)
		t.Logf("limit %2d: admitted %d, model %.0f, slack %d", limit, got, model, slack)
		if float64(got) < model-slack {
			t.Errorf("limit %d: admitted %d, below the model %.0f by more than %d (the window refuses before its limit)",
				limit, got, model, slack)
		}
		if float64(got) > model+slack {
			t.Errorf("limit %d: admitted %d, above the model %.0f by more than %d", limit, got, model, slack)
		}
	}
}
