package ratelimit

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Sustained-load shape for the default in-memory limiter, the same as the
// redis and memcached stores: 16 callers on one key, burst 20, 200 tokens/s.
const (
	inmemCallers = 16
	inmemRPS     = 200.0
	inmemBurst   = 20
)

// inmemRun hammers one key from one goroutine per offset for d. Each caller
// reads its clock before allow, as the middleware does, plus its own offset.
func inmemRun(t *testing.T, lim *shardedLimiter, offsets []time.Duration, d time.Duration) int64 {
	t.Helper()
	var admitted atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(d)
	for _, off := range offsets {
		wg.Add(1)
		go func(off time.Duration) {
			defer wg.Done()
			for time.Now().Before(deadline) {
				now := time.Now().Add(off).UnixNano()
				if ok, _, _, _ := lim.allow("sustained", now); ok {
					admitted.Add(1)
				}
			}
		}(off)
	}
	wg.Wait()
	return admitted.Load()
}

// inmemBounds: ceiling = burst + d x RPS, taken from the window d. Upper:
// ceiling + extra + 2 (extra is the ahead-clock allowance, 0 for true
// clocks; the 2 covers integer rounding). Lower: ceiling - 1 - RPS x 0.05 s:
// one token may be left in the bucket at the end, and the last fresh
// committed timestamp may trail the window's end by up to 50 ms.
func inmemBounds(d time.Duration, extra time.Duration) (lo, hi int64) {
	ceiling := float64(inmemBurst) + d.Seconds()*inmemRPS
	return int64(ceiling - 1 - inmemRPS*0.05), int64(ceiling+extra.Seconds()*inmemRPS) + 2
}

// TestShardedSustainedRateBounds: all callers with true clocks, 2 s.
func TestShardedSustainedRateBounds(t *testing.T) {
	lim := newShardedLimiter(context.Background(), 1, inmemRPS, inmemBurst, time.Hour)
	offsets := make([]time.Duration, inmemCallers)
	got := inmemRun(t, lim, offsets, 2*time.Second)
	lo, hi := inmemBounds(2*time.Second, 0)
	t.Logf("in-memory sustained: admitted %d, window [%d, %d]", got, lo, hi)
	if got > hi {
		t.Fatalf("admitted %d, upper bound %d", got, hi)
	}
	if got < lo {
		t.Fatalf("admitted %d, lower bound %d", got, lo)
	}
}

// TestShardedSkewRows: 5 callers 300 ms behind, 5 ahead, 6 true, 3 s. A
// behind caller must not move the bucket back (no extra refill); the ahead
// callers may push admission up by their skew, which the upper bound allows.
func TestShardedSkewRows(t *testing.T) {
	lim := newShardedLimiter(context.Background(), 1, inmemRPS, inmemBurst, time.Hour)
	const skew = 300 * time.Millisecond
	var offsets []time.Duration
	for i := 0; i < 5; i++ {
		offsets = append(offsets, -skew)
	}
	for i := 0; i < 5; i++ {
		offsets = append(offsets, +skew)
	}
	for i := 0; i < 6; i++ {
		offsets = append(offsets, 0)
	}
	got := inmemRun(t, lim, offsets, 3*time.Second)
	lo, hi := inmemBounds(3*time.Second, skew)
	t.Logf("in-memory skew: admitted %d, window [%d, %d]", got, lo, hi)
	if got > hi {
		t.Fatalf("skew: admitted %d, upper bound %d", got, hi)
	}
	if got < lo {
		t.Fatalf("skew: admitted %d, lower bound %d", got, lo)
	}
}

// TestShardedLastFillNeverMovesBackward: a bucket whose lastFill is in the
// future must keep it after a request whose clock is behind.
func TestShardedLastFillNeverMovesBackward(t *testing.T) {
	lim := newShardedLimiter(context.Background(), 1, inmemRPS, inmemBurst, time.Hour)
	now := time.Now().UnixNano()
	lim.allow("lastfill", now) // creates the bucket at now
	future := now + int64(2*time.Second)
	sh := &lim.shards[0] // one shard: every key lands here
	sh.mu.Lock()
	sh.buckets["lastfill"].lastFill = future
	sh.mu.Unlock()
	lim.allow("lastfill", now)
	sh.mu.Lock()
	got := sh.buckets["lastfill"].lastFill
	sh.mu.Unlock()
	if got < future {
		t.Fatalf("lastFill moved backward: %d < %d", got, future)
	}
}
