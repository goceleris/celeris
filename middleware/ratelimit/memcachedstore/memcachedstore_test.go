package memcachedstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	celmc "github.com/goceleris/celeris/driver/memcached"
	"github.com/goceleris/celeris/middleware/internal/fakememcached"
)

func newTestClient(t *testing.T) *celmc.Client {
	t.Helper()
	srv := fakememcached.Start(t)
	c, err := celmc.NewClient(srv.Addr())
	if err != nil {
		t.Fatalf("celmc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestAllowUnderLimit(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: 1, Burst: 5})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for i := 0; i < 5; i++ {
		ok, _, _, err := s.Allow("user:a")
		if err != nil {
			t.Fatalf("Allow %d: %v", i, err)
		}
		if !ok {
			t.Fatalf("Allow %d: expected true", i)
		}
	}
	ok, _, _, err := s.Allow("user:a")
	if err != nil {
		t.Fatalf("Allow 6: %v", err)
	}
	if ok {
		t.Fatal("Allow 6: expected rate-limited")
	}
}

func TestAllowRefill(t *testing.T) {
	c := newTestClient(t)
	// RPS=1 keeps the refill window (1s) comfortably above even the
	// slowest TCP roundtrip; higher rates have flaked on slow arm64
	// runners because the bucket drew a token back mid-test.
	s, err := New(c, Options{RPS: 1, Burst: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ok, _, _, _ := s.Allow("u")
	if !ok {
		t.Fatal("first Allow: expected true")
	}
	ok, _, _, _ = s.Allow("u")
	if ok {
		t.Fatal("immediate second Allow: expected false")
	}
}

func TestUndoReturnsToken(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: 1, Burst: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ok, _, _, _ := s.Allow("k")
	if !ok {
		t.Fatal("first Allow failed")
	}
	if err := s.Undo("k"); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	ok, _, _, _ = s.Allow("k")
	if !ok {
		t.Fatal("after Undo, Allow expected true")
	}
}

func TestPerKeyIsolation(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: 1, Burst: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	okA, _, _, _ := s.Allow("a")
	okB, _, _, _ := s.Allow("b")
	if !okA || !okB {
		t.Fatal("independent keys should each get their burst")
	}
	okA, _, _, _ = s.Allow("a")
	if okA {
		t.Fatal("second Allow on same key should deny")
	}
}

func TestConcurrentAllowRespectsBurst(t *testing.T) {
	// Safety invariant: CAS-based rate limiters may over-throttle
	// (deny some winners when contention exhausts retries) but MUST
	// NEVER allow more than Burst. This test enforces ceiling only.
	c := newTestClient(t)
	s, err := New(c, Options{RPS: 1, Burst: 5})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var allowed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, _, _, err := s.Allow("concurrent")
			if err == nil && ok {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	got := allowed.Load()
	if got > 5 {
		t.Fatalf("concurrent Allow: %d > burst 5 (safety violation)", got)
	}
	if got == 0 {
		t.Fatalf("concurrent Allow: 0 winners (total starvation)")
	}
	t.Logf("winners=%d/20 (retries=%d) — CAS safety holds", got, s.RetriesTotal())
}

// TestConcurrentAllowNoErrorUnderCASContention runs many Allow calls on
// one key at once. Losers of a CAS race must retry (ErrCASConflict is a
// retry, not a failure): no call may return an error, and exactly Burst
// calls may be allowed. RPS is tiny so refill inside the test is nil.
func TestConcurrentAllowNoErrorUnderCASContention(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: 0.001, Burst: 5})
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
			ok, _, _, err := s.Allow("cas-contended")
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
		t.Fatalf("concurrent Allow: %d of %d calls returned an error (retries=%d)", n, callers, s.RetriesTotal())
	}
	if got := allowed.Load(); got != 5 {
		t.Fatalf("concurrent Allow: allowed=%d, want exactly burst 5 (retries=%d)", got, s.RetriesTotal())
	}
	if s.RetriesTotal() == 0 {
		t.Fatal("no CAS conflict was exercised; the test does not cover the retry path")
	}
}

// TestConcurrentUndoNoErrorUnderCASContention drains the bucket, then
// returns tokens with concurrent Undo calls on one key. No Undo may
// return an error, and exactly the returned tokens must be spendable.
func TestConcurrentUndoNoErrorUnderCASContention(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: 0.001, Burst: 8})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for i := 0; i < 8; i++ {
		if ok, _, _, err := s.Allow("undo-contended"); err != nil || !ok {
			t.Fatalf("drain Allow %d: ok=%v err=%v", i, ok, err)
		}
	}
	const undoers = 5
	var errs atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < undoers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := s.Undo("undo-contended"); err != nil {
				errs.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if n := errs.Load(); n != 0 {
		t.Fatalf("concurrent Undo: %d of %d calls returned an error (retries=%d)", n, undoers, s.RetriesTotal())
	}
	var spent int
	for i := 0; i < 8; i++ {
		if ok, _, _, err := s.Allow("undo-contended"); err == nil && ok {
			spent++
		}
	}
	if spent != undoers {
		t.Fatalf("after %d Undo calls: %d tokens spendable, want %d", undoers, spent, undoers)
	}
}

// Sustained-load shape shared by the fake and live tests.
const (
	sustainedCallers = 16
	sustainedRPS     = 200.0
	sustainedWindow  = 2 * time.Second
)

// runSustained hammers one key from callers goroutines for d. It returns
// how many calls were allowed and how many returned an error (a store fault:
// a call that loses every CAS round is denied, not failed).
func runSustained(t *testing.T, s *Store, key string, callers int, d time.Duration) (allowed, errs int64) {
	t.Helper()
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

// sustainedBounds returns the admitted-count window for a run of length
// d. The ceiling is burst plus refill over d, taken from d and not from
// the elapsed time measured after the callers drain: every committed
// timestamp is taken before the deadline, and the clamp only raises now to
// an earlier committed one, so admitted cannot exceed the ceiling.
//
// Upper bound: ceiling plus 2, for integer rounding.
//
// Lower bound: ceiling - 1 - RPS*0.05 s. The slack is stated here:
// one token may be left in the bucket at the end (the 1), and the last
// fresh committed timestamp may trail the window's end by up to 50 ms
// (the RPS*0.05 term). Refill is cut only at the burst cap, so at Burst
// 20 the head admits ceiling minus about 2 tokens.
func sustainedBounds(burst int, rps float64, d time.Duration) (lo, hi int64) {
	ceiling := float64(burst) + d.Seconds()*rps
	return int64(ceiling - 1 - rps*0.05), int64(ceiling) + 2
}

// TestSustainedLoadRespectsRateBounds: 16 callers on one key for 2 s at
// 200 tokens/s with burst 20. Admission must sit inside both bounds: the
// upper bound catches any over-admission, the lower bound catches a
// frozen or heavily cut refill.
func TestSustainedLoadRespectsRateBounds(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: sustainedRPS, Burst: 20})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, errs := runSustained(t, s, "sustained", sustainedCallers, sustainedWindow)
	lo, hi := sustainedBounds(20, sustainedRPS, sustainedWindow)
	t.Logf("sustained burst 20: admitted %d, errors %d, window [%d, %d], retries=%d", got, errs, lo, hi, s.RetriesTotal())
	if got > hi {
		t.Fatalf("sustained: admitted %d, upper bound %d (retries=%d)", got, hi, s.RetriesTotal())
	}
	if got < lo {
		t.Fatalf("sustained: admitted %d, lower bound %d: refill lost (errors=%d)", got, lo, errs)
	}
}

// TestSustainedLoadBurstOneUpperBound: the same load at burst 1. Only the
// upper bound is asserted. At burst 1 every token crossing is cut at the
// cap, so the admitted rate depends on the server round trip and the
// machine's load, and no fixed floor is honest.
func TestSustainedLoadBurstOneUpperBound(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: sustainedRPS, Burst: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, errs := runSustained(t, s, "sustained", sustainedCallers, sustainedWindow)
	_, hi := sustainedBounds(1, sustainedRPS, sustainedWindow)
	t.Logf("sustained burst 1: admitted %d, errors %d, upper bound %d, retries=%d", got, errs, hi, s.RetriesTotal())
	if got > hi {
		t.Fatalf("sustained burst 1: admitted %d, upper bound %d (retries=%d)", got, hi, s.RetriesTotal())
	}
}

// TestAllowNeverMovesBucketLastBackward seeds a bucket whose last is in the
// future and checks that one Allow does not write last back to an earlier
// time. A stale now from before a retry would do exactly that.
func TestAllowNeverMovesBucketLastBackward(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: 1, Burst: 5})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	full := s.prefix + "lastback"
	future := time.Now().Add(2 * time.Second).UnixNano()
	var buf [16]byte
	if err := c.SetBytes(ctx, full, encodeBucketInto(buf[:], bucketState{last: future, tokens: 3}), s.ttl); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, _, _, err := s.Allow("lastback"); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	item, err := c.Gets(ctx, full)
	if err != nil {
		t.Fatalf("Gets: %v", err)
	}
	st, err := decodeBucket(item.Value)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if st.last < future {
		t.Fatalf("bucket last moved backward: %d < seeded %d", st.last, future)
	}
}

// TestIsCASRetryCoversVanishedKey: a CAS that finds the key gone (expiry
// or eviction between Gets and CAS) must retry, like a lost race. The
// vanished-key case fails if isCASRetry drops ErrCacheMiss.
func TestIsCASRetryCoversVanishedKey(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"lost race", celmc.ErrCASConflict, true},
		{"vanished key", celmc.ErrCacheMiss, true},
		{"wrapped vanished key", fmt.Errorf("cas: %w", celmc.ErrCacheMiss), true},
		{"not stored is handled elsewhere", celmc.ErrNotStored, false},
		{"other fault", errors.New("boom"), false},
	}
	for _, tc := range cases {
		if got := isCASRetry(tc.err); got != tc.want {
			t.Errorf("%s: isCASRetry = %v, want %v", tc.name, got, tc.want)
		}
	}
}
