package memcachedstore

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/middleware/ratelimit"
)

// hotKeyCallers is the number of writers racing for one key in the tests
// below: the load generator of the race tier opens 128 connections from one IP,
// and the default key is the peer address, so one bucket serves all of them.
const hotKeyCallers = 128

// hotKeyWindow is how long the callers race. The bound on what the bucket may
// admit is the one of the sustained-load tests: burst plus refill over the window.
const hotKeyWindow = 1500 * time.Millisecond

// TestAllowHotKeyDeniesNeverFails: 128 callers on one key. A call that loses
// every CAS round is denied with a reset time and counted; no call returns an
// error, and what is admitted never exceeds burst plus refill over the window.
func TestAllowHotKeyDeniesNeverFails(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: sustainedRPS, Burst: 20})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var allowed, denied, errs, noReset atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(hotKeyWindow)
	for i := 0; i < hotKeyCallers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				before := time.Now()
				ok, _, resetAt, err := s.Allow("hot")
				switch {
				case err != nil:
					errs.Add(1)
				case ok:
					allowed.Add(1)
				default:
					denied.Add(1)
					// A denial's reset time lies after the moment the call began:
					// a contended call that read its clock before 25 round trips
					// must not hand back a reset time already past.
					if !resetAt.After(before) {
						noReset.Add(1)
					}
				}
			}
		}()
	}
	wg.Wait()
	_, hi := sustainedBounds(20, sustainedRPS, hotKeyWindow)
	t.Logf("hot key, %d callers: admitted %d, denied %d, errors %d, exhausted %d, retries %d, bound %d",
		hotKeyCallers, allowed.Load(), denied.Load(), errs.Load(), s.ExhaustedTotal(), s.RetriesTotal(), hi)
	if n := errs.Load(); n != 0 {
		t.Fatalf("%d Allow calls returned an error under contention alone", n)
	}
	if s.ExhaustedTotal() == 0 {
		t.Fatal("no call exhausted its CAS attempts: the test does not cover the denial path")
	}
	if denied.Load() < int64(s.ExhaustedTotal()) {
		t.Fatalf("denied %d is below exhausted %d: an exhausted call was not answered as a denial", denied.Load(), s.ExhaustedTotal())
	}
	if n := noReset.Load(); n != 0 {
		t.Fatalf("%d denied calls carried a reset time not after the call's start", n)
	}
	if got := allowed.Load(); got > hi {
		t.Fatalf("admitted %d, above the bound %d: a denial must not admit", got, hi)
	}
}

// TestHotKeyMiddlewareAnswers200Or429: the same race through the middleware,
// one request per call, every answer is nil (200) or a 429 carrying Retry-After;
// none is any other error (a 500), and what is admitted stays within the limit.
func TestHotKeyMiddlewareAnswers200Or429(t *testing.T) {
	c := newTestClient(t)
	s, err := New(c, Options{RPS: sustainedRPS, Burst: 20})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mw := ratelimit.New(ratelimit.Config{
		Store: s,
		RPS:   sustainedRPS,
		Burst: 20,
		KeyFunc: func(*celeris.Context) string {
			return "hot"
		},
	})
	var ok200, got429, other, noRetryAfter atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(hotKeyWindow)
	for i := 0; i < hotKeyCallers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				ctx, _ := celeristest.NewContext("GET", "/")
				err := mw(ctx)
				var he *celeris.HTTPError
				switch {
				case err == nil:
					ok200.Add(1)
				case errors.As(err, &he) && he.Code == 429:
					got429.Add(1)
					found := false
					for _, h := range ctx.ResponseHeaders() {
						if h[0] == "retry-after" {
							found = true
						}
					}
					if !found {
						noRetryAfter.Add(1)
					}
				default:
					other.Add(1)
				}
				celeristest.ReleaseContext(ctx)
			}
		}()
	}
	wg.Wait()
	_, hi := sustainedBounds(20, sustainedRPS, hotKeyWindow)
	t.Logf("hot key through the middleware, %d callers: 200 %d, 429 %d, other %d, exhausted %d, bound %d",
		hotKeyCallers, ok200.Load(), got429.Load(), other.Load(), s.ExhaustedTotal(), hi)
	if n := other.Load(); n != 0 {
		t.Fatalf("%d requests were answered with something other than 200 or 429", n)
	}
	if n := noRetryAfter.Load(); n != 0 {
		t.Fatalf("%d of the 429 answers carried no Retry-After header", n)
	}
	if s.ExhaustedTotal() == 0 {
		t.Fatal("no call exhausted its CAS attempts: the test does not cover the denial path")
	}
	if got := ok200.Load(); got > hi {
		t.Fatalf("admitted %d, above the bound %d", got, hi)
	}
}
