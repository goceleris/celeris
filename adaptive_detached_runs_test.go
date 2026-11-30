package celeris

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// A run that ends in an upgrade or a detach (a WebSocket upgrade, an SSE
// stream) is not an unambiguous blocking run. Its timed window is the upgrade
// request: the 101 or the headers, the detach, the goroutine spawn. On a
// loaded host, with many connections upgrading at once, that window measures
// the request thread waiting for a CPU, not a blocking handler, and the
// connection can never leave the dispatch goroutine a promotion sends it to
// (a detached connection never reverts). So a detached run does not promote
// the route on the strength of one run over adaptiveBlockingThreshold; it
// still counts in the consecutive-run streak, so a chain that blocks before
// the detach on every upgrade is promoted after adaptivePromoteStreak
// upgrades. Two kinds of run are not exempt. A hijacked run: the connection
// has left the engine and its handler usually runs the whole session inline.
// A detach on a stream with no engine hook (HTTP/2, std): the handler goes on
// serving the stream inline on the loop after Detach, so the run is a blocking
// run and promotes at once, as on main.
//
// The runs are timed by the handler's own sleep (a lower bound: Sleep returns
// after at least d), so "over 2 ms" holds on any runner. Only two assertions
// need a run to be short: the fast runs of the "slow run between fast ones"
// test must not make eight consecutive runs over adaptivePromoteThreshold, and
// the 500 us band of the "blocks on every upgrade" test must not promote
// before its eighth run, which holds whatever the runner does (a run that
// overshoots 2 ms is a detached one and only feeds the streak). The handler.go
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
// detach whose timed run is over adaptiveBlockingThreshold (3 ms) does not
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
				g.serve(key.path, tc.mode, 3*time.Millisecond)
				if got := g.rt.isPromoted(key.key); got != tc.wantPromoted {
					t.Errorf("after one %s run over adaptiveBlockingThreshold: promoted = %v, want %v",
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
// among fast upgrades. Nothing promotes, however many follow, and the slow
// streak is reset by the fast runs.
func TestDetachedSlowRunBetweenFastOnesDoesNotPromote(t *testing.T) {
	g := newDetachRig(t)
	for range 3 {
		g.serve("/r", endUpgrade, 0)
	}
	g.serve("/r", endUpgrade, 3*time.Millisecond)
	for range 3 * adaptivePromoteStreak {
		g.serve("/r", endUpgrade, 0)
	}
	if g.rt.isPromoted("/r") {
		t.Fatal("a single slow upgrade among fast ones promoted the route")
	}
}

// TestDetachedRunsThatBlockOnEveryUpgradePromote: a chain that blocks before
// the detach on every upgrade (an auth or session lookup in front of it) is
// still promoted, after adaptivePromoteStreak upgrades and not before. Both
// bands: over adaptivePromoteThreshold only (500 us: the streak is the only
// path) and over adaptiveBlockingThreshold too (3 ms: the single-run path is
// closed for a detached run, the streak is the way), for an upgrade and an SSE
// detach, on a route and on the unmatched key.
func TestDetachedRunsThatBlockOnEveryUpgradePromote(t *testing.T) {
	for _, mode := range []struct {
		name string
		m    detachedRunMode
	}{{"upgrade", endUpgrade}, {"sse", endSSE}} {
		for _, band := range []struct {
			name string
			d    time.Duration
		}{{"over-300us", 500 * time.Microsecond}, {"over-2ms", 3 * time.Millisecond}} {
			for _, key := range []struct{ name, path, key string }{
				{"route", "/r", "/r"},
				{"unmatched", "/nope", unmatchedAdaptiveKey},
			} {
				t.Run(mode.name+"/"+band.name+"/"+key.name, func(t *testing.T) {
					g := newDetachRig(t)
					for i := 1; i <= adaptivePromoteStreak; i++ {
						// Not before the streak is complete: in the band under 2 ms
						// only the streak promotes. Over 2 ms it is the same path,
						// which the single-run test above covers.
						if band.d < adaptiveBlockingThreshold && g.rt.isPromoted(key.key) {
							t.Fatalf("promoted after %d runs, before %d consecutive slow ones", i-1, adaptivePromoteStreak)
						}
						g.serve(key.path, mode.m, band.d)
					}
					if !g.rt.isPromoted(key.key) {
						t.Fatalf("a chain that blocks before the detach on every one of %d upgrades was not promoted",
							adaptivePromoteStreak)
					}
				})
			}
		}
	}
}
