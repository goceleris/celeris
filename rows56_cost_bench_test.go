package celeris

import (
	"context"
	"testing"

	"github.com/goceleris/celeris/internal/mono"
)

// THROWAWAY, not for merge: the benchmark of the cost read of celeris#1689 and
// celeris#1690. The same file is added to every arm.

// BenchmarkRows56 is one request's dispatch as a native engine runs it on an
// inline HTTP/1 connection: where the server has async dispatch wired, the
// dispatch question (RouteAsync); then HandleStream. Every server has one
// pass-through global middleware and a NotFound handler, as the server of the
// cluster cells has.
//
//   - row6-404: the sync default with one .Async() route, a request no route
//     matches. celeris#1690 times it (two clock reads, the learner's lookups).
//   - row6-routeasync: the dispatch question alone on that server and path.
//   - row6-matched: the same server, a matched route. Neither change touches it.
//   - row5-404: AsyncHandlers, a request no route matches: timed on every
//     request before and after; celeris#1689 adds one comparison.
//   - plain-404: the sync default with no async route: unchanged by both.
//
// "adaptive" is 1 where the unmatched chain is timed. "promoted/op" is the
// share of iterations that saw the unmatched key promoted: a run over 2 ms
// (a stall of the host) promotes it for 5 s, and the loop then measures the
// untimed path, so an observation with promoted/op above 0 is not a cost.
func BenchmarkRows56(b *testing.B) {
	pass := func(c *Context) error { return c.Next() }
	ok := func(c *Context) error { return c.String(200, "ok") }
	notFound := func(c *Context) error { return c.String(200, "nf") }
	for _, v := range []struct {
		name       string
		async      bool // Config.AsyncHandlers
		asyncRoute bool // one .Async() route
		path       string
		askOnly    bool // RouteAsync without HandleStream
	}{
		{"row6-404", false, true, "/missing", false},
		{"row6-routeasync", false, true, "/missing", true},
		{"row6-matched", false, true, "/exists", false},
		{"row5-404", true, true, "/missing", false},
		{"plain-404", false, false, "/missing", false},
	} {
		b.Run(v.name, func(b *testing.B) {
			s := New(Config{AsyncHandlers: v.async})
			s.Use(pass)
			s.NotFound(notFound)
			s.GET("/exists", ok)
			if v.asyncRoute {
				s.GET("/db", ok).Async()
			}
			ra := &routerAdapter{server: s}
			ra.buildUnmatchedChains()
			ask := s.AsyncHandlers()
			now := mono.Now()
			promoted := 0
			b.ReportAllocs()
			if v.askOnly {
				for b.Loop() {
					if ra.RouteAsync("GET", v.path) {
						promoted++
					}
				}
			} else {
				for b.Loop() {
					if ask && ra.RouteAsync("GET", v.path) {
						promoted++
					}
					st, _ := newTestStream("GET", v.path)
					st.ResponseWriter = discardRW852{}
					st.StartTimeNs = now // the engines stamp the stream
					_ = ra.HandleStream(context.Background(), st)
					st.Release()
				}
			}
			adaptive := 0.0
			if s.router.unmatchedAdaptive {
				adaptive = 1
			}
			b.ReportMetric(adaptive, "adaptive")
			b.ReportMetric(float64(promoted)/float64(b.N), "promoted/op")
		})
	}
}
