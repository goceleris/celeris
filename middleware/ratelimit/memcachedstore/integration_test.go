//go:build integration

package memcachedstore

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	celmc "github.com/goceleris/celeris/driver/memcached"
)

func newLiveClient(t *testing.T) *celmc.Client {
	t.Helper()
	addr := os.Getenv("CELERIS_MEMCACHED_ADDR")
	if addr == "" {
		t.Skip("CELERIS_MEMCACHED_ADDR unset")
	}
	c, err := celmc.NewClient(addr)
	if err != nil {
		t.Fatalf("celmc.NewClient(%s): %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestRatelimitMemcachedLive_TokenBucket(t *testing.T) {
	c := newLiveClient(t)
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	s, err := New(c, Options{KeyPrefix: prefix, RPS: 1, Burst: 5})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for i := 0; i < 5; i++ {
		ok, _, _, err := s.Allow("user")
		if err != nil || !ok {
			t.Fatalf("Allow %d: ok=%v err=%v", i, ok, err)
		}
	}
	ok, _, _, _ := s.Allow("user")
	if ok {
		t.Fatal("Allow 6: expected rate-limited")
	}
}

func TestRatelimitMemcachedLive_ConcurrentRespectsBurst(t *testing.T) {
	c := newLiveClient(t)
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	s, err := New(c, Options{KeyPrefix: prefix, RPS: 1, Burst: 3})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var allowed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if ok, _, _, _ := s.Allow("live"); ok {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	got := allowed.Load()
	// Safety invariant: CAS-based rate limiting may over-throttle
	// under contention but MUST NEVER exceed the burst.
	if got > 3 {
		t.Fatalf("live concurrent: %d > burst 3 (safety violation) retries=%d", got, s.RetriesTotal())
	}
	if got == 0 {
		t.Fatalf("live concurrent: 0 winners (starvation) retries=%d", s.RetriesTotal())
	}
	t.Logf("winners=%d/10 (retries=%d)", got, s.RetriesTotal())
}

// TestRatelimitMemcachedLive_ConcurrentNoErrorUnderCAS runs Allow and Undo
// on one key against a real server. A CAS conflict is a retry, never an
// error: no call may fail, and exactly Burst calls may be allowed.
func TestRatelimitMemcachedLive_ConcurrentNoErrorUnderCAS(t *testing.T) {
	c := newLiveClient(t)
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	s, err := New(c, Options{KeyPrefix: prefix, RPS: 0.001, Burst: 5})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	const callers = 16
	var allowed, errs atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, _, _, err := s.Allow("contended")
			if err != nil {
				errs.Add(1)
				return
			}
			if ok {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if n := errs.Load(); n != 0 {
		t.Fatalf("live Allow: %d of %d calls returned an error (retries=%d)", n, callers, s.RetriesTotal())
	}
	if got := allowed.Load(); got != 5 {
		t.Fatalf("live Allow: allowed=%d, want exactly burst 5 (retries=%d)", got, s.RetriesTotal())
	}
	// Undo: return 3 tokens concurrently, then exactly 3 more may be spent.
	errs.Store(0)
	start = make(chan struct{})
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := s.Undo("contended"); err != nil {
				errs.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if n := errs.Load(); n != 0 {
		t.Fatalf("live Undo: %d of 3 calls returned an error (retries=%d)", n, s.RetriesTotal())
	}
	var spent int
	for i := 0; i < 5; i++ {
		if ok, _, _, err := s.Allow("contended"); err == nil && ok {
			spent++
		}
	}
	if spent != 3 {
		t.Fatalf("live after 3 Undo: %d spendable, want 3", spent)
	}
}

// TestRatelimitMemcachedLive_SustainedRateBounds: the sustained load at
// burst 20 against a real server, inside both bounds.
func TestRatelimitMemcachedLive_SustainedRateBounds(t *testing.T) {
	c := newLiveClient(t)
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	s, err := New(c, Options{KeyPrefix: prefix, RPS: sustainedRPS, Burst: 20})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, errs := runSustained(t, s, "sustained", sustainedCallers, sustainedWindow)
	lo, hi := sustainedBounds(20, sustainedRPS, sustainedWindow)
	t.Logf("live sustained burst 20: admitted %d, errors %d, window [%d, %d], retries=%d", got, errs, lo, hi, s.RetriesTotal())
	if got > hi {
		t.Fatalf("live sustained: admitted %d, upper bound %d (retries=%d)", got, hi, s.RetriesTotal())
	}
	if got < lo {
		t.Fatalf("live sustained: admitted %d, lower bound %d: refill lost (errors=%d)", got, lo, errs)
	}
}

// TestRatelimitMemcachedLive_SustainedBurstOneUpperBound: burst 1 against a
// real server, upper bound only.
func TestRatelimitMemcachedLive_SustainedBurstOneUpperBound(t *testing.T) {
	c := newLiveClient(t)
	prefix := fmt.Sprintf("rl-live-%d:", time.Now().UnixNano())
	s, err := New(c, Options{KeyPrefix: prefix, RPS: sustainedRPS, Burst: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, errs := runSustained(t, s, "sustained", sustainedCallers, sustainedWindow)
	_, hi := sustainedBounds(1, sustainedRPS, sustainedWindow)
	t.Logf("live sustained burst 1: admitted %d, errors %d, upper bound %d, retries=%d", got, errs, hi, s.RetriesTotal())
	if got > hi {
		t.Fatalf("live sustained burst 1: admitted %d, upper bound %d (retries=%d)", got, hi, s.RetriesTotal())
	}
}
