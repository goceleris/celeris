package celeris

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ---- from adaptive_detached_runs_test.go ----

// A run that ends in an upgrade or a detach on a native HTTP/1 stream (a
// WebSocket upgrade, an SSE stream) is not a measurement of a blocking
// handler. Its timed window is the upgrade request: the 101 or the headers,
// the detach, the goroutine spawn. On a loaded host, with many connections
// upgrading at once, that window usually measures the request thread waiting
// for a CPU, and the connection can never leave the dispatch goroutine a
// promotion sends it to (a detached connection never reverts). So such a run
// is not classified at all: it does not promote the route (not on one run over
// adaptiveBlockingThreshold, not on any number of them) and it does not move
// the route's slow or fast counts. A route whose code before the upgrade
// blocks is marked .Async() by its owner. Two kinds of run are not exempt. A
// hijacked run: the connection has left the engine and its handler usually
// runs the whole session inline. A detach on a stream with no engine hook
// (HTTP/2): the handler goes on serving the stream inline on the loop after
// Detach, so the run is a blocking run and promotes at once, as on main.
//
// The runs are timed by the handler's own sleep (a lower bound: Sleep returns
// after at least d), so "over 2 ms" holds on any runner, and every assertion
// that a route is NOT promoted holds however long a run takes. The handler.go
// timing reads the wall clock directly, so there is no clock to step and the
// sleeps never order events.

// detachedRunMode is how the handler under test ends its run.
type detachedRunMode int

const (
	endPlain        detachedRunMode = iota // answers and returns
	endUpgrade                             // WebSocket upgrade: UpgradeWebSocket, then Detach
	endSSE                                 // SSE: Detach alone
	endHijack                              // Hijack
	endHijackDetach                        // Hijack, then Detach (allowed by the Hijack contract)
	endInlineDetach                        // Detach on a stream with no engine hook (HTTP/2, std): the stream then runs inline
)

// detachRig is a server whose route "/r" (and, through a global middleware,
// every unmatched request) ends as mode says, after sleeping for sleep.
type detachRig struct {
	t      *testing.T
	ra     *routerAdapter
	rt     *router
	mode   atomic.Int32
	sleep  atomic.Int64 // ns
	detach atomic.Int64 // engine OnDetach hook calls

	released atomic.Pointer[chan struct{}] // closed when the current request's Context is released
}

func newDetachRig(t *testing.T) *detachRig {
	t.Helper()
	g := &detachRig{t: t}
	s := New(Config{AsyncHandlers: true})
	s.Use(func(c *Context) error {
		if c.Path() == "/r" {
			return c.Next()
		}
		return g.chain(c)
	})
	s.GET("/r", g.chain)
	g.ra = &routerAdapter{server: s}
	g.ra.buildUnmatchedChains()
	g.rt = s.router
	if !g.rt.unmatchedAdaptive {
		t.Fatal("the unmatched chain is not adaptive under AsyncHandlers with a global middleware")
	}
	return g
}

func (g *detachRig) chain(c *Context) error {
	rel := *g.released.Load()
	c.OnRelease(func() { close(rel) })
	if d := time.Duration(g.sleep.Load()); d > 0 {
		time.Sleep(d)
	}
	switch detachedRunMode(g.mode.Load()) {
	case endUpgrade:
		c.UpgradeWebSocket(func([]byte) {})
		c.Detach()()
		return nil
	case endSSE, endInlineDetach:
		c.Detach()()
		return nil
	case endHijack, endHijackDetach:
		conn, err := c.Hijack()
		if err != nil {
			return err
		}
		_ = conn.Close()
		if detachedRunMode(g.mode.Load()) == endHijackDetach {
			c.Detach()()
		}
		return nil
	}
	return c.String(200, "ok")
}

// serve runs one request through HandleStream, the way an engine does, and
// waits for the Context's release, which for a detached request follows the
// done func the chain called.
func (g *detachRig) serve(path string, mode detachedRunMode, sleep time.Duration) {
	g.t.Helper()
	g.mode.Store(int32(mode))
	g.sleep.Store(int64(sleep))
	st, _ := newTestStream("GET", path)
	if mode != endInlineDetach {
		st.OnDetach = func() { g.detach.Add(1) }
	}
	st.OnWSUpgrade = func(func([]byte)) {}
	st.ResponseWriter = &mockHijackerResponseWriter{
		hijackFn: func(*stream.Stream) (net.Conn, error) {
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	}
	released := make(chan struct{})
	g.released.Store(&released)
	before := g.detach.Load()
	if err := g.ra.HandleStream(context.Background(), st); err != nil {
		g.t.Fatalf("HandleStream(%s): %v", path, err)
	}
	if (mode == endUpgrade || mode == endSSE) && g.detach.Load() != before+1 {
		g.t.Fatalf("mode %d: the engine's OnDetach hook ran %d times, want once: the run did not detach",
			mode, g.detach.Load()-before)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		g.t.Fatalf("%s: the Context was not released", path)
	}
	st.Release()
}

// TestDetachedRunOverBlockingThresholdDoesNotPromote: one upgrade or one SSE
// detach whose timed run is over the key's immediate threshold (3 ms against
// adaptiveBlockingThreshold for a route, 20 ms against unmatchedImmediateThreshold
// for the unmatched key) does not
// promote the route, on a matched route and on the unmatched key alike, and a
// run of the same length that does not detach still does (the control), as
// does a hijack, with or without a Detach after it (the connection left the
// engine at the Hijack, so a promotion costs it nothing), and a Detach on a
// stream with no engine hook (the handler keeps the loop for the whole stream).
func TestDetachedRunOverBlockingThresholdDoesNotPromote(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         detachedRunMode
		wantPromoted bool
	}{
		{"upgrade", endUpgrade, false},
		{"sse", endSSE, false},
		{"hijack", endHijack, true},
		{"hijack-then-detach", endHijackDetach, true},
		{"inline-detach-no-hook", endInlineDetach, true},
		{"plain", endPlain, true},
	} {
		for _, key := range []struct{ name, path, key string }{
			{"route", "/r", "/r"},
			{"unmatched", "/nope", unmatchedAdaptiveKey},
		} {
			t.Run(tc.name+"/"+key.name, func(t *testing.T) {
				g := newDetachRig(t)
				over := 3 * time.Millisecond // over adaptiveBlockingThreshold
				if key.key == unmatchedAdaptiveKey {
					over = 20 * time.Millisecond // over unmatchedImmediateThreshold
				}
				g.serve(key.path, tc.mode, over)
				if got := g.rt.isPromoted(key.key); got != tc.wantPromoted {
					t.Errorf("after one %s run over the key's immediate threshold: promoted = %v, want %v",
						tc.name, got, tc.wantPromoted)
				}
				if got := g.rt.routeAsync("GET", key.path); got != tc.wantPromoted {
					t.Errorf("routeAsync(GET %s) = %v, want %v", key.path, got, tc.wantPromoted)
				}
			})
		}
	}
}

// TestDetachedSlowRunBetweenFastOnesDoesNotPromote: the starved run is one
// among fast upgrades. Nothing promotes, however many follow.
func TestDetachedSlowRunBetweenFastOnesDoesNotPromote(t *testing.T) {
	g := newDetachRig(t)
	for range 3 {
		g.serve("/r", endUpgrade, 0)
	}
	g.serve("/r", endUpgrade, 3*time.Millisecond)
	for range 24 {
		g.serve("/r", endUpgrade, 0)
	}
	if g.rt.isPromoted("/r") {
		t.Fatal("a single slow upgrade among fast ones promoted the route")
	}
}

// TestDetachedRunsThatBlockOnEveryUpgradeAreNeverPromoted: a chain that blocks
// before the detach on every upgrade (an auth or session lookup in front of
// it) is not promoted by the classifier, however many times: after sixteen
// upgrades the route is not promoted and routeAsync, the engines' decision, is
// false, so its connections stay inline. Its owner marks the route .Async().
// Three bands, for an upgrade and an SSE detach, on a route and on the
// unmatched key: 500 us (over adaptivePromoteThreshold only: the streak band
// of both keys), 3 ms (over adaptiveBlockingThreshold, so the immediate band
// of a ROUTE, but under unmatchedImmediateThreshold, so the streak band of the
// unmatched key) and 20 ms (over unmatchedImmediateThreshold too: the
// immediate band of both keys, the only band in which the unmatched key's run
// would promote at once if it were classified).
func TestDetachedRunsThatBlockOnEveryUpgradeAreNeverPromoted(t *testing.T) {
	const upgrades = 16
	for _, mode := range []struct {
		name string
		m    detachedRunMode
	}{{"upgrade", endUpgrade}, {"sse", endSSE}} {
		for _, band := range []struct {
			name string
			d    time.Duration
		}{{"500us", 500 * time.Microsecond}, {"3ms", 3 * time.Millisecond}, {"20ms", 20 * time.Millisecond}} {
			for _, key := range []struct{ name, path, key string }{
				{"route", "/r", "/r"},
				{"unmatched", "/nope", unmatchedAdaptiveKey},
			} {
				t.Run(mode.name+"/"+band.name+"/"+key.name, func(t *testing.T) {
					g := newDetachRig(t)
					for i := 1; i <= upgrades; i++ {
						g.serve(key.path, mode.m, band.d)
						if g.rt.isPromoted(key.key) {
							t.Fatalf("promoted after %d upgrades that each block for %v before the detach", i, band.d)
						}
					}
					if g.rt.routeAsync("GET", key.path) {
						t.Fatalf("routeAsync(GET %s) = true after %d blocking upgrades: its connections would be moved to a goroutine", key.path, upgrades)
					}
				})
			}
		}
	}
}

// TestRouteThatOnlySeesUpgradesStaysInLearning: upgrades do not move a route's
// counts, so a route that only ever sees upgrades is never settled: it stays
// in learning, timed on every request (two clock reads, as on main), and its
// first plain request that blocks is still timed and promoted. A plain fast
// route settles after adaptiveSettleStreak runs (the control).
func TestRouteThatOnlySeesUpgradesStaysInLearning(t *testing.T) {
	g := newDetachRig(t)
	for range 2 * adaptiveSettleStreak {
		g.serve("/r", endUpgrade, 0)
	}
	if !g.rt.adaptiveLearning("/r") {
		t.Fatalf("a route that saw %d fast upgrades is no longer learning", 2*adaptiveSettleStreak)
	}
	for _, c := range []struct {
		name string
		m    *sync.Map
	}{{"fastStreak", &g.rt.fastStreak}, {"slowStreak", &g.rt.slowStreak}} {
		if v, ok := c.m.Load("/r"); ok && v.(*atomic.Int32).Load() != 0 {
			t.Errorf("%s of the route = %d after upgrades only, want untouched", c.name, v.(*atomic.Int32).Load())
		}
	}
	g.serve("/r", endPlain, 3*time.Millisecond)
	if !g.rt.isPromoted("/r") {
		t.Error("a plain run over 2 ms on a route that only saw upgrades before was not promoted")
	}

	// The control: plain fast runs settle the route (a slow run on a loaded
	// runner restarts the count, so allow several rounds).
	ctl := newDetachRig(t)
	for i := 0; i < 8*adaptiveSettleStreak && ctl.rt.adaptiveLearning("/r"); i++ {
		ctl.serve("/r", endPlain, 0)
	}
	if ctl.rt.isPromoted("/r") {
		t.Skip("a fast run took over adaptiveBlockingThreshold on this runner and promoted the control route")
	}
	if ctl.rt.adaptiveLearning("/r") {
		t.Errorf("control: a route with plain fast runs is still learning after %d runs", 8*adaptiveSettleStreak)
	}
}

// ---- from adaptive_settle_reopen_test.go ----

// TestRouteAdaptive_SettledRouteIsReopened covers the celeris#592 mechanism at
// the router level: settling is no longer terminal. A settled route returned to
// the timed path by the re-opener promotes on its first blocking run, and a
// route that is still fast re-settles on its very next run — which is what
// bounds the re-timing cost to one timed inline run per route per
// adaptiveSettleTTL.
func TestRouteAdaptive_SettledRouteIsReopened(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/s", noopHandler)
	rt := s.router

	for i := 0; i < adaptiveSettleStreak; i++ {
		rt.recordInlineRun("/s", false)
	}
	if rt.adaptiveLearning("/s") {
		t.Fatalf("route must settle after %d consecutive fast runs", adaptiveSettleStreak)
	}

	// Re-open: the route is timed again (this is the run that catches a
	// backend that has since turned slow).
	rt.reopenSettled()
	if !rt.adaptiveLearning("/s") {
		t.Fatal("reopenSettled must return a settled route to the timed path")
	}

	// Still fast → re-settles on the single re-timed run, because the fast
	// streak is deliberately preserved across the re-open.
	rt.recordInlineRun("/s", false)
	if rt.adaptiveLearning("/s") {
		t.Fatal("a still-fast route must re-settle on its first re-timed run (fast streak preserved)")
	}

	// Backend turned slow: the re-timed run is over adaptiveBlockingThreshold,
	// so handler.go calls promoteRouteImmediate and the route goes async.
	rt.reopenSettled()
	if !rt.adaptiveLearning("/s") {
		t.Fatal("reopenSettled must return the re-settled route to the timed path")
	}
	rt.promoteRouteImmediate("/s")
	if !rt.isPromoted("/s") {
		t.Fatal("a settled route that turns blocking must promote once re-timed")
	}
	if !rt.routeAsync("GET", "/s") {
		t.Fatal("a promoted route must dispatch async")
	}
}

// TestRouteAdaptive_SettleReopenerLifecycle verifies that the re-opener
// goroutine is started only when there are adaptive routes, actually clears the
// settled set on its tick, and is stopped (no goroutine left behind) by
// stopSettleReopener. Start/stop are both idempotent.
func TestRouteAdaptive_SettleReopenerLifecycle(t *testing.T) {
	// No adaptive routes (AsyncHandlers=false) → no goroutine at all.
	plain := New(Config{})
	plain.GET("/p", noopHandler)
	before := runtime.NumGoroutine()
	plain.router.startSettleReopener(time.Millisecond)
	if plain.router.reopenStop != nil {
		t.Fatal("a server with no adaptive routes must not start the re-opener")
	}
	plain.router.stopSettleReopener() // idempotent on a never-started router

	s := New(Config{AsyncHandlers: true})
	s.GET("/s", noopHandler)
	rt := s.router
	for i := 0; i < adaptiveSettleStreak; i++ {
		rt.recordInlineRun("/s", false)
	}
	if rt.adaptiveLearning("/s") {
		t.Fatal("precondition: route must be settled")
	}

	rt.startSettleReopener(time.Millisecond)
	rt.startSettleReopener(time.Millisecond) // idempotent: still one goroutine

	deadline := time.Now().Add(5 * time.Second)
	for !rt.adaptiveLearning("/s") {
		if time.Now().After(deadline) {
			t.Fatal("the re-opener did not clear the settled set within 5 s")
		}
		time.Sleep(time.Millisecond)
	}

	rt.stopSettleReopener()
	rt.stopSettleReopener() // idempotent
	if rt.reopenStop != nil {
		t.Fatal("stopSettleReopener must clear the stop channel")
	}
	// The goroutine exits on the stop channel; give it a moment and check we
	// are back to the baseline count.
	for i := 0; i < 200 && runtime.NumGoroutine() > before; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutines after stop = %d, want <= %d (re-opener leaked)", after, before)
	}
}

// TestRouteAdaptive_FastStreakClampedAcrossReopens covers the second binding
// review correction on celeris#592: the fast streak must be CLAMPED at
// adaptiveSettleStreak, not incremented without bound.
//
// Before the re-opener existed the counter stopped growing on its own — the
// run that first reached adaptiveSettleStreak settled the route, the route
// left the timed path and recordInlineRun was never called for it again. The
// re-opener removes that natural ceiling: every tick returns the route to the
// timed path, so every tick adds at least one more increment for the life of
// the process. Unclamped that is an int32 walking towards MaxInt32, and the
// moment it wraps negative `Add(1) >= adaptiveSettleStreak` stops holding and
// the route can NEVER settle again — the fix would have permanently
// re-introduced the per-request timing celeris#361 removed.
//
// The invariant asserted here is the one that makes the wrap unreachable:
// 0 <= fastStreak <= adaptiveSettleStreak, across arbitrarily many cycles.
func TestRouteAdaptive_FastStreakClampedAcrossReopens(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/s", noopHandler)
	rt := s.router

	for i := 0; i < adaptiveSettleStreak; i++ {
		rt.recordInlineRun("/s", false)
	}
	if rt.adaptiveLearning("/s") {
		t.Fatalf("precondition: route must settle after %d fast runs", adaptiveSettleStreak)
	}
	streak := func() int32 {
		v, ok := rt.fastStreak.Load("/s")
		if !ok {
			t.Fatal("fast streak entry missing")
		}
		return v.(*atomic.Int32).Load()
	}
	if got := streak(); got != adaptiveSettleStreak {
		t.Fatalf("fast streak after settling = %d, want %d (clamped at the threshold)", got, adaptiveSettleStreak)
	}

	// Many settle/re-open cycles. Each one re-times the route (one gate-open
	// window) and re-settles it on the next fast run; the counter must not
	// move. Unclamped this ends at adaptiveSettleStreak+cycles.
	const cycles = 10000
	for i := 0; i < cycles; i++ {
		rt.reopenSettled()
		if !rt.adaptiveLearning("/s") {
			t.Fatalf("cycle %d: reopenSettled must return the route to the timed path", i)
		}
		rt.recordInlineRun("/s", false)
		if rt.adaptiveLearning("/s") {
			t.Fatalf("cycle %d: a still-fast route must re-settle on its first re-timed run", i)
		}
		if got := streak(); got != adaptiveSettleStreak {
			t.Fatalf("cycle %d: fast streak = %d, want %d (clamp lost: the counter is growing per re-open)",
				i, got, adaptiveSettleStreak)
		}
	}

	// Several runs inside ONE re-open window (the real shape: every request
	// already in flight when the settled set is cleared is timed) must not
	// push it past the clamp either.
	rt.reopenSettled()
	for i := 0; i < 1000; i++ {
		rt.recordInlineRun("/s", false)
	}
	if got := streak(); got != adaptiveSettleStreak {
		t.Fatalf("fast streak after 1000 runs in one window = %d, want %d", got, adaptiveSettleStreak)
	}
	// The clamp must not break the classifier: a slow run still zeroes the
	// streak and a blocking route still promotes.
	rt.recordInlineRun("/s", true)
	if got := streak(); got != 0 {
		t.Fatalf("fast streak after a slow run = %d, want 0", got)
	}
}

// TestRouteAdaptive_NoReopenerWhenEngineCreationFails covers the first binding
// review correction on celeris#592: start the ticker only after the engine is
// created and published.
//
// A failed createEngine leaves doPrepare with startErr set and no engine ever
// stored, so the caller gets an error instead of a running Server and never
// calls Shutdown — which is the only thing that stops the re-opener. Started
// before createEngine, the ticker goroutine would outlive the failed Start for
// the life of the process, holding the router alive with it.
//
// The failure is forced with an EngineType the switch in createEngine does not
// know: it passes Config.Validate (which only rejects the Linux-only engines
// off Linux) and fails in createEngine itself, which is exactly the edge the
// correction is about. The second half is the discriminator: on a server whose
// engine DOES come up, the same assertions must find the re-opener running, so
// a test that simply never starts it cannot pass.
func TestRouteAdaptive_NoReopenerWhenEngineCreationFails(t *testing.T) {
	// reopenStop is written under reopenMu by doPrepare on the Start
	// goroutine, so the test reads it under the same lock (a bare field read
	// would be a data race under -race in the discriminator half below).
	reopenerStarted := func(rt *router) bool {
		rt.reopenMu.Lock()
		defer rt.reopenMu.Unlock()
		return rt.reopenStop != nil
	}
	// One "created by ...startSettleReopener" line per LIVE re-opener
	// goroutine in the all-goroutine dump — counting bare occurrences of the
	// name would count each goroutine twice (its frame and its created-by
	// line) and report 2 for a single leak.
	reopenerGoroutines := func() int {
		buf := make([]byte, 1<<20)
		for {
			n := runtime.Stack(buf, true)
			if n >= len(buf) {
				buf = make([]byte, 2*len(buf))
				continue
			}
			live := 0
			for _, line := range strings.Split(string(buf[:n]), "\n") {
				if strings.HasPrefix(line, "created by ") && strings.Contains(line, "startSettleReopener") {
					live++
				}
			}
			return live
		}
	}

	// An adaptive route exists, so startSettleReopener would start a ticker if
	// it were reached.
	bad := New(Config{Engine: EngineType(99), AsyncHandlers: true})
	bad.GET("/s", noopHandler)
	if !bad.router.adaptiveRoutes["/s"] {
		t.Fatal("precondition: /s must be adaptive (otherwise the re-opener never starts and the test is vacuous)")
	}
	err := bad.Start()
	if err == nil {
		t.Fatal("precondition: Start must fail for an unknown engine type")
	}
	if !strings.Contains(err.Error(), "create engine") {
		t.Fatalf("Start error = %v, want a create-engine failure (the test must exercise the createEngine path)", err)
	}
	if reopenerStarted(bad.router) {
		t.Error("a Server whose engine creation failed left the settle re-opener running (reopenStop != nil)")
	}
	if n := reopenerGoroutines(); n != 0 {
		t.Errorf("%d settle-re-opener goroutine(s) alive after a failed Start, want 0 (leaked: nothing will ever stop them)", n)
	}

	// Discriminator: the same checks on a server that starts must find it.
	okSrv := New(Config{Engine: Std, AsyncHandlers: true})
	okSrv.GET("/s", noopHandler)
	ln, lnErr := net.Listen("tcp", "127.0.0.1:0")
	if lnErr != nil {
		t.Fatalf("listen: %v", lnErr)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- okSrv.StartWithListenerAndContext(ctx, ln) }()
	deadline := time.Now().Add(10 * time.Second)
	for !reopenerStarted(okSrv.router) && time.Now().Before(deadline) {
		// A Start that returns first never starts the re-opener: report its
		// error rather than the discriminator's (celeris#706).
		select {
		case err := <-done:
			t.Fatalf("discriminator: the server's Start returned %v before the re-opener started", err)
		default:
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !reopenerStarted(okSrv.router) {
		t.Fatal("discriminator: a server that started must have the re-opener running (the leak assertions above would pass vacuously)")
	}
	if n := reopenerGoroutines(); n == 0 {
		t.Fatal("discriminator: no re-opener goroutine found on a started server (the stack scan does not detect it)")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("server did not exit within 30 s of cancel")
	}
	for i := 0; i < 500 && reopenerGoroutines() > 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if n := reopenerGoroutines(); n != 0 {
		t.Errorf("%d settle-re-opener goroutine(s) alive after shutdown, want 0", n)
	}
}

// TestRouteAdaptive_SettleReopenCost MEASURES what a re-open actually costs —
// the third binding review correction on celeris#592. The original doc claimed
// "exactly ONE timed inline run per adaptive route per adaptiveSettleTTL", and
// that is wrong: clearing the settled set opens a gate that stays open until
// the FIRST re-timed run returns and stores `settled` again, so EVERY inline
// run that passes the gate in that window is timed, not just one.
//
// The window is one handler run long, and an inline (non-promoted) handler run
// occupies its engine worker for the whole run, so that worker's next request
// cannot start until the current one has finished — by which time the route
// has re-settled. The per-tick cost is therefore bounded by the number of
// inline handlers running CONCURRENTLY (the engine's worker count on the
// native engines), not by the request rate and not by one.
//
// The rig replicates handler.go's dispatch gate verbatim
// (`rt.adaptiveRoutes[p] && rt.adaptiveLearning(p)` → time the run →
// promoteRouteImmediate / recordInlineRun, handler.go:141-155) on `runners`
// goroutines that never idle — the saturated-worker case, where the cost is
// highest. Timed runs are counted at the gate, so the counts are exact.
//
// Three quantities are measured per case and combined to get the amortized
// figure the doc comment quotes:
//
//	T(K)  timed runs per re-open at K concurrent runners (counted, exact);
//	R     steady-state runs/s with the gate closed, measured with no re-opens;
//	C     the extra cost of one timed run over a settled one (two time.Now()
//	      calls plus recordInlineRun), measured single-threaded.
//
// The real amortized cost of the re-opener is then T(K)·C per route per
// adaptiveSettleTTL, and the fraction of requests that pay the timing is
// T(K)/(R·adaptiveSettleTTL) — neither of which is observable by re-opening in
// a tight loop, so the two rates are measured separately rather than inferred
// from this test's own (artificially fast) re-open cadence.
func TestRouteAdaptive_SettleReopenCost(t *testing.T) {
	// Opt-in, like the other measurement rigs in this tree. CI's race job
	// runs `go test -race -count=1 -timeout=300s` over the root package with
	// NO -short, so a testing.Short() guard would not skip it there: measured
	// at 35 s under -race on 2 cores, against a step that takes 154 s today.
	// It is also a THROUGHPUT measurement, so a shared CI runner is the wrong
	// instrument for it regardless of the cost. Run it with
	// CELERIS_592_COST=1 (see the commit that added it for the numbers).
	if os.Getenv("CELERIS_592_COST") == "" {
		t.Skip("celeris#592 cost measurement: set CELERIS_592_COST=1 to run it (saturates every core for ~35 s under -race)")
	}
	const (
		path      = "/s"
		reopens   = 200
		spacing   = 200 * time.Microsecond // settled operation between re-opens, so runners hit the gate at a random phase
		rateWin   = 300 * time.Millisecond // steady-state throughput window (gate closed)
		overheadN = 300000
	)
	// sink keeps the measured work from being optimised away.
	var sink atomic.Int64
	work := func() { sink.Add(1) }

	newSettled := func(t *testing.T) *router {
		t.Helper()
		s := New(Config{AsyncHandlers: true})
		s.GET(path, noopHandler)
		rt := s.router
		for i := 0; i < adaptiveSettleStreak; i++ {
			rt.recordInlineRun(path, false)
		}
		if rt.adaptiveLearning(path) {
			t.Fatal("precondition: the route must be settled before the measurement")
		}
		return rt
	}

	// C: the extra work one timed run does that a settled run does not.
	// Measured on an already-settled route, so recordInlineRun takes exactly
	// the path a re-timed fast run takes.
	rtC := newSettled(t)
	t0 := time.Now()
	for i := 0; i < overheadN; i++ {
		start := time.Now()
		work()
		dur := time.Since(start)
		rtC.recordInlineRun(path, dur > adaptivePromoteThreshold)
	}
	timedCost := time.Since(t0)
	t0 = time.Now()
	for i := 0; i < overheadN; i++ {
		work()
	}
	baseCost := time.Since(t0)
	perTimedRun := (timedCost - baseCost) / overheadN

	type result struct {
		runners             int
		timed               int64
		maxTimed            int64
		slowRuns            int64
		blockingRuns        int64
		perReopen           float64
		ratePerSec          float64
		timedFracOfRequests float64
		amortizedPerTTL     time.Duration
	}
	var results []result

	for _, runners := range []int{1, 2, 4, 8} {
		rt := newSettled(t)
		var timedRuns, totalRuns, slowRuns, blockingRuns atomic.Int64
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < runners; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					// handler.go:141-155, verbatim.
					if rt.adaptiveRoutes[path] && rt.adaptiveLearning(path) {
						timedRuns.Add(1)
						start := time.Now()
						work()
						dur := time.Since(start)
						if dur > adaptiveBlockingThreshold {
							// Scheduler jitter over 2 ms. This ZEROES the fast
							// streak (promoteRouteImmediate does), so the route
							// then needs adaptiveSettleStreak more fast runs to
							// re-settle and the re-open window stays open for
							// all of them — counted so the bound below is not
							// asserted against a window that a jitter spike,
							// not the mechanism, held open.
							blockingRuns.Add(1)
							rt.promoteRouteImmediate(path)
						} else {
							if dur > adaptivePromoteThreshold {
								slowRuns.Add(1)
							}
							rt.recordInlineRun(path, dur > adaptivePromoteThreshold)
						}
					} else {
						work()
					}
					totalRuns.Add(1)
				}
			}()
		}

		settled := func() bool { _, ok := rt.settled.Load(path); return ok }
		waitSettled := func(what string) {
			deadline := time.Now().Add(30 * time.Second)
			for !settled() {
				if time.Now().After(deadline) {
					close(stop)
					wg.Wait()
					t.Fatalf("runners=%d: %s: the route did not re-settle within 30 s", runners, what)
				}
				runtime.Gosched()
			}
		}
		waitSettled("before the first re-open")

		// R: steady-state throughput with the gate CLOSED — the denominator of
		// the amortized fraction. Measured before any re-open so not a single
		// run in this window is timed.
		rateStart := totalRuns.Load()
		rateT0 := time.Now()
		time.Sleep(rateWin)
		ratePerSec := float64(totalRuns.Load()-rateStart) / time.Since(rateT0).Seconds()
		if timedRuns.Load() != 0 {
			t.Fatalf("runners=%d: %d timed runs before any re-open: the route did not stay settled", runners, timedRuns.Load())
		}

		// T(K): timed runs per re-open, counted exactly at the gate.
		var maxTimed int64
		for i := 0; i < reopens; i++ {
			before := timedRuns.Load()
			rt.reopenSettled()
			waitSettled(fmt.Sprintf("re-open %d", i))
			if d := timedRuns.Load() - before; d > maxTimed {
				maxTimed = d
			}
			time.Sleep(spacing)
		}
		gotTimed := timedRuns.Load()
		close(stop)
		wg.Wait()

		r := result{
			runners:      runners,
			timed:        gotTimed,
			maxTimed:     maxTimed,
			slowRuns:     slowRuns.Load(),
			blockingRuns: blockingRuns.Load(),
			perReopen:    float64(gotTimed) / float64(reopens),
			ratePerSec:   ratePerSec,
		}
		r.amortizedPerTTL = time.Duration(r.perReopen * float64(perTimedRun.Nanoseconds()))
		if ratePerSec > 0 {
			r.timedFracOfRequests = r.perReopen / (ratePerSec * adaptiveSettleTTL.Seconds())
		}
		results = append(results, r)
		t.Logf("MEASURE592 runners=%d reopens=%d timed_runs=%d timed_per_reopen=%.2f max_timed_in_one_reopen=%d "+
			"slow_classified=%d blocking_classified=%d steady_runs_per_s=%.0f per_timed_run_overhead_ns=%d "+
			"amortized_ns_per_route_per_ttl=%d timed_per_1e9_requests=%.1f gomaxprocs=%d",
			r.runners, reopens, r.timed, r.perReopen, r.maxTimed, r.slowRuns, r.blockingRuns, r.ratePerSec,
			perTimedRun.Nanoseconds(), r.amortizedPerTTL.Nanoseconds(), r.timedFracOfRequests*1e9, runtime.GOMAXPROCS(0))
	}

	// Property 1: the count per re-open is bounded by the number of
	// CONCURRENT inline runs, not by the process and not by the request rate.
	// Slack of 1 absorbs the run already past the gate when the settled store
	// lands.
	//
	// A run that scheduler jitter classifies slow zeroes the fast streak
	// (recordInlineRun on the slow branch, or promoteRouteImmediate over 2 ms),
	// and the route then needs adaptiveSettleStreak fast runs to re-settle, so
	// that one window legitimately stays open for ~256 runs — measured at
	// max_timed_in_one_reopen=258 twice in five -race runs at 8 runners on 4
	// CPUs. That is jitter, not the mechanism, so such a case is REPORTED and
	// the bound is not asserted on it. Both classifications are counted: an
	// earlier version of this guard watched only the 300µs branch and missed
	// the 2 ms one, which made the test intermittently fail under -race.
	for _, r := range results {
		if r.slowRuns > 0 || r.blockingRuns > 0 {
			t.Logf("MEASURE592 runners=%d: %d slow / %d blocking jitter classification(s) zeroed the fast streak and held one gate open "+
				"(max_timed_in_one_reopen=%d); the bound is reported, not asserted, for this case",
				r.runners, r.slowRuns, r.blockingRuns, r.maxTimed)
			continue
		}
		if r.perReopen < 1 {
			t.Errorf("runners=%d: %.2f timed runs per re-open, want >= 1: the re-open did not re-time the route at all",
				r.runners, r.perReopen)
		}
		if r.perReopen > float64(r.runners)+1 {
			t.Errorf("runners=%d: %.2f timed runs per re-open, want <= %d+1: the re-open window is not closing on the first re-timed run",
				r.runners, r.perReopen, r.runners)
		}
		if r.maxTimed > int64(r.runners)+1 {
			t.Errorf("runners=%d: %d timed runs in a single re-open, want <= %d+1", r.runners, r.maxTimed, r.runners)
		}
	}
	// Property 2: at the real tick rate it IS amortized away. The bar sits four
	// orders of magnitude above every value observed (~2.4e-7), not next to
	// them, on purpose: the denominator is this rig's own synthetic loop rate,
	// which collapses several-fold under -race or on a loaded box, and a bar at
	// 1e-6 made that an intermittent failure. The concurrency bound above is
	// the load-bearing property; this one only has to catch a re-opener that
	// re-times per REQUEST rather than per tick, which would read ~1.
	for _, r := range results {
		if r.timedFracOfRequests > 1e-4 {
			t.Errorf("runners=%d: %.3g of requests pay the re-timing (%.2f timed runs per re-open at %.0f req/s), want < 1e-4",
				r.runners, r.timedFracOfRequests, r.perReopen, r.ratePerSec)
		}
	}
}

// ---- from adaptive_window_wait_886_test.go ----

// celeris#886: the adaptive learner times a handler's run to find handlers that
// block. An HTTP/2 stream on the worker pool because its connection is over the
// outbound budget blocks in its response write until the peer grants window
// (celeris#893), and that wait is the client's pace, not the handler's: a
// client that reads late must not move a route to async dispatch.
//
// These tests drive the real router adapter through the in-memory HTTP/2
// engine (conn.ProcessH2), so they run on every platform.

// served886 tells when the router adapter has returned from a request, which is
// after the learner has classified the run.
type served886 struct {
	*routerAdapter
	served chan uint32
}

func (h *served886) HandleStream(ctx context.Context, s *stream.Stream) error {
	id := s.ID
	err := h.routerAdapter.HandleStream(ctx, s)
	h.served <- id
	return err
}

// run886 is what the handler under test saw of its own run.
type run886 struct {
	onPool bool
	wrote  time.Duration // how long its response write took
	err    error
}

const (
	hold886 = 50 * time.Millisecond // how long the client waits before it grants window, resets or closes
	body886 = 100_000
)

// ending886 is how the handler's wait for window ends. In all but the first the
// client never sends a WINDOW_UPDATE, for the stream or for the connection.
type ending886 int

const (
	granted886     ending886 = iota // the client grants the window after hold886
	timedOut886                     // the client does nothing: the server's WriteTimeout resets the stream
	clientReset886                  // the client sends RST_STREAM after hold886
	connClosed886                   // the connection closes after hold886
)

// windowRun886 opens a connection whose client sets its stream window to 0
// (SETTINGS_INITIAL_WINDOW_SIZE), fills the connection's outbound budget with
// one response, then asks for path, whose handler sleeps own and writes body886
// bytes: through Context.Blob, or, with streamed, through a StreamWriter. The
// write waits for window until end. It returns once the run has been
// classified, having checked that the run went as end says.
func windowRun886(t *testing.T, path string, streamed bool, own, writeTimeout time.Duration, end ending886) (*router, run886) {
	t.Helper()
	entered := make(chan struct{}, 1)
	ran := make(chan run886, 1)
	payload := make([]byte, body886)
	handler := func(c *Context) error {
		r := run886{onPool: c.stream.RunsOnPool()}
		time.Sleep(own)
		entered <- struct{}{}
		start := time.Now()
		if streamed {
			sw := c.StreamWriter()
			if r.err = sw.WriteHeader(200, [][2]string{{"content-type", "application/octet-stream"}}); r.err == nil {
				_, r.err = sw.Write(payload)
			}
			if r.err == nil {
				r.err = sw.Close()
			}
		} else {
			r.err = c.Blob(200, "application/octet-stream", payload)
		}
		r.wrote = time.Since(start)
		ran <- r
		return nil
	}
	s := New(Config{AsyncHandlers: true})
	s.GET("/fill", func(c *Context) error {
		return c.Blob(200, "application/octet-stream", make([]byte, stream.OutboundBudget))
	}).Sync()
	s.GET("/dl", handler) // inherits the async default: adaptive
	s.NotFound(handler)   // so the unmatched chain is adaptive too

	ra := &routerAdapter{server: s}
	ra.buildUnmatchedChains()
	h := &served886{routerAdapter: ra, served: make(chan uint32, 4)}
	var mu sync.Mutex
	var wire bytes.Buffer // what the server sent
	write := func(b []byte) { mu.Lock(); wire.Write(b); mu.Unlock() }
	st := conn.NewH2State(h, conn.H2Config{WriteTimeout: writeTimeout}, write, nil)
	t.Cleanup(func() { conn.CloseH2(st) })
	send := func(in []byte) {
		t.Helper()
		if err := conn.ProcessH2(context.Background(), in, st, h, write, conn.H2Config{}); err != nil {
			t.Fatal(err)
		}
		st.DrainWriteQueue(write)
	}
	get := func(id uint32, p string) {
		t.Helper()
		send(lateFrames(t, func(fr *http2.Framer, enc *hpack.Encoder, hb *bytes.Buffer) {
			for _, hf := range []hpack.HeaderField{{Name: ":method", Value: "GET"}, {Name: ":scheme", Value: "http"}, {Name: ":authority", Value: "x"}, {Name: ":path", Value: p}} {
				_ = enc.WriteField(hf)
			}
			_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
		}))
	}
	served := func(id uint32) {
		t.Helper()
		select {
		case got := <-h.served:
			if got != id {
				t.Fatalf("stream %d was served, want stream %d", got, id)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("stream %d was not served", id)
		}
	}

	send(append([]byte(http2.ClientPreface), lateFrames(t, func(fr *http2.Framer, _ *hpack.Encoder, _ *bytes.Buffer) {
		_ = fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 0})
	})...))
	get(1, "/fill") // runs inline; all of its body waits for window: the budget is full
	served(1)
	get(3, path) // within the budget no longer: runs on the worker pool
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler under test did not start")
	}
	if end != timedOut886 {
		time.Sleep(hold886)
	}
	switch end {
	case granted886:
		send(lateFrames(t, func(fr *http2.Framer, _ *hpack.Encoder, _ *bytes.Buffer) {
			_ = fr.WriteWindowUpdate(3, 2*body886)
			_ = fr.WriteWindowUpdate(0, 2*body886)
		}))
	case clientReset886:
		send(lateFrames(t, func(fr *http2.Framer, _ *hpack.Encoder, _ *bytes.Buffer) {
			_ = fr.WriteRSTStream(3, http2.ErrCodeCancel)
		}))
	case connClosed886:
		conn.CloseH2(st)
	}
	var r run886
	select {
	case r = <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler under test did not return: its write is still waiting")
	}
	served(3)
	st.DrainWriteQueue(write)
	if !r.onPool {
		t.Fatal("the handler ran on the event loop, not on the worker pool: the test did not set up a write that waits")
	}
	if r.wrote < hold886/2 {
		t.Fatalf("the write took %v: it did not wait for the window", r.wrote)
	}
	mu.Lock()
	sent := append([]byte(nil), wire.Bytes()...)
	mu.Unlock()
	data, reset := 0, false
	for _, f := range lateParse(t, sent) {
		if f.stream != 3 {
			continue
		}
		data += len(f.data)
		reset = reset || f.typ == http2.FrameRSTStream
	}
	switch end {
	case granted886:
		if r.err != nil || data != body886 {
			t.Fatalf("the write returned %v and %d of %d body bytes were sent, want all of them", r.err, data, body886)
		}
		return s.router, r
	case timedOut886:
		if !errors.Is(r.err, os.ErrDeadlineExceeded) || !reset {
			t.Fatalf("the write returned %v, RST_STREAM sent %v; want the WriteTimeout reset", r.err, reset)
		}
	default:
		// A whole response whose stream the client gave up returns nil, a
		// StreamWriter's Write the stream's context error.
		if streamed && r.err == nil {
			t.Fatal("the StreamWriter's write returned nil on a stream that is gone")
		}
	}
	if data != 0 {
		t.Fatalf("%d body bytes were sent to a client that granted no window", data)
	}
	return s.router, r
}

// TestWindowWaitDoesNotPromote886: a handler that does no blocking work of its
// own and whose response write waits 50 ms for the client's window is not
// promoted: not an adaptive route, not the unmatched chain, whether it writes
// the response whole or through a StreamWriter, with a WriteTimeout and
// without one.
func TestWindowWaitDoesNotPromote886(t *testing.T) {
	for _, tc := range []struct {
		name         string
		path, key    string
		streamed     bool
		writeTimeout time.Duration
	}{
		{"route/whole", "/dl", "/dl", false, 5 * time.Second},
		{"route/streamwriter", "/dl", "/dl", true, 5 * time.Second},
		{"route/whole/no-write-timeout", "/dl", "/dl", false, 0},
		{"route/streamwriter/no-write-timeout", "/dl", "/dl", true, 0},
		{"unmatched/whole", "/nope", unmatchedAdaptiveKey, false, 5 * time.Second},
		{"unmatched/streamwriter", "/nope", unmatchedAdaptiveKey, true, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The handler's own time is held against 2 ms, which a loaded runner
			// can spend on scheduling alone: only a promotion on every attempt
			// fails.
			for attempt := 1; ; attempt++ {
				rt, r := windowRun886(t, tc.path, tc.streamed, 0, tc.writeTimeout, granted886)
				if !rt.isPromoted(tc.key) {
					if rt.routeAsync("GET", tc.path) {
						t.Errorf("routeAsync(GET %s) = true, want false", tc.path)
					}
					return
				}
				if attempt == 5 {
					t.Fatalf("promoted on each of %d attempts: the %v the write waited for the client's window counted as the handler's own time", attempt, r.wrote)
				}
				t.Logf("attempt %d: promoted (write waited %v); retrying", attempt, r.wrote)
			}
		})
	}
}

// TestNeverGrantingClientDoesNotPromote886: a client can withhold window on
// purpose. It sets its stream window to 0 and never sends a WINDOW_UPDATE, so
// the write ends only when the server's WriteTimeout resets the stream, or when
// the client resets it or its connection closes, which is all that ends it
// without a WriteTimeout. None of these promotes the route, or the unmatched
// chain.
func TestNeverGrantingClientDoesNotPromote886(t *testing.T) {
	const short, long = 300 * time.Millisecond, 5 * time.Second
	for _, tc := range []struct {
		name         string
		path, key    string
		streamed     bool
		writeTimeout time.Duration
		end          ending886
	}{
		{"write-timeout/route/whole", "/dl", "/dl", false, short, timedOut886},
		{"write-timeout/route/streamwriter", "/dl", "/dl", true, short, timedOut886},
		{"write-timeout/unmatched/whole", "/nope", unmatchedAdaptiveKey, false, short, timedOut886},
		{"client-reset/route/whole", "/dl", "/dl", false, long, clientReset886},
		{"client-reset/route/streamwriter", "/dl", "/dl", true, long, clientReset886},
		{"client-reset/unmatched/whole", "/nope", unmatchedAdaptiveKey, false, long, clientReset886},
		{"client-reset/route/whole/no-write-timeout", "/dl", "/dl", false, 0, clientReset886},
		{"client-reset/route/streamwriter/no-write-timeout", "/dl", "/dl", true, 0, clientReset886},
		{"conn-close/route/whole/no-write-timeout", "/dl", "/dl", false, 0, connClosed886},
		{"conn-close/route/streamwriter/no-write-timeout", "/dl", "/dl", true, 0, connClosed886},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Retried as in TestWindowWaitDoesNotPromote886.
			for attempt := 1; ; attempt++ {
				rt, r := windowRun886(t, tc.path, tc.streamed, 0, tc.writeTimeout, tc.end)
				if !rt.isPromoted(tc.key) {
					if rt.routeAsync("GET", tc.path) {
						t.Errorf("routeAsync(GET %s) = true, want false", tc.path)
					}
					return
				}
				if attempt == 5 {
					t.Fatalf("promoted on each of %d attempts: the %v the write waited for window that never came counted as the handler's own time", attempt, r.wrote)
				}
				t.Logf("attempt %d: promoted (write waited %v); retrying", attempt, r.wrote)
			}
		})
	}
}

// TestOwnBlockingStillPromotesWithWindowWait886: only the wait for window is
// left out. A handler that blocks 20 ms on its own, and then waits for window,
// is promoted on that run (20 ms: over unmatchedImmediateThreshold too).
func TestOwnBlockingStillPromotesWithWindowWait886(t *testing.T) {
	for _, tc := range []struct {
		name      string
		path, key string
		streamed  bool
	}{
		{"route/whole", "/dl", "/dl", false},
		{"route/streamwriter", "/dl", "/dl", true},
		{"unmatched/whole", "/nope", unmatchedAdaptiveKey, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, _ := windowRun886(t, tc.path, tc.streamed, 20*time.Millisecond, 5*time.Second, granted886)
			if !rt.isPromoted(tc.key) {
				t.Error("not promoted after a run that blocked 20 ms on its own")
			}
		})
	}
}

// ---- from async_default_engine_1376_test.go ----

// Server.AsyncHandlers resolves an unset Config.Engine to the engine Start runs
// (Adaptive on Linux, Std elsewhere): a default-engine server that has async
// handlers reports true, one that has none reports false (celeris#1376).
func TestAsyncHandlersUnsetEngine1376(t *testing.T) {
	if New(Config{}).AsyncHandlers() {
		t.Error("default engine, no async handler: AsyncHandlers() = true, want false")
	}
	if !New(Config{AsyncHandlers: true}).AsyncHandlers() {
		t.Error("default engine, Config.AsyncHandlers: AsyncHandlers() = false, want true")
	}
	s := New(Config{})
	s.GET("/x", noopHandler).Async()
	if !s.AsyncHandlers() {
		t.Error("default engine, one .Async() route: AsyncHandlers() = false, want true")
	}
}

// ---- from async_improvements_test.go ----

// --- #1: Server.AsyncHandlers() reports the EFFECTIVE async state ---------

// TestAsyncHandlersEffective_PerRouteAsync verifies the driver-footgun fix: a
// server with Config.AsyncHandlers=false but a .Async() route reports
// AsyncHandlers()==true, so a WithEngine driver picks its netpoll fast path
// under the recommended per-route-async idiom (instead of the slow mini-loop).
func TestAsyncHandlersEffective_PerRouteAsync(t *testing.T) {
	s := New(Config{Engine: Std, AsyncHandlers: false})
	if s.AsyncHandlers() {
		t.Fatal("no async routes + AsyncHandlers=false must report false")
	}
	s.GET("/db", noopHandler).Async()
	if !s.AsyncHandlers() {
		t.Fatal("a .Async() route must make AsyncHandlers() effective-true (driver fast path)")
	}
}

// TestAsyncHandlersEffective_ServerDefault verifies the server-level flag alone
// still reports true (unchanged behavior).
func TestAsyncHandlersEffective_ServerDefault(t *testing.T) {
	s := New(Config{Engine: Std, AsyncHandlers: true})
	if !s.AsyncHandlers() {
		t.Fatal("AsyncHandlers=true must report true")
	}
}

// TestAsyncHandlersEffective_GroupAsync verifies a group-level .Async() route
// also flips the effective state.
func TestAsyncHandlersEffective_GroupAsync(t *testing.T) {
	s := New(Config{Engine: Std, AsyncHandlers: false})
	api := s.Group("/api").Async()
	api.GET("/x", noopHandler)
	if !s.AsyncHandlers() {
		t.Fatal("a group .Async() route must make AsyncHandlers() effective-true")
	}
}

// --- #4: .UsesDriver() is an intent-revealing alias for .Async() ----------

func TestUsesDriver(t *testing.T) {
	s := New(Config{Engine: Std, AsyncHandlers: false})
	s.GET("/cache/:key", noopHandler).UsesDriver()
	if !s.router.routeAsync("GET", "/cache/anything") {
		t.Fatal(".UsesDriver() must resolve hard-async")
	}
	if s.router.adaptiveRoutes["/cache/:key"] {
		t.Fatal(".UsesDriver() (== .Async()) must not be adaptive")
	}
	if !s.AsyncHandlers() {
		t.Fatal(".UsesDriver() must make AsyncHandlers() effective-true")
	}
}

// --- #3: immediate promotion of an unambiguously-blocking inline run -------

// TestAdaptiveBlockingThresholdConst guards the threshold ordering: the
// immediate-promote bar must sit above the slow bar so the streak path still
// owns the borderline band.
func TestAdaptiveBlockingThresholdConst(t *testing.T) {
	if adaptiveBlockingThreshold <= adaptivePromoteThreshold {
		t.Fatalf("blocking threshold %v must exceed slow threshold %v",
			adaptiveBlockingThreshold, adaptivePromoteThreshold)
	}
}

// TestPromoteRouteImmediate verifies a single unambiguously-blocking inline run
// promotes the route immediately (no adaptivePromoteStreak wait), so a
// forgotten-async blocking handler stalls a worker for at most one request.
func TestPromoteRouteImmediate(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/slow", noopHandler) // inherits default → adaptive
	r := s.router
	if !r.adaptiveRoutes["/slow"] {
		t.Fatal("/slow should be adaptive under AsyncHandlers=true")
	}
	if r.isPromoted("/slow") {
		t.Fatal("must not be promoted before any blocking run")
	}
	r.promoteRouteImmediate("/slow") // one >adaptiveBlockingThreshold run
	if !r.isPromoted("/slow") {
		t.Fatal("a single blocking inline run must promote immediately")
	}
	if !r.routeAsync("GET", "/slow") {
		t.Fatal("a promoted route must resolve async")
	}
}

// TestPromoteImmediate_ClearsFastStreak verifies the immediate promotion clears
// any accumulated fast streak so the route cannot wrongly settle on stale fast
// runs after the promotion TTL expires.
func TestPromoteImmediate_ClearsFastStreak(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/slow", noopHandler)
	r := s.router
	for i := 0; i < 10; i++ {
		r.recordInlineRun("/slow", false) // accumulate fast runs
	}
	r.promoteRouteImmediate("/slow")
	if !r.isPromoted("/slow") {
		t.Fatal("must be promoted")
	}
	if v, ok := r.fastStreak.Load("/slow"); ok {
		if got := v.(*atomic.Int32).Load(); got != 0 {
			t.Fatalf("fast streak must be cleared on immediate promote, got %d", got)
		}
	}
}

// TestStreakStillRequiresEight verifies the slow-streak path is unchanged: a
// borderline-slow (300µs–2ms) route still needs adaptivePromoteStreak runs.
func TestStreakStillRequiresEight(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/borderline", noopHandler)
	r := s.router
	for i := 0; i < adaptivePromoteStreak-1; i++ {
		r.recordInlineRun("/borderline", true)
	}
	if r.isPromoted("/borderline") {
		t.Fatalf("must not promote before %d consecutive slow runs", adaptivePromoteStreak)
	}
	r.recordInlineRun("/borderline", true) // the 8th
	if !r.isPromoted("/borderline") {
		t.Fatalf("must promote on the %dth consecutive slow run", adaptivePromoteStreak)
	}
}

// ---- from router_async_query_857_test.go ----

// celeris#857: the H1 engines hand RouteAsync the request target as it came off
// the wire, query string included (internal/conn/h1.go: state.req.Path), while
// the router is keyed by path alone and Context.extractRequestInfo cuts the
// target at the first '?'. routerAdapter.RouteAsync must cut it the same way, or
// an Async route requested with a query string is never promoted to the
// dispatch goroutine.
func TestRouterAdapterRouteAsyncIgnoresQuery857(t *testing.T) {
	s := New(Config{})
	s.GET("/x", noopHandler).Async()
	s.GET("/u/:id", noopHandler).Async()
	s.GET("/sync", noopHandler)
	s.GET("/only-get", noopHandler).Async()
	s.Handle("PURGE", "/cache", noopHandler).Async()
	a := &routerAdapter{server: s}

	for _, tc := range []struct {
		name, method, target string
		want                 bool
	}{
		{"static no query", "GET", "/x", true},
		{"static with query", "GET", "/x?keys=10", true},
		{"static empty query", "GET", "/x?", true},
		{"static query holding a slash", "GET", "/x?next=/sync&a=b", true},
		{"static query holding a second ?", "GET", "/x?a=?b", true},
		{"param no query", "GET", "/u/7", true},
		{"param with query", "GET", "/u/7?limit=50", true},
		{"param with a slash in the query", "GET", "/u/7?next=/a/b", true},
		{"sync with query", "GET", "/sync?a=1", false},
		{"sync no query", "GET", "/sync", false},
		{"unmatched no query", "GET", "/missing", false},
		{"unmatched with query", "GET", "/missing?a=1", false},
		{"query only names another route", "GET", "/sync?x=/x", false},
		{"HEAD as GET no query", "HEAD", "/only-get", true},
		{"HEAD as GET with query", "HEAD", "/only-get?a=1", true},
		{"HEAD as GET sync with query", "HEAD", "/sync?a=1", false},
		{"custom method no query", "PURGE", "/cache", true},
		{"custom method with query", "PURGE", "/cache?a=1", true},
		{"wrong method with query", "POST", "/x?a=1", false},
	} {
		if got := a.RouteAsync(tc.method, tc.target); got != tc.want {
			t.Errorf("%s: RouteAsync(%q, %q) = %v, want %v", tc.name, tc.method, tc.target, got, tc.want)
		}
	}
}

// An adaptive route (server default AsyncHandlers) that has been promoted is
// found through its query string too: the adaptive key is the route pattern.
func TestRouterAdapterRouteAsyncAdaptiveIgnoresQuery857(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/ad", noopHandler)
	a := &routerAdapter{server: s}
	if a.RouteAsync("GET", "/ad?a=1") {
		t.Fatal("an adaptive route starts inline, with or without a query")
	}
	s.router.promoteRoute("/ad")
	if !a.RouteAsync("GET", "/ad") || !a.RouteAsync("GET", "/ad?a=1") {
		t.Fatal("a promoted adaptive route must resolve async with and without a query")
	}
}

// ---- from router_async_test.go ----

func noopHandler(_ *Context) error { return nil }

// TestRouteAsync_ServerDefaultSync verifies routes inherit a sync server
// default (Config.AsyncHandlers=false) when not overridden.
func TestRouteAsync_ServerDefaultSync(t *testing.T) {
	s := New(Config{AsyncHandlers: false})
	s.GET("/ping", noopHandler)
	if s.router.routeAsync("GET", "/ping") {
		t.Fatal("route should inherit sync server default")
	}
	if s.router.hasAsyncRoutes() {
		t.Fatal("hasAsyncRoutes should be false on a pure-sync server")
	}
}

// TestRouteAsync_ServerDefaultAdaptive verifies the celeris#356 contract: a
// route that inherits the AsyncHandlers=true default (not an explicit .Async())
// is ADAPTIVE — it starts INLINE (routeAsync=false, the ring-batched fast path)
// and is promoted to async only after a blocking inline run. hasAsyncRoutes
// stays true because adaptive routes may promote and need the async infra.
func TestRouteAsync_ServerDefaultAdaptive(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/ping", noopHandler)
	if s.router.routeAsync("GET", "/ping") {
		t.Fatal("adaptive route should start INLINE (not async) until it blocks")
	}
	if !s.router.adaptiveRoutes["/ping"] {
		t.Fatal("/ping should be registered adaptive under AsyncHandlers=true")
	}
	if !s.router.hasAsyncRoutes() {
		t.Fatal("hasAsyncRoutes should be true (adaptive routes may promote)")
	}
	// A blocking inline run promotes the route; it then resolves async.
	s.router.promoteRoute("/ping")
	if !s.router.routeAsync("GET", "/ping") {
		t.Fatal("after promotion the adaptive route should resolve async")
	}
}

// TestRouteAsync_RouteOverrideOn forces a single route async on an
// otherwise-sync server.
func TestRouteAsync_RouteOverrideOn(t *testing.T) {
	s := New(Config{AsyncHandlers: false})
	s.GET("/cpu", noopHandler)
	s.GET("/db", noopHandler).Async()
	if s.router.routeAsync("GET", "/cpu") {
		t.Fatal("/cpu should stay sync")
	}
	if !s.router.routeAsync("GET", "/db") {
		t.Fatal("/db should be async via Route.Async()")
	}
	if !s.router.hasAsyncRoutes() {
		t.Fatal("hasAsyncRoutes should be true once a route opts in")
	}
}

// TestRouteAsync_RouteOverrideOff verifies that on an async-default server, an
// inherited route is adaptive (inline-first, celeris#356) while an explicit
// .Sync() route is hard-sync and never adaptive.
func TestRouteAsync_RouteOverrideOff(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/db", noopHandler)            // inherits default → adaptive
	s.GET("/cached", noopHandler).Sync() // explicit sync → never adaptive
	if s.router.routeAsync("GET", "/db") {
		t.Fatal("/db inherits the async default → adaptive, starts inline")
	}
	if !s.router.adaptiveRoutes["/db"] {
		t.Fatal("/db should be adaptive")
	}
	if s.router.routeAsync("GET", "/cached") {
		t.Fatal("/cached should be forced sync via Sync()")
	}
	if s.router.adaptiveRoutes["/cached"] {
		t.Fatal("/cached is explicitly sync → must not be adaptive")
	}
}

// TestRouteAsync_ExplicitAsyncOptsOutOfAdaptive is the celeris#356
// no-regression guard for blocking handlers. A route explicitly marked
// .Async() on an async-default server (exactly how the probatorium driver
// routes — /cache, /db, /mc — register) must be hard-async, NOT adaptive:
// it must never enter the inline-first window, so a blocking handler never
// runs inline and stalls a worker. This is what makes #356 safe to ship
// without a driver-backend regression: trivial routes inherit (adaptive →
// inline win) while explicitly-async blocking routes stay always-async.
func TestRouteAsync_ExplicitAsyncOptsOutOfAdaptive(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/cache/:key", noopHandler).Async() // blocking driver route
	if s.router.adaptiveRoutes["/cache/:key"] {
		t.Fatal("explicit .Async() route must be removed from the adaptive set")
	}
	if _, promoted := s.router.promoted.Load("/cache/:key"); promoted {
		t.Fatal("explicit .Async() route must carry no promotion state")
	}
	if !s.router.routeAsync("GET", "/cache/42") {
		t.Fatal("explicit .Async() route must resolve hard-async (never inline)")
	}
}

// TestRouteAsync_GroupInherit verifies group-level Async applies to its
// routes.
func TestRouteAsync_GroupInherit(t *testing.T) {
	s := New(Config{AsyncHandlers: false})
	api := s.Group("/api").Async()
	api.GET("/products", noopHandler)
	if !s.router.routeAsync("GET", "/api/products") {
		t.Fatal("/api/products should be async via group default")
	}
	// A top-level route stays sync.
	s.GET("/ping", noopHandler)
	if s.router.routeAsync("GET", "/ping") {
		t.Fatal("/ping should stay sync (server default)")
	}
}

// TestRouteAsync_RouteOverridesGroup verifies most-specific-wins: a route
// override beats the group default.
func TestRouteAsync_RouteOverridesGroup(t *testing.T) {
	s := New(Config{AsyncHandlers: false})
	api := s.Group("/api").Async()
	api.GET("/products", noopHandler)      // async (group)
	api.GET("/cached", noopHandler).Sync() // sync (route override)
	if !s.router.routeAsync("GET", "/api/products") {
		t.Fatal("/api/products should be async (group)")
	}
	if s.router.routeAsync("GET", "/api/cached") {
		t.Fatal("/api/cached should be sync (route override beats group)")
	}
}

// TestRouteAsync_SubGroupInherit verifies a sub-group inherits its
// parent's async setting and can override it.
func TestRouteAsync_SubGroupInherit(t *testing.T) {
	s := New(Config{AsyncHandlers: false})
	api := s.Group("/api").Async()
	v1 := api.Group("/v1")        // inherits async
	v2 := api.Group("/v2").Sync() // overrides to sync
	v1.GET("/a", noopHandler)
	v2.GET("/b", noopHandler)
	if !s.router.routeAsync("GET", "/api/v1/a") {
		t.Fatal("/api/v1/a should inherit async from parent group")
	}
	if s.router.routeAsync("GET", "/api/v2/b") {
		t.Fatal("/api/v2/b should be sync (sub-group override)")
	}
}

// TestRouteAsync_ParamRoute verifies the resolver walks the tree (not just
// the static map) for parameterised routes.
func TestRouteAsync_ParamRoute(t *testing.T) {
	s := New(Config{AsyncHandlers: false})
	s.GET("/users/:id", noopHandler).Async()
	if !s.router.routeAsync("GET", "/users/42") {
		t.Fatal("/users/:id should resolve async via the tree walk")
	}
}

// TestRouteAsync_Count verifies asyncRouteCount tracks toggles correctly,
// including Route.Async flipping a route off and on.
func TestRouteAsync_Count(t *testing.T) {
	s := New(Config{AsyncHandlers: false})
	r1 := s.GET("/a", noopHandler).Async()
	s.GET("/b", noopHandler).Async()
	if s.router.asyncRouteCount != 2 {
		t.Fatalf("asyncRouteCount = %d, want 2", s.router.asyncRouteCount)
	}
	// Flip /a back to sync — count should drop to 1.
	r1.Sync()
	if s.router.asyncRouteCount != 1 {
		t.Fatalf("asyncRouteCount = %d, want 1 after flipping /a sync", s.router.asyncRouteCount)
	}
	if !s.router.hasAsyncRoutes() {
		t.Fatal("still one async route (/b)")
	}
	// Flip /a async again — back to 2 (idempotent toggle accounting).
	r1.Async()
	if s.router.asyncRouteCount != 2 {
		t.Fatalf("asyncRouteCount = %d, want 2 after re-flipping /a async", s.router.asyncRouteCount)
	}
}

// TestRouteAsync_Unmatched verifies the resolver returns false (sync) for
// paths with no registered route.
func TestRouteAsync_Unmatched(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/known", noopHandler)
	if s.router.routeAsync("GET", "/unknown") {
		t.Fatal("unmatched path should resolve sync (no async dispatch for 404)")
	}
}

// TestRouteAsync_ResolverInterface verifies the routerAdapter exposes the
// resolver the H2 processor relies on.
func TestRouteAsync_ResolverInterface(t *testing.T) {
	s := New(Config{AsyncHandlers: false})
	s.GET("/db", noopHandler).Async()
	var ra stream.AsyncRouteResolver = &routerAdapter{server: s}
	if !ra.RouteAsync("GET", "/db") {
		t.Fatal("adapter RouteAsync should report /db async")
	}
	if ra.RouteAsync("GET", "/missing") {
		t.Fatal("adapter RouteAsync should report unmatched sync")
	}
}

// TestRouteAsync_AdaptiveHysteresis verifies celeris#356 promotion hysteresis:
// a single slow inline run (cold start / GC) must NOT promote a route, but
// adaptivePromoteStreak consecutive slow runs (a genuinely-blocking handler)
// must. A fast run resets the streak.
func TestRouteAsync_AdaptiveHysteresis(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/h", noopHandler)
	rt := s.router
	// One slow outlier, then a fast run → no promotion.
	rt.recordInlineRun("/h", true)
	rt.recordInlineRun("/h", false)
	if rt.routeAsync("GET", "/h") {
		t.Fatal("a single slow run must not promote (cold-start hysteresis)")
	}
	// Sustained slowness (blocking handler) → promotion after the streak.
	for i := 0; i < adaptivePromoteStreak; i++ {
		rt.recordInlineRun("/h", true)
	}
	if !rt.routeAsync("GET", "/h") {
		t.Fatalf("%d consecutive slow runs must promote to async", adaptivePromoteStreak)
	}
}

// TestRouteAsync_AdaptiveSettles verifies celeris#361: a route fast on
// adaptiveSettleStreak CONSECUTIVE inline runs SETTLES (leaves the timed
// learning path so the hot loop stops paying two time.Now() per request), and a
// slow run before the streak completes resets it. A settled route still runs
// inline (not async).
func TestRouteAsync_AdaptiveSettles(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	route := s.GET("/s", noopHandler)
	rt := s.router

	// One short of the streak → still learning.
	for i := 0; i < adaptiveSettleStreak-1; i++ {
		rt.recordInlineRun("/s", false)
	}
	if !rt.adaptiveLearning("/s") {
		t.Fatal("route must still be learning before the settle streak completes")
	}

	// A slow run resets the fast streak; the next near-full run must NOT settle.
	rt.recordInlineRun("/s", true)
	for i := 0; i < adaptiveSettleStreak-1; i++ {
		rt.recordInlineRun("/s", false)
	}
	if !rt.adaptiveLearning("/s") {
		t.Fatal("a slow run must reset the fast streak — route not settled yet")
	}

	// One more fast run completes the streak → settle.
	rt.recordInlineRun("/s", false)
	if rt.adaptiveLearning("/s") {
		t.Fatalf("route must settle after %d consecutive fast runs", adaptiveSettleStreak)
	}
	if rt.routeAsync("GET", "/s") {
		t.Fatal("a settled route runs INLINE, not async")
	}

	// An explicit override clears the settled state (setAsync).
	route.Sync()
	if _, settled := rt.settled.Load("/s"); settled {
		t.Fatal("explicit .Sync() must clear the settled state")
	}
}

// nowNano (router.go) is a package var so the adaptive promotion TTL
// (celeris#364) can be driven deterministically from tests. ASSIGNING to it
// from a test is a data race whenever an engine is serving: the event-loop
// goroutines read it through router.isPromoted -> adaptivePromoted ->
// routeAsync on every request for a promoted route. celeris#620: the
// celeris#592 rig restored the clock from a t.Fatalf's runtime.Goexit while
// its epoll loop was still up, so EVERY failure of that test also reported a
// WARNING: DATA RACE and the real diagnosis had to be dug out from under it.
//
// The fix is structural rather than a rule about cleanup ordering, because a
// rule only holds until the next test forgets it: the indirection is installed
// exactly ONCE, in this init, before any test has had the chance to start a
// server, and stubbing after that only flips atomics. nowNano itself is never
// written again for the life of the test binary, so no call site — this rig
// or any future one — can reintroduce the write that raced.
//
// Cost is one atomic.Bool load per nowNano call, in the test binary only
// (this file is _test.go), on a path that already only runs for routes in the
// promoted set.
var (
	realNowNano  = nowNano
	stubbedNow   atomic.Int64
	stubbedNowOn atomic.Bool
)

func init() {
	nowNano = func() int64 {
		if stubbedNowOn.Load() {
			return stubbedNow.Load()
		}
		return realNowNano()
	}
}

// stubNowNano freezes the adaptive clock for the rest of t and returns the
// frozen value for the test to Store/Add. It is released by a t.Cleanup, which
// runs after every deferred call in the test body and after every cleanup
// registered later — so a server the test starts is shut down first even
// though the release is now race-free either way. Stubs do not nest: a second
// concurrent stub would silently steal the first one's clock.
func stubNowNano(t *testing.T) *atomic.Int64 {
	t.Helper()
	if !stubbedNowOn.CompareAndSwap(false, true) {
		t.Fatal("the adaptive clock is already stubbed (stubNowNano does not nest)")
	}
	stubbedNow.Store(0)
	t.Cleanup(func() { stubbedNowOn.Store(false) })
	return &stubbedNow
}

// TestRouteAsync_PromotionExpires verifies celeris#364: promotion is reversible.
// A route promoted by a transient spike must de-promote after adaptivePromoteTTL
// and run inline again, and the de-promotion must reset the slow streak so a
// single later slow run does not immediately re-promote.
func TestRouteAsync_PromotionExpires(t *testing.T) {
	clock := stubNowNano(t)

	s := New(Config{AsyncHandlers: true})
	s.GET("/d", noopHandler)
	rt := s.router

	for i := 0; i < adaptivePromoteStreak; i++ {
		rt.recordInlineRun("/d", true)
	}
	if !rt.routeAsync("GET", "/d") {
		t.Fatal("expected promotion after the slow streak")
	}

	// Within the TTL → still promoted.
	clock.Add(int64(adaptivePromoteTTL) - 1)
	if !rt.routeAsync("GET", "/d") {
		t.Fatal("promotion must persist within the TTL")
	}

	// Past the TTL → de-promoted, route runs inline again.
	clock.Add(2)
	if rt.routeAsync("GET", "/d") {
		t.Fatal("promotion must expire after the TTL (route runs inline again)")
	}
	if _, ok := rt.promoted.Load("/d"); ok {
		t.Fatal("expired promotion must be removed from the promoted set")
	}

	// The slow streak was reset: one slow run must NOT immediately re-promote.
	rt.recordInlineRun("/d", true)
	if rt.routeAsync("GET", "/d") {
		t.Fatal("de-promotion must reset the slow streak (one slow run must not re-promote)")
	}
}

// TestRouteAsync_DePromotedRouteCanSettle verifies that after a falsely-promoted
// route de-promotes, sustained fast runs SETTLE it (proven non-blocking, inline
// forever) — i.e. re-evaluation works end to end.
func TestRouteAsync_DePromotedRouteCanSettle(t *testing.T) {
	clock := stubNowNano(t)

	s := New(Config{AsyncHandlers: true})
	s.GET("/d", noopHandler)
	rt := s.router

	for i := 0; i < adaptivePromoteStreak; i++ {
		rt.recordInlineRun("/d", true)
	}
	clock.Add(int64(adaptivePromoteTTL) + 1)
	if rt.routeAsync("GET", "/d") {
		t.Fatal("expected de-promotion at expiry")
	}

	for i := 0; i < adaptiveSettleStreak; i++ {
		rt.recordInlineRun("/d", false)
	}
	if rt.adaptiveLearning("/d") {
		t.Fatal("a de-promoted route that runs fast must settle (inline forever)")
	}
	if rt.routeAsync("GET", "/d") {
		t.Fatal("a settled route runs inline, not async")
	}
}

// TestRouteAsync_RePromotesAfterExpiryWhenBlocking verifies a genuinely-blocking
// adaptive route re-promotes after the TTL re-evaluation — de-promotion must not
// pin a blocking handler to the inline path.
func TestRouteAsync_RePromotesAfterExpiryWhenBlocking(t *testing.T) {
	clock := stubNowNano(t)

	s := New(Config{AsyncHandlers: true})
	s.GET("/b", noopHandler)
	rt := s.router

	for i := 0; i < adaptivePromoteStreak; i++ {
		rt.recordInlineRun("/b", true)
	}
	clock.Add(int64(adaptivePromoteTTL) + 1)
	if rt.routeAsync("GET", "/b") {
		t.Fatal("expected de-promotion at expiry")
	}

	// Still blocking → re-promotes after a fresh streak.
	for i := 0; i < adaptivePromoteStreak; i++ {
		rt.recordInlineRun("/b", true)
	}
	if !rt.routeAsync("GET", "/b") {
		t.Fatal("a still-blocking route must re-promote after expiry")
	}
}

// ---- from router_promoted_stamp_test.go ----

// nowNanoWindow is a hook run inside nowNano, which isPromoted calls between
// loading a route's stamp and deleting it: the one place a promotion from
// another loop can land in that window, without a goroutine race to hope for.
// Test-only: a single atomic load per nowNano call in the test binary.
var nowNanoWindow atomic.Pointer[func()]

func init() {
	prev := nowNano
	nowNano = func() int64 {
		if h := nowNanoWindow.Load(); h != nil {
			(*h)()
		}
		return prev()
	}
}

// TestIsPromotedKeepsAPromotionStoredMeanwhile: isPromoted drops an expired
// stamp, and a promotion stored after the stamp was read must survive that.
// A plain Delete erased the fresh stamp, so the route read un-promoted at
// once and every conn following it back to inline (celeris#364) reverted
// early, and a conn could revert twice inside one TTL.
func TestIsPromotedKeepsAPromotionStoredMeanwhile(t *testing.T) {
	now := stubNowNano(t)
	now.Store(1_000_000_000_000)

	s := New(Config{AsyncHandlers: true})
	s.GET("/a", func(c *Context) error { return c.String(http.StatusOK, "ok") })
	s.router.promoteRoute("/a")
	if !s.router.isPromoted("/a") {
		t.Fatal("a route promoted just now must read promoted")
	}

	// Past the TTL: the stamp read below is expired. While isPromoted reads the
	// clock to find that out, the route is promoted again (a slow run on
	// another loop), at the stepped time.
	now.Add(int64(adaptivePromoteTTL) + int64(time.Second))
	var fired atomic.Bool
	hook := func() {
		if fired.CompareAndSwap(false, true) {
			s.router.promoteRoute("/a")
		}
	}
	nowNanoWindow.Store(&hook)
	t.Cleanup(func() { nowNanoWindow.Store(nil) })

	if s.router.isPromoted("/a") {
		t.Fatal("the stamp isPromoted read was past the TTL: it must report un-promoted")
	}
	nowNanoWindow.Store(nil)
	if !fired.Load() {
		t.Fatal("the hook did not run inside isPromoted: the window was not exercised")
	}
	if !s.router.isPromoted("/a") {
		t.Fatal("the promotion stored while isPromoted ran was erased by its delete: the route reads un-promoted")
	}
}

// BenchmarkRouterAdapterRouteAsyncPromoted364 is the per-request cost the conn
// revert adds on a promoted conn (celeris#364): one RouteAsync, which for an
// adaptive route that is promoted reads its stamp and the clock. "explicit" is
// a route marked .Async(), which never reverts and pays the same call.
func BenchmarkRouterAdapterRouteAsyncPromoted364(b *testing.B) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/slow", noopHandler)
	s.GET("/explicit", noopHandler).Async()
	s.router.promoteRoute("/slow")
	a := &routerAdapter{server: s}
	for _, tc := range []struct{ name, target string }{
		{"adaptive_promoted", "/slow"},
		{"explicit", "/explicit"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var r bool
			for i := 0; i < b.N; i++ {
				if i&0xffff == 0 {
					s.router.promoteRoute("/slow") // the real clock runs: keep the stamp inside the TTL
				}
				r = a.RouteAsync("GET", tc.target)
			}
			routeAsyncSink857 = r
		})
	}
}
