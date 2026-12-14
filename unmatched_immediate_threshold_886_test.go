package celeris

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// celeris#886: the unmatched key is promoted on ONE run only when that run is
// over unmatchedImmediateThreshold (10 ms), not over adaptiveBlockingThreshold
// (2 ms): a single run of 2 to 4 ms of the chain every unmatched request
// shares is a GC pause or a preemption far more often than a blocking chain. A
// run between adaptivePromoteThreshold (300 us) and the 10 ms goes to the
// streak, adaptivePromoteStreak (8) consecutive runs. A route's key keeps 2 ms.
//
// The runs are served through HandleStream, the way an engine does, and timed
// by the chain's own sleep, as in the other 886 tests: handler.go reads the
// wall clock directly, so there is no clock to step. A sleep is a lower bound
// (Sleep returns after at least d), which makes every "promotes" assertion
// hold on any runner. The "does not promote" assertions need the run to stay
// under 10 ms, which a stalled runner can spoil, so the chain measures its own
// sleeps and an attempt in which one came near the bar is thrown away and
// repeated on a fresh server (the 852 fast phase does the same); it fails
// only when every attempt fails. None of these tests skips.

const holdPrefix886 = "/hold/"

// holdRig886 is a server, built the way Start builds it under the AsyncHandlers
// default, whose global middleware sleeps for the duration the unmatched
// request's path names ("/hold/3ms"), and whose route GET /r sleeps for
// routeHold.
type holdRig886 struct {
	ra        *routerAdapter
	rt        *router
	routeHold atomic.Int64 // ns the route GET /r sleeps
	longest   atomic.Int64 // ns, the longest sleep the chain measured on a path under holdPrefix886
	// routeLongest is the longest sleep of GET /r measured among those meant
	// to stay under the route's 2 ms bar (a hold under 2 ms), in ns.
	routeLongest atomic.Int64
}

func newHoldRig886(t *testing.T) *holdRig886 {
	t.Helper()
	g := &holdRig886{}
	s := New(Config{AsyncHandlers: true})
	s.Use(func(c *Context) error {
		if name, ok := strings.CutPrefix(c.Path(), holdPrefix886); ok {
			d, err := time.ParseDuration(name)
			if err != nil {
				return err
			}
			start := time.Now()
			time.Sleep(d)
			if got := int64(time.Since(start)); got > g.longest.Load() {
				g.longest.Store(got)
			}
		}
		return c.Next()
	})
	s.GET("/r", func(c *Context) error {
		if d := time.Duration(g.routeHold.Load()); d > 0 {
			start := time.Now()
			if d < 2*time.Millisecond {
				// A sleep this short is not reliable on a loaded runner: on the
				// Coverage job (-race, coverage) a 0.7 ms sleep ran 2.5 to 5.4 ms
				// in six attempts in a row. Spin to the deadline instead, so the
				// run is as long as asked and a run over the route's 2 ms bar
				// needs a real stall (which the stretched guard discards).
				for time.Since(start) < d {
				}
			} else {
				time.Sleep(d)
			}
			if got := int64(time.Since(start)); d < 2*time.Millisecond && got > g.routeLongest.Load() {
				g.routeLongest.Store(got)
			}
		}
		return c.String(200, "ok")
	})
	g.ra = &routerAdapter{server: s}
	g.ra.buildUnmatchedChains()
	g.rt = s.router
	if !g.rt.unmatchedAdaptive {
		t.Fatal("the unmatched chain is not adaptive under AsyncHandlers with a global middleware")
	}
	return g
}

// serve serves one request of method GET to path, through HandleStream.
func (g *holdRig886) serve(t *testing.T, path string) {
	t.Helper()
	st, _ := newTestStream("GET", path)
	if err := g.ra.HandleStream(context.Background(), st); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	st.Release()
}

// stretched reports whether a sleep of the chain came within 1 ms of 10 ms, or
// a sleep of the route meant to stay under its 2 ms bar came within 0.2 ms of
// it, so a run meant to stay under a bar may not have. The 10 ms and the 2 ms
// are written out, not read from the constants: the tests say what the bars
// must be.
func (g *holdRig886) stretched() bool {
	return time.Duration(g.longest.Load()) > 9*time.Millisecond ||
		time.Duration(g.routeLongest.Load()) > 1800*time.Microsecond
}

// repeat886 runs attempt on up to six fresh servers. An attempt returns
// whether a stall stretched its runs, and the problem it found ("" for none).
// The test passes on the first attempt that was not stretched and found no
// problem, and fails with the last problem when none did.
func repeat886(t *testing.T, attempt func(g *holdRig886) (problem string)) {
	t.Helper()
	last := "every attempt was stretched by a stall of the runner"
	for n := 1; n <= 6; n++ {
		g := newHoldRig886(t)
		problem := attempt(g)
		switch {
		case g.stretched():
			t.Logf("attempt %d: a sleep came near a bar (chain %v of 10 ms, route %v of 2 ms); retrying on a fresh server", n, time.Duration(g.longest.Load()), time.Duration(g.routeLongest.Load()))
		case problem == "":
			return
		default:
			last = problem
			t.Logf("attempt %d: %s; retrying on a fresh server", n, problem)
		}
	}
	t.Fatal(last)
}

// TestUnmatchedIsolatedRunUnder10msDoesNotPromote886 is the false promotion
// the threshold exists for: one run of 3 or 4 ms, with fast runs before and
// after it, leaves the unmatched key unpromoted and the dispatch inline. On r6
// (2 ms) the 3 ms run promoted it, and it stayed on the goroutine path for
// adaptivePromoteTTL.
func TestUnmatchedIsolatedRunUnder10msDoesNotPromote886(t *testing.T) {
	for _, hold := range []string{"3ms", "4ms"} {
		t.Run(hold, func(t *testing.T) {
			repeat886(t, func(g *holdRig886) string {
				for range 4 {
					g.serve(t, "/nope")
				}
				g.serve(t, holdPrefix886+hold)
				if g.rt.isPromoted(unmatchedAdaptiveKey) {
					return "one " + hold + " unmatched run promoted the unmatched key"
				}
				if g.rt.routeAsync("GET", "/nope") {
					return "routeAsync(GET /nope) = true after one " + hold + " unmatched run"
				}
				for range 4 {
					g.serve(t, "/nope")
				}
				if g.rt.isPromoted(unmatchedAdaptiveKey) {
					return "fast runs after one " + hold + " run promoted the unmatched key"
				}
				return ""
			})
		})
	}
}

// TestUnmatchedBlockerPromotesAfterTheStreak886: a chain that blocks 500 or
// 800 us on every run (over adaptivePromoteThreshold, and too short for the
// per-loop budget of unmatched_budget_886_test.go to reach 10 ms in fewer runs
// than the streak) is promoted by the streak: not after any of the first
// adaptivePromoteStreak-1 runs, and by the adaptivePromoteStreak-th. The 5 ms
// case of option A (promoted on the 8th run) is now promoted on the 2nd by the
// budget: TestUnmatchedBlockerOnEveryRunPromotesOnTheSecond886. On r6 a
// chain over 2 ms promoted on run 1; these two do not.
func TestUnmatchedBlockerPromotesAfterTheStreak886(t *testing.T) {
	for _, hold := range []string{"500us", "800us"} {
		t.Run(hold, func(t *testing.T) {
			repeat886(t, func(g *holdRig886) string {
				for run := 1; run < adaptivePromoteStreak; run++ {
					g.serve(t, holdPrefix886+hold)
					if g.rt.isPromoted(unmatchedAdaptiveKey) {
						return fmt.Sprintf("promoted after %d runs of %s, before the streak of %d", run, hold, adaptivePromoteStreak)
					}
				}
				g.serve(t, holdPrefix886+hold)
				if !g.rt.isPromoted(unmatchedAdaptiveKey) {
					return fmt.Sprintf("not promoted after the streak of %d runs of %s", adaptivePromoteStreak, hold)
				}
				if !g.rt.routeAsync("GET", "/nope") {
					return "routeAsync(GET /nope) = false after the streak"
				}
				return ""
			})
		})
	}
}

// TestUnmatchedBlockerOver10msPromotesOnOneRun886: a chain that blocks 12, 50
// or 300 ms is promoted by its first run, with no streak, and the matched
// route stays inline. A sleep lasts at least its duration, so this holds on
// any runner. It passes on r6 too (over 2 ms as well).
func TestUnmatchedBlockerOver10msPromotesOnOneRun886(t *testing.T) {
	for _, hold := range []string{"12ms", "50ms", "300ms"} {
		t.Run(hold, func(t *testing.T) {
			g := newHoldRig886(t)
			g.serve(t, holdPrefix886+hold)
			if !g.rt.isPromoted(unmatchedAdaptiveKey) {
				t.Errorf("one %s unmatched run did not promote the unmatched key", hold)
			}
			for _, rq := range [][2]string{{"GET", "/nope"}, {"HEAD", "/nope"}, {"DELETE", "/r"}} {
				if !g.rt.routeAsync(rq[0], rq[1]) {
					t.Errorf("after one %s run: routeAsync(%s %s) = false, want true", hold, rq[0], rq[1])
				}
			}
			if g.rt.routeAsync("GET", "/r") {
				t.Error("routeAsync(GET /r) = true: the matched route was promoted by the unmatched key")
			}
		})
	}
}

// TestRouteKeyKeepsTheTwoMillisecondBar886: a run of 2.5 or 3 ms of a ROUTE's
// chain promotes the route at once, as before; the unmatched key does not
// follow it. A sleep lasts at least its duration, so this holds on any runner.
// It passes on r6 and on the branch alike.
func TestRouteKeyKeepsTheTwoMillisecondBar886(t *testing.T) {
	for _, hold := range []time.Duration{2500 * time.Microsecond, 3 * time.Millisecond} {
		t.Run(hold.String(), func(t *testing.T) {
			g := newHoldRig886(t)
			g.routeHold.Store(int64(hold))
			g.serve(t, "/r")
			if _, ok := g.rt.promoted.Load("/r"); !ok || !g.rt.isPromoted("/r") {
				t.Errorf("one %v run of GET /r did not promote the route (the bar is adaptiveBlockingThreshold, %v)", hold, adaptiveBlockingThreshold)
			}
			if !g.rt.routeAsync("GET", "/r") {
				t.Errorf("routeAsync(GET /r) = false after one %v run", hold)
			}
			if g.rt.isPromoted(unmatchedAdaptiveKey) {
				t.Error("the unmatched key was promoted by a run of a route")
			}
		})
	}
}
