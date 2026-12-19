package ratelimit

import (
	"context"
	"sort"
	"testing"
	"time"
)

// slidingMaxima returns the most admitted requests in any fixed window of
// length W (by window index from start) and in any interval (t-W, t].
func slidingMaxima(adm []int64, start, W int64) (maxFixed, maxSliding int) {
	perWindow := map[int64]int{}
	for _, t := range adm {
		perWindow[(t-start)/W]++
	}
	for _, n := range perWindow {
		if n > maxFixed {
			maxFixed = n
		}
	}
	lo := 0
	for i, t := range adm {
		for adm[lo] <= t-W {
			lo++
		}
		if n := i - lo + 1; n > maxSliding {
			maxSliding = n
		}
	}
	return maxFixed, maxSliding
}

// boundaryStream: dense demand (one request every 10 us) over windows
// windows, plus at the given fraction of every window a burst of 3 x limit
// requests 1 ns apart. Sorted.
func boundaryStream(start, W int64, limit, windows int, frac float64) []int64 {
	var ts []int64
	end := start + int64(windows)*W
	for now := start; now < end; now += int64(10 * time.Microsecond) {
		ts = append(ts, now)
	}
	for k := 0; k < windows; k++ {
		base := start + int64(k)*W + int64(frac*float64(W))
		for j := 0; j < 3*limit; j++ {
			ts = append(ts, base+int64(j))
		}
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
	return ts
}

// TestSlidingWindowBoundaryBurstBound, at limits 1, 2, 10 and 100:
//   - the constructed stream reaches twice the limit in one window-long
//     interval: one admitted request ends window -1, then a burst of 3 x limit
//     at 99.9 % of window 0 admits limit of them, and dense demand through
//     window 1 admits limit more, all within one window length;
//   - over boundary bursts at 50 %, 90 % and 99.9 % of every window, no fixed
//     window admits more than limit, and no window-long interval admits more
//     than twice the limit.
func TestSlidingWindowBoundaryBurstBound(t *testing.T) {
	const rps = 200.0
	start := int64(1_700_000_000_000_000_000)
	for _, limit := range []int{1, 2, 10, 100} {
		ctx, cancel := context.WithCancel(context.Background())
		l := newSlidingWindowLimiter(ctx, 1, rps, limit, time.Hour)
		W := l.windowNano

		// Constructed case: one request in window -1, then the stream.
		constructed := []int64{start - W}
		for j := 0; j < 3*limit; j++ {
			constructed = append(constructed, start+W*999/1000+int64(j))
		}
		for now := start + W; now < start+4*W; now += int64(10 * time.Microsecond) {
			constructed = append(constructed, now)
		}
		sort.Slice(constructed, func(i, j int) bool { return constructed[i] < constructed[j] })
		var admC []int64
		for _, now := range constructed {
			if ok, _, _, _ := l.allow("constructed", now); ok {
				admC = append(admC, now)
			}
		}
		fC, sC := slidingMaxima(admC, start, W)
		t.Logf("limit %3d constructed: most per fixed window %d, most in one window-long interval %d (2 x limit = %d)",
			limit, fC, sC, 2*limit)
		if fC > limit {
			t.Errorf("limit %d: constructed: a fixed window admitted %d, above the limit", limit, fC)
		}
		if sC > 2*limit {
			t.Errorf("limit %d: constructed: %d in one window-long interval, above 2 x limit", limit, sC)
		}
		if sC != 2*limit {
			t.Errorf("limit %d: constructed stream reached %d in one window-long interval, not 2 x limit", limit, sC)
		}

		for _, frac := range []float64{0.5, 0.9, 0.999} {
			ctx2, cancel2 := context.WithCancel(context.Background())
			l2 := newSlidingWindowLimiter(ctx2, 1, rps, limit, time.Hour)
			var adm []int64
			for _, now := range boundaryStream(start, W, limit, 8, frac) {
				if ok, _, _, _ := l2.allow("boundary", now); ok {
					adm = append(adm, now)
				}
			}
			cancel2()
			f, s := slidingMaxima(adm, start, W)
			t.Logf("limit %3d bursts at %.1f%%: most per fixed window %d, most in one window-long interval %d",
				limit, frac*100, f, s)
			if f > limit {
				t.Errorf("limit %d, bursts at %.1f%%: a fixed window admitted %d, above the limit", limit, frac*100, f)
			}
			if s > 2*limit {
				t.Errorf("limit %d, bursts at %.1f%%: %d in one window-long interval, above 2 x limit", limit, frac*100, s)
			}
		}
		cancel()
	}
}
