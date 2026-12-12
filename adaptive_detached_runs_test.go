package celeris

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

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
