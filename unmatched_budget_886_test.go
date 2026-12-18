package celeris

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// celeris#886, option A2: the unmatched key is also promoted by a per-loop
// budget of slow-run time: 10 ms of runs over 300 us on ONE loop within 100
// ms. The streak (8 consecutive slow runs) is one count for the key, shared by
// every loop and reset by any fast run on any loop, so a chain that blocks on
// SOME unmatched requests only (an auth or session lookup done when a cookie is
// present) never reached it. These tests are written against HandleStream and
// the existing symbols only, with the window and the budget written out in the
// comments (100 ms, 10 ms), so the same file compiles and runs against r6's
// handler.go and A's and says what each does with the intermittent blocker.
//
// CI step: the Root module race-tests step of ci.yml (line 310; the Unit
// job's root step, which runs every root test not listed in
// .github/root-test-shards.txt: each test here runs well under the 3 s of that
// list). No engine starts, so no memlock is
// needed and nothing skips.
//
// The window is read from the router's promotion clock (nowNano), stubbed here
// (stubNowNano) and stepped by the test, so a "hit every 20 ms" or "one hit a
// second" costs no waiting. The run length is the chain's own sleep, as in the
// other 886 tests: a sleep is a lower bound, so every "promotes" assertion
// holds on any runner; the "does not promote" ones need a run to stay near its
// sleep, so a sleep that came near 10 ms throws the attempt away (repeat886).
// None of these tests skips. They do not run in parallel (the stub does not
// nest).

const budgetBase886 = int64(1_000_000_000_000)

// budgetRig886 is a holdRig886 with the stubbed clock and a way to serve a
// request on a given loop (worker id); loop -1 is a stream with no worker id.
type budgetRig886 struct {
	*holdRig886
	step func(d time.Duration)
}

func (g *budgetRig886) serveOn(t *testing.T, loop int, path string) {
	t.Helper()
	st, _ := newTestStream("GET", path)
	if loop >= 0 {
		st.WorkerID = int32(loop)
		st.WorkerIDSet = true
	}
	if err := g.ra.HandleStream(context.Background(), st); err != nil {
		t.Fatalf("GET %s on loop %d: %v", path, loop, err)
	}
	st.Release()
}

func (g *budgetRig886) promoted() bool { return g.rt.isPromoted(unmatchedAdaptiveKey) }

// withBudgetRig886 is repeat886 with the clock stubbed (one stub for the test)
// and reset to the same instant on every fresh server.
func withBudgetRig886(t *testing.T, attempt func(g *budgetRig886) string) {
	t.Helper()
	clock := stubNowNano(t)
	repeat886(t, func(h *holdRig886) string {
		clock.Store(budgetBase886)
		return attempt(&budgetRig886{holdRig886: h, step: func(d time.Duration) { clock.Add(int64(d)) }})
	})
}

// TestUnmatchedHiccupsDoNotPromote886 (T5): the false promotions the diagnostic
// found, one run of 2.0 to 4.1 ms every 6 to 26 s on one loop, with fast runs
// around it on this loop and another, never promote: one hiccup adds 3 or 4 ms
// to a 10 ms budget; hiccups 6 s apart are 60 windows apart; and a 3 ms run on
// one loop and a 4 ms run on another are two loops' sums, not one. On r6 the
// first run promoted (over 2 ms); A does not promote either.
func TestUnmatchedHiccupsDoNotPromote886(t *testing.T) {
	for _, hold := range []string{"3ms", "4ms"} {
		t.Run(hold, func(t *testing.T) {
			withBudgetRig886(t, func(g *budgetRig886) string {
				for range 4 {
					g.serveOn(t, 1, "/nope")
					g.serveOn(t, 2, "/nope")
				}
				g.serveOn(t, 1, holdPrefix886+hold)
				if g.promoted() {
					return "one " + hold + " unmatched run promoted the key"
				}
				if g.rt.routeAsync("GET", "/nope") {
					return "routeAsync(GET /nope) = true after one " + hold + " run"
				}
				for range 4 {
					g.serveOn(t, 1, "/nope")
					g.serveOn(t, 2, "/nope")
				}
				// The same hiccup on the other loop, within the same 100 ms: two
				// loops, two sums.
				g.step(30 * time.Millisecond)
				g.serveOn(t, 2, holdPrefix886+hold)
				if g.promoted() {
					return "a " + hold + " run on loop 2 added to loop 1's: the budget is per loop"
				}
				// One hiccup every 6 s, on loop 1, for a minute.
				for range 10 {
					g.step(6 * time.Second)
					g.serveOn(t, 1, "/nope")
					g.serveOn(t, 1, holdPrefix886+hold)
					g.serveOn(t, 1, "/nope")
					if g.promoted() {
						return "hiccups of " + hold + " 6 s apart promoted the key"
					}
				}
				return ""
			})
		})
	}
}

// TestUnmatchedBlockerOnEveryRunPromotesOnTheSecond886 (T6): a chain that blocks
// 5 ms on every run, on one loop with no fast run between, has a sum of 5 ms
// after the first run and at least 10 ms after the second, which is the budget
// (a sleep lasts at least its duration, and a sum of exactly 10 ms promotes):
// promoted on the second run, not the first. On r6 the first run promotes (over
// 2 ms), on A the eighth (the streak): the first or the second assertion fails
// there.
func TestUnmatchedBlockerOnEveryRunPromotesOnTheSecond886(t *testing.T) {
	withBudgetRig886(t, func(g *budgetRig886) string {
		g.serveOn(t, 1, holdPrefix886+"5ms")
		if g.promoted() {
			return "promoted by the first 5 ms run"
		}
		g.serveOn(t, 1, holdPrefix886+"5ms")
		if !g.promoted() {
			return "not promoted by the second 5 ms run, a sum of at least 10 ms on the loop"
		}
		if !g.rt.routeAsync("GET", "/nope") {
			return "routeAsync(GET /nope) = false after the budget promoted the key"
		}
		return ""
	})
}

// TestUnmatchedIntermittentBlockerPromotes886 (T7), the reader's probe: a
// chain that blocks only on some unmatched requests, with fast unmatched runs
// between them on the same loop and on another loop. On r6 and A it is never
// promoted by the streak (a fast run resets it, on any loop), so it holds its
// loop on every hit for good.
//
// 5 ms at 50 hits a second on loop 1: the first hit is a sum of 5 ms (not
// promoted), the second, 20 ms later, makes 10 ms: promoted, well within 100
// ms. On r6 the FIRST hit promotes (over 2 ms), so the first assertion fails;
// on A the key is never promoted, so the second fails. 1 ms every 5 ms (200
// hits a second, inside the 0.3 to 2 ms hole r6 and A share): never promoted
// on r6 and A, promoted by the 10th hit at the latest on this one (a sum of at
// least 10 ms, all within 45 ms of the first: a sleep only overshoots). On r6
// that sub-case fails only while each 1 ms sleep stays under 2 ms (a sleep
// that overshoots past 2 ms promotes r6 at once, and the first attempt that
// does passes): likely, not guaranteed. The 5 ms sub-case fails on r6
// deterministically.
func TestUnmatchedIntermittentBlockerPromotes886(t *testing.T) {
	t.Run("5ms/50-per-second", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			for hit := 1; hit <= 6; hit++ {
				g.serveOn(t, 1, holdPrefix886+"5ms")
				g.serveOn(t, 1, "/nope")
				g.serveOn(t, 2, "/nope")
				switch {
				case hit == 1 && g.promoted():
					return "promoted by the first 5 ms hit (a sum of 5 ms)"
				case hit == 2 && !g.promoted():
					return "not promoted by the second 5 ms hit, 20 ms after the first"
				}
				if g.promoted() {
					return ""
				}
				g.step(20 * time.Millisecond)
			}
			return "an intermittent 5 ms blocker at 50 hits a second was not promoted within 100 ms"
		})
	})
	t.Run("1ms/200-per-second", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			for hit := 1; hit <= 20; hit++ {
				g.serveOn(t, 1, holdPrefix886+"1ms")
				g.serveOn(t, 1, "/nope")
				g.serveOn(t, 2, "/nope")
				if g.promoted() {
					return ""
				}
				g.step(5 * time.Millisecond)
			}
			return "an intermittent 1 ms blocker at 200 hits a second was not promoted within 100 ms"
		})
	})
}

// TestUnmatchedRareBlockerDoesNotPromote886 (T8): a blocker that hits once a
// second (5 ms: 0.5 % of a loop), or once in 150 ms (3 %), is NOT promoted. This
// is SOFT and stated: the budget is 10 % of a loop in 100 ms (an aligned window
// of 100 ms holding 10 ms of it), so a blocker below that share, whose hits
// never share a window, holds its loop for 5 ms at each hit and stays inline.
// r6 promoted it at its first hit (over 2 ms) for 5 s; A and this do not.
func TestUnmatchedRareBlockerDoesNotPromote886(t *testing.T) {
	for _, gap := range []time.Duration{time.Second, 150 * time.Millisecond} {
		t.Run(gap.String(), func(t *testing.T) {
			withBudgetRig886(t, func(g *budgetRig886) string {
				for hit := 1; hit <= 30; hit++ {
					g.serveOn(t, 1, "/nope")
					g.serveOn(t, 1, holdPrefix886+"5ms")
					g.serveOn(t, 2, "/nope")
					if g.promoted() {
						return fmt.Sprintf("promoted by hit %d of a 5 ms blocker that hits every %v", hit, gap)
					}
					g.step(gap)
				}
				return ""
			})
		})
	}
}

// TestUnmatchedBudgetIsPerLoop886 (T9): the slots of two loops do not touch.
// A 5 ms run on loop 1 is not undone by any number of fast runs on loop 2 (the
// second 5 ms run on loop 1 makes 10 ms and promotes); a 5 ms run on loop 1
// and one on loop 2 are 5 ms each, not 10 ms (the loops' sums are not added);
// and a run with no worker id has a slot of its own. r6 promoted at the first
// 5 ms run, A never did.
func TestUnmatchedBudgetIsPerLoop886(t *testing.T) {
	t.Run("a fast run on another loop does not reset it", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			g.serveOn(t, 1, holdPrefix886+"5ms")
			if g.promoted() {
				return "promoted by the first 5 ms run"
			}
			for range 50 {
				g.serveOn(t, 2, "/nope")
				g.serveOn(t, 3, "/nope")
			}
			g.step(40 * time.Millisecond)
			g.serveOn(t, 1, holdPrefix886+"5ms")
			if !g.promoted() {
				return "fast runs on loops 2 and 3 reset loop 1's sum"
			}
			return ""
		})
	})
	t.Run("two loops do not add", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			for loop := 1; loop <= 4; loop++ {
				g.serveOn(t, loop, holdPrefix886+"5ms")
				g.step(time.Millisecond)
			}
			if g.promoted() {
				return "one 5 ms run on each of four loops (5 ms each, 20 ms in all) promoted the key"
			}
			return ""
		})
	})
	t.Run("a run with no worker id has a slot", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			g.serveOn(t, -1, holdPrefix886+"5ms")
			if g.promoted() {
				return "promoted by the first 5 ms run"
			}
			g.serveOn(t, 1, "/nope")
			g.step(20 * time.Millisecond)
			g.serveOn(t, -1, holdPrefix886+"5ms")
			if !g.promoted() {
				return "two 5 ms runs of streams with no worker id did not promote"
			}
			return ""
		})
	})
}

// TestUnmatchedSingleRunBarsHold886 (T10): the single-run bar of the unmatched
// key is still 10 ms (one 12 ms run promotes on its own, with a worker id as
// without) and a ROUTE's key still promotes on one run over 2 ms and is not
// touched by the budget (an intermittent 0.7 ms route run is not promoted).
func TestUnmatchedSingleRunBarsHold886(t *testing.T) {
	t.Run("12ms unmatched run", func(t *testing.T) {
		// Not through repeat886: its stall guard throws away a run of 12 ms by
		// design. A sleep lasts at least 12 ms, so this holds on any runner.
		clock := stubNowNano(t)
		clock.Store(budgetBase886)
		g := &budgetRig886{holdRig886: newHoldRig886(t)}
		g.serveOn(t, 1, holdPrefix886+"12ms")
		if !g.promoted() {
			t.Error("one 12 ms unmatched run did not promote the key")
		}
	})
	t.Run("3ms route run", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			g.routeHold.Store(int64(3 * time.Millisecond))
			g.serveOn(t, 1, "/r")
			if !g.rt.isPromoted("/r") {
				return "one 3 ms run of the route did not promote it"
			}
			if g.promoted() {
				return "a run of a route promoted the unmatched key"
			}
			return ""
		})
	})
	t.Run("intermittent 0.7ms route", func(t *testing.T) {
		// The hold is over adaptivePromoteThreshold (300 us), so every slow run
		// would feed a budget that counted a route's runs: 20 of them within
		// 60 ms of the stubbed clock sum to 14 ms, over the 10 ms budget. It is
		// well under the route's 2 ms bar, 1.3 ms below it.
		//
		// The stub clock cannot time these runs: handler.go measures a run with
		// time.Now and time.Since, not with nowNano, which only the windows and
		// the promotion stamps read. So a stall of the runner stretches a hold
		// (a loaded runner stretched one past 2 ms in every attempt of six,
		// which promotes the route on its own). Each run is therefore timed
		// from outside: the router's own measure is inside this one, so a run
		// that took under 2 ms here was under the 2 ms bar there, and a route
		// promoted by such a run is promoted by the code under test. A run
		// that took 2 ms or more was stalled: that run alone is undone (the
		// promotion and the slow streak it left are dropped) and served again,
		// and the other runs, and the budget the stubbed clock holds, stay.
		withBudgetRig886(t, func(g *budgetRig886) string {
			// serveRoute serves GET /r with the route holding for hold, and
			// reports whether the runner stalled it, after undoing what that
			// run could have left.
			serveRoute := func(hold time.Duration) bool {
				g.routeHold.Store(int64(hold))
				start := time.Now()
				g.serveOn(t, 1, "/r")
				took := time.Since(start)
				g.routeHold.Store(0)
				if took < 2*time.Millisecond {
					return false
				}
				g.rt.promoted.Delete("/r")
				if v, ok := g.rt.slowStreak.Load("/r"); ok {
					v.(*atomic.Int32).Store(0)
				}
				return true
			}
			// stretched() would refuse the attempt for a hold near the 2 ms
			// bar: those holds were served again above, so it is not asked.
			defer g.routeLongest.Store(0)
			stalls := 0
			for held := 0; held < 20; {
				if stalls > 200 {
					return fmt.Sprintf("the runner stalled %d runs of 2 ms or more", stalls)
				}
				if serveRoute(700 * time.Microsecond) {
					stalls++
					continue
				}
				// A run that was not stalled is the code under test: a promotion
				// standing now is a real one, and the undo of a later stall
				// must not erase it.
				if g.rt.isPromoted("/r") || g.promoted() {
					return "a route run of 0.7 ms promoted the route, or the unmatched key"
				}
				if serveRoute(0) {
					stalls++
				}
				held++
				g.step(3 * time.Millisecond)
			}
			if g.rt.isPromoted("/r") || g.promoted() {
				return "the budget promoted a route, or the unmatched key, through a route's runs"
			}
			return ""
		})
	})
}
