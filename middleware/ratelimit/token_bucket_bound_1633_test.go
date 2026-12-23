package ratelimit

import (
	"context"
	"testing"
	"time"
)

// TestTokenBucketBurstOneSpacing: at Burst 1, consecutive admissions of the
// default token bucket are at least 1/RPS apart (5 ms at 200/s). Dense demand
// (one request every 10 us) for 2 s; the slack is 1 us for float rounding.
func TestTokenBucketBurstOneSpacing(t *testing.T) {
	const rps = 200.0
	lim := newShardedLimiter(context.Background(), 1, rps, 1, time.Hour)
	start := int64(1_700_000_000_000_000_000)
	var prev int64 = -1
	count := 0
	minGap := int64(1 << 62)
	for now := start; now < start+int64(2*time.Second); now += int64(10 * time.Microsecond) {
		if ok, _, _, _ := lim.allow("spacing", now); ok {
			if prev >= 0 && now-prev < minGap {
				minGap = now - prev
			}
			prev = now
			count++
		}
	}
	want := int64(float64(time.Second) / rps)
	t.Logf("burst 1: admitted %d, smallest gap %v (1/RPS = %v)", count, time.Duration(minGap), time.Duration(want))
	if minGap < want-int64(time.Microsecond) {
		t.Fatalf("smallest gap %v, below 1/RPS = %v", time.Duration(minGap), time.Duration(want))
	}
}

// TestTokenBucketIntervalBound: the default token bucket at Burst B admits at
// most B + RPS*t in any interval of length t. Dense demand for 2 s at Burst
// 20; checked for intervals of 0.1 s and 0.5 s, with a slack of 1.
func TestTokenBucketIntervalBound(t *testing.T) {
	const (
		rps   = 200.0
		burst = 20
	)
	lim := newShardedLimiter(context.Background(), 1, rps, burst, time.Hour)
	start := int64(1_700_000_000_000_000_000)
	var adm []int64
	for now := start; now < start+int64(2*time.Second); now += int64(10 * time.Microsecond) {
		if ok, _, _, _ := lim.allow("interval", now); ok {
			adm = append(adm, now)
		}
	}
	for _, iv := range []time.Duration{100 * time.Millisecond, 500 * time.Millisecond} {
		w := int64(iv)
		most := 0
		lo := 0
		for i, t0 := range adm {
			for adm[lo] <= t0-w {
				lo++
			}
			if n := i - lo + 1; n > most {
				most = n
			}
		}
		bound := burst + rps*iv.Seconds()
		t.Logf("interval %v: most admitted %d, bound B + RPS*t = %.0f", iv, most, bound)
		if float64(most) > bound+1 {
			t.Errorf("interval %v: %d admitted, above B + RPS*t = %.0f", iv, most, bound)
		}
	}
}
