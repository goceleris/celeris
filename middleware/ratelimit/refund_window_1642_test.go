package ratelimit

import (
	"context"
	"math/rand"
	"sync"
	"testing"
	"time"
)

// Refunds from SkipSuccessfulRequests go to the window that counted the
// request, so kept requests keep the limit per fixed window and the two-times
// bound holds with the skip option set.

// TestSlidingWindowLoginShapeKeepsLimit: SkipSuccessfulRequests on a login
// route. Dense demand at 300/s, limit 3 (window 10 ms). Every third admitted
// request is a success, refunded 6 ms after it was admitted (after the window
// may have moved on); the others are failures, which are kept. Failures are
// kept requests: per fixed window they must not exceed the limit, and in any
// window-long interval they must not exceed twice the limit.
func TestSlidingWindowLoginShapeKeepsLimit(t *testing.T) {
	const (
		limit = 3
		rps   = 300.0
		slow  = 6 * time.Millisecond
		step  = int64(10 * time.Microsecond)
		start = int64(1_700_000_000_000_000_000)
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := newSlidingWindowLimiter(ctx, 1, rps, limit, time.Hour)
	W := l.windowNano
	type refund struct {
		due   int64
		token int64
	}
	var queue []refund
	var kept []int64
	i := 0
	for now := start; now < start+20*W; now += step {
		for len(queue) > 0 && queue[0].due <= now {
			l.undo("login", queue[0].token)
			queue = queue[1:]
		}
		ok, _, _, token := l.allow("login", now)
		if !ok {
			continue
		}
		i++
		if i%3 == 1 {
			queue = append(queue, refund{due: now + int64(slow), token: token})
		} else {
			kept = append(kept, now)
		}
	}
	perWindow := map[int64]int{}
	for _, t0 := range kept {
		perWindow[(t0-start)/W]++
	}
	maxFixed := 0
	for _, n := range perWindow {
		if n > maxFixed {
			maxFixed = n
		}
	}
	maxSliding := 0
	lo := 0
	for j, t0 := range kept {
		for kept[lo] <= t0-W {
			lo++
		}
		if n := j - lo + 1; n > maxSliding {
			maxSliding = n
		}
	}
	t.Logf("login shape: kept %d, most kept per fixed window %d (limit %d), most in one window-long interval %d (2 x limit = %d)",
		len(kept), maxFixed, limit, maxSliding, 2*limit)
	if maxFixed > limit {
		t.Fatalf("kept requests per fixed window reached %d, above the limit %d", maxFixed, limit)
	}
	if maxSliding > 2*limit {
		t.Fatalf("kept requests in one window-long interval reached %d, above 2 x limit = %d", maxSliding, 2*limit)
	}
}

// TestSlidingWindowRefundOlderThanPreviousIsDropped: limit 1 at 1 request/s.
// A is counted in window 0; at window 2 (no request in window 1) B is
// admitted. A's refund lands now: window 0 is neither current nor previous,
// so it is dropped and C, one millisecond later, is refused.
func TestSlidingWindowRefundOlderThanPreviousIsDropped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := newSlidingWindowLimiter(ctx, 1, 1, 1, time.Hour)
	W := l.windowNano
	t0 := int64(1_700_000_000_000_000_000)
	ms := int64(time.Millisecond)
	a, _, _, tokA := l.allow("old", t0)
	b, _, _, _ := l.allow("old", t0+2*W+ms)
	l.undo("old", tokA)
	c, _, _, _ := l.allow("old", t0+2*W+2*ms)
	t.Logf("A=%v B=%v C=%v after the refund of A in window 0 at window 2", a, b, c)
	if !a || !b {
		t.Fatalf("setup: A=%v B=%v, want both admitted", a, b)
	}
	if c {
		t.Fatal("C was admitted: the refund of A (window 0, two windows old) was applied to window 2")
	}
}

// TestSlidingWindowConcurrentRefundsKeepLimit: 16 goroutines on one key with
// the real clock, a window of 2 ms and limit 4. Half of the admitted requests
// are refunded after up to 3 ms, so refunds land across window boundaries
// while other goroutines advance the bucket. Kept requests are grouped by the
// window token allow returned; no window may hold more than the limit. Run
// under -race: reading the token after the shard lock is released is a data
// race, and it names the wrong window.
func TestSlidingWindowConcurrentRefundsKeepLimit(t *testing.T) {
	const limit = 4
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := newSlidingWindowLimiter(ctx, 4, 2000, limit, time.Hour)
	var mu sync.Mutex
	kept := map[int64]int{}
	var wg sync.WaitGroup
	stop := time.Now().Add(300 * time.Millisecond)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g)))
			for time.Now().Before(stop) {
				ok, _, _, tok := l.allow("c", time.Now().UnixNano())
				if !ok {
					time.Sleep(50 * time.Microsecond)
					continue
				}
				time.Sleep(time.Duration(rng.Intn(3000)) * time.Microsecond)
				if rng.Intn(2) == 0 {
					l.undo("c", tok)
				} else {
					mu.Lock()
					kept[tok]++
					mu.Unlock()
				}
			}
		}(g)
	}
	wg.Wait()
	most := 0
	for _, n := range kept {
		if n > most {
			most = n
		}
	}
	t.Logf("concurrent: %d windows with kept requests, most kept in one window %d (limit %d)", len(kept), most, limit)
	if most > limit {
		t.Fatalf("kept in one window %d, above the limit %d", most, limit)
	}
}
