//go:build integration

package redisstore

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/redis"
)

func newLiveClient(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("CELERIS_REDIS_ADDR")
	if addr == "" {
		t.Skip("CELERIS_REDIS_ADDR unset")
	}
	c, err := redis.NewClient(addr)
	if err != nil {
		t.Fatalf("redis.NewClient(%s): %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestRatelimitRedisLive_TokenBucket exercises the Lua EVALSHA path
// against a real Redis. The token bucket drains after Burst requests
// and recovers as Redis time advances.
func TestRatelimitRedisLive_TokenBucket(t *testing.T) {
	client := newLiveClient(t)
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	store, err := New(context.Background(), client, Options{
		KeyPrefix: prefix,
		RPS:       10,
		Burst:     5,
		TTL:       2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// First 5 must succeed.
	for i := 0; i < 5; i++ {
		ok, _, _, err := store.Allow("user-42")
		if err != nil {
			t.Fatalf("Allow %d: %v", i, err)
		}
		if !ok {
			t.Fatalf("Allow %d: expected true", i)
		}
	}
	// Sixth must fail.
	ok, _, _, err := store.Allow("user-42")
	if err != nil {
		t.Fatalf("Allow 5: %v", err)
	}
	if ok {
		t.Fatal("Allow 5: expected rate-limited (false)")
	}
}

func TestRatelimitRedisLive_Undo(t *testing.T) {
	client := newLiveClient(t)
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	store, err := New(context.Background(), client, Options{
		KeyPrefix: prefix,
		RPS:       10,
		Burst:     1,
		TTL:       2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	key := "undo-key"

	ok, _, _, err := store.Allow(key)
	if err != nil || !ok {
		t.Fatalf("first Allow: ok=%v err=%v", ok, err)
	}
	if err := store.Undo(key); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	ok, _, _, err = store.Allow(key)
	if err != nil || !ok {
		t.Fatalf("post-Undo Allow: ok=%v err=%v", ok, err)
	}
}

// Sustained-load shape for the redis store, the same as the memcached tests.
const (
	redisSustainedCallers = 16
	redisSustainedRPS     = 200.0
	redisSustainedWindow  = 2 * time.Second
)

// runRedisSustained hammers one key from callers goroutines for d and
// returns how many calls were allowed and how many returned an error.
func runRedisSustained(s *Store, key string, callers int, d time.Duration) (allowed, errs int64) {
	var a, e atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(d)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				ok, _, _, err := s.Allow(key)
				switch {
				case err != nil:
					e.Add(1)
				case ok:
					a.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	return a.Load(), e.Load()
}

// redisSustainedBounds: ceiling = burst + d x RPS, taken from the window d.
// Upper bound: ceiling + 2 (integer rounding). Lower bound:
// ceiling - 1 - RPS x 0.05 s. The slack: one token may be left in the bucket
// at the end (the 1), and the last fresh committed timestamp may trail the
// window's end by up to 50 ms (the RPS x 0.05 term).
func redisSustainedBounds(burst int, rps float64, d time.Duration) (lo, hi int64) {
	ceiling := float64(burst) + d.Seconds()*rps
	return int64(ceiling - 1 - rps*0.05), int64(ceiling) + 2
}

// TestRatelimitRedisLive_LastNeverMovesBackward seeds a bucket whose last is
// in the future and checks that one Allow does not write last back.
func TestRatelimitRedisLive_LastNeverMovesBackward(t *testing.T) {
	client := newLiveClient(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	s, err := New(ctx, client, Options{KeyPrefix: prefix, RPS: 1, Burst: 5})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	future := time.Now().Add(2 * time.Second).UnixNano()
	full := prefix + "lastback"
	if _, err := client.HSet(ctx, full, "tokens", "3", "last", strconv.FormatInt(future, 10)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, _, _, err := s.Allow("lastback"); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	raw, err := client.HGet(ctx, full, "last")
	if err != nil {
		t.Fatalf("HGet last: %v", err)
	}
	last, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("parse last %q: %v", raw, err)
	}
	if last < future {
		t.Fatalf("bucket last moved backward: %d < seeded %d", last, future)
	}
}

// TestRatelimitRedisLive_SustainedRateBounds: 16 callers on one key for 2 s
// at burst 20 must stay inside both bounds.
func TestRatelimitRedisLive_SustainedRateBounds(t *testing.T) {
	client := newLiveClient(t)
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	s, err := New(context.Background(), client, Options{KeyPrefix: prefix, RPS: redisSustainedRPS, Burst: 20})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, errs := runRedisSustained(s, "sustained", redisSustainedCallers, redisSustainedWindow)
	lo, hi := redisSustainedBounds(20, redisSustainedRPS, redisSustainedWindow)
	t.Logf("redis sustained burst 20: admitted %d, errors %d, window [%d, %d]", got, errs, lo, hi)
	if got > hi {
		t.Fatalf("redis sustained: admitted %d, upper bound %d", got, hi)
	}
	if got < lo {
		t.Fatalf("redis sustained: admitted %d, lower bound %d (errors=%d)", got, lo, errs)
	}
}

// TestRatelimitRedisLive_SustainedBurstOneUpperBound: burst 1, upper bound only.
func TestRatelimitRedisLive_SustainedBurstOneUpperBound(t *testing.T) {
	client := newLiveClient(t)
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	s, err := New(context.Background(), client, Options{KeyPrefix: prefix, RPS: redisSustainedRPS, Burst: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, errs := runRedisSustained(s, "sustained", redisSustainedCallers, redisSustainedWindow)
	_, hi := redisSustainedBounds(1, redisSustainedRPS, redisSustainedWindow)
	t.Logf("redis sustained burst 1: admitted %d, errors %d, upper bound %d", got, errs, hi)
	if got > hi {
		t.Fatalf("redis sustained burst 1: admitted %d, upper bound %d", got, hi)
	}
}

// TestRatelimitRedisLive_SkewThreeClients runs three application clocks on
// one key: one 300 ms behind, one 300 ms ahead, one true. The bucket's last
// is the latest committed time, so admission may exceed the true-time rate
// by at most the ahead skew, and a behind clock must not cost any refill.
func TestRatelimitRedisLive_SkewThreeClients(t *testing.T) {
	client := newLiveClient(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	const (
		burst  = 20
		rps    = redisSustainedRPS
		window = 3 * time.Second
		skew   = 300 * time.Millisecond
	)
	newStore := func(offset time.Duration) *Store {
		s, err := New(ctx, client, Options{KeyPrefix: prefix, RPS: rps, Burst: burst})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		s.clock = &clockSource{now: func() time.Time { return time.Now().Add(offset) }}
		return s
	}
	stores := []*Store{newStore(-skew), newStore(+skew), newStore(0)}
	var admitted atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(window)
	for _, s := range stores {
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func(s *Store) {
				defer wg.Done()
				for time.Now().Before(deadline) {
					if ok, _, _, err := s.Allow("skew"); err == nil && ok {
						admitted.Add(1)
					}
				}
			}(s)
		}
	}
	wg.Wait()
	got := admitted.Load()
	ceiling := float64(burst) + window.Seconds()*rps
	lo := int64(ceiling - 1 - rps*0.05)
	hi := int64(ceiling+skew.Seconds()*rps) + 2
	t.Logf("skew: admitted %d, window [%d, %d]", got, lo, hi)
	if got > hi {
		t.Fatalf("skew: admitted %d, upper bound %d (a behind or ahead clock moved last back or forward)", got, hi)
	}
	if got < lo {
		t.Fatalf("skew: admitted %d, lower bound %d: a behind clock cost refill", got, lo)
	}
}
