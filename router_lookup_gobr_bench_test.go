package celeris

import (
	"context"
	"fmt"
	"testing"
	"unsafe"

	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// THROWAWAY, not for merge: the router lookup and dispatch benchmark of the
// cost read of celeris#1690 (option A2). The same file is added to every arm.
// It holds benchmarks of routes only (lookups and one request's dispatch) and
// changes no server code. It uses only newRouter, addRoute, find, New, the
// route methods, buildUnmatchedChains, RouteAsync, HandleStream and the
// helpers newTestStream and mono.Now, so it builds on a tree without the
// change.

type gobrDiscardRW struct{}

func (gobrDiscardRW) WriteResponse(*stream.Stream, int, [][2]string, []byte) error { return nil }

var (
	gobrSinkHandlers []HandlerFunc
	gobrSinkPath     string
)

// gobrSmallTree is the seven-route tree of BenchmarkRouterFind.
func gobrSmallTree() *router {
	r := newRouter()
	h := []HandlerFunc{func(_ *Context) error { return nil }}
	r.addRoute("GET", "/", h)
	r.addRoute("GET", "/users", h)
	r.addRoute("GET", "/users/:id", h)
	r.addRoute("GET", "/users/:id/posts", h)
	r.addRoute("GET", "/users/:id/posts/:postId", h)
	r.addRoute("POST", "/users", h)
	r.addRoute("GET", "/static/*filepath", h)
	return r
}

// gobr200Tree is the 200-route tree of BenchmarkRouterFind200 (same routes,
// built here so that this file stands alone).
func gobr200Tree(tb testing.TB) *router {
	tb.Helper()
	r := newRouter()
	h := []HandlerFunc{func(_ *Context) error { return nil }}
	n := 0
	add := func(p string) {
		r.addRoute("GET", p, h)
		n++
	}
	for _, p := range []string{"/", "/health", "/ready", "/metrics", "/version", "/login", "/logout", "/signup", "/about", "/contact"} {
		add(p)
	}
	add("/static/*filepath")
	add("/assets/*path")
	add("/files/*rest")
	add("/docs/*page")
	resources := []string{
		"users", "orders", "products", "payments", "invoices", "sessions",
		"settings", "search", "stats", "status", "teams", "tokens",
	}
	for _, v := range []string{"v1", "v2"} {
		base := "/api/" + v + "/"
		for _, res := range resources {
			add(base + res)
			add(base + res + "/:id")
			add(base + res + "/:id/details")
		}
	}
	for _, p := range []string{"/api/v1/users/settings", "/api/v1/users/search", "/api/v1/users/sessions", "/api/v1/users/stats"} {
		add(p)
	}
	for _, res := range resources[:6] {
		add("/api/v1/" + res + "/:id/items")
		add("/api/v1/" + res + "/:id/items/:item")
		add("/api/v1/" + res + "/:id/items/:item/history")
	}
	for _, res := range resources {
		add("/admin/" + res)
		add("/admin/" + res + "/:id")
		add("/admin/" + res + "/:id/edit")
	}
	for i := 0; n < 200; i++ {
		add(fmt.Sprintf("/pages/p%d/:slug", i))
	}
	if n != 200 {
		tb.Fatalf("route set has %d routes, want 200", n)
	}
	return r
}

// gobrLayout reports the size of the router struct and where the router
// object starts within a 64-byte cache line, so that the arms' layouts are
// printed with their timings.
func gobrLayout(b *testing.B, r *router) {
	b.ReportMetric(float64(unsafe.Sizeof(*r)), "rsize-B")
	b.ReportMetric(float64(uintptr(unsafe.Pointer(r))%64), "rstart-mod64")
}

// BenchmarkRouterLookupGOBR has three groups of rows.
//
//   - find-*: one router.find per iteration, on the small tree and on the
//     200-route tree: a static hit, a parameter hit, a catch-all hit and a miss.
//     No server, no unmatched chain: the lookup alone.
//   - hs-*: one request through HandleStream on a server with the sync default,
//     no global middleware, no NotFound or MethodNotAllowed handler and no
//     .Async() route: a static hit, a parameter hit, a catch-all hit and a miss
//     (the built-in 404). The unmatched chain is not configured.
//   - as-*: the sync default with one global pass-through middleware, a
//     NotFound handler and one .Async() route, as the cluster cells' server:
//     as-matched is a matched route; as-miss is a request no route matches and
//     is the one row on which the change differs by design (the unmatched chain
//     is timed there). "adaptive" is 1 where the unmatched chain is timed;
//     "promoted/op" is the share of iterations that saw the dispatch question
//     answered async (a host stall promotes the unmatched key for 5 s).
func BenchmarkRouterLookupGOBR(b *testing.B) {
	small := gobrSmallTree()
	t200 := gobr200Tree(b)
	for _, v := range []struct {
		name string
		r    *router
		path string
		want bool
	}{
		{"find-small-static", small, "/users", true},
		{"find-small-param", small, "/users/123", true},
		{"find-small-catchall", small, "/static/css/style.css", true},
		{"find-small-miss", small, "/nothing/here", false},
		{"find-200-static", t200, "/health", true},
		{"find-200-param", t200, "/api/v1/users/42", true},
		{"find-200-catchall", t200, "/static/css/app/site.min.css", true},
		{"find-200-miss", t200, "/nothing/here", false},
	} {
		b.Run(v.name, func(b *testing.B) {
			params := make(Params, 0, 8)
			var h []HandlerFunc
			var fp string
			b.ReportAllocs()
			for b.Loop() {
				params = params[:0]
				h, fp, _ = v.r.find("GET", v.path, &params)
			}
			gobrSinkHandlers, gobrSinkPath = h, fp
			if (h != nil) != v.want {
				b.Fatalf("GET %s: found=%v, want %v", v.path, h != nil, v.want)
			}
			gobrLayout(b, v.r)
		})
	}

	pass := func(c *Context) error { return c.Next() }
	ok := func(c *Context) error { return c.String(200, "ok") }
	notFound := func(c *Context) error { return c.String(200, "nf") }
	for _, v := range []struct {
		name  string
		async bool // the server of the cluster cells: middleware, NotFound, one .Async() route
		path  string
	}{
		{"hs-static", false, "/users"},
		{"hs-param", false, "/users/42"},
		{"hs-catchall", false, "/static/css/site.css"},
		{"hs-miss", false, "/nothing/here"},
		{"as-matched", true, "/exists"},
		{"as-miss", true, "/missing"},
	} {
		b.Run(v.name, func(b *testing.B) {
			s := New(Config{})
			if v.async {
				s.Use(pass)
				s.NotFound(notFound)
				s.GET("/exists", ok)
				s.GET("/db", ok).Async()
			} else {
				s.GET("/", ok)
				s.GET("/users", ok)
				s.GET("/users/:id", ok)
				s.GET("/users/:id/posts", ok)
				s.GET("/static/*filepath", ok)
			}
			ra := &routerAdapter{server: s}
			ra.buildUnmatchedChains()
			ask := s.AsyncHandlers()
			now := mono.Now()
			promoted := 0
			b.ReportAllocs()
			for b.Loop() {
				if ask && ra.RouteAsync("GET", v.path) {
					promoted++
				}
				st, _ := newTestStream("GET", v.path)
				st.ResponseWriter = gobrDiscardRW{}
				st.StartTimeNs = now // the engines stamp the stream
				_ = ra.HandleStream(context.Background(), st)
				st.Release()
			}
			adaptive := 0.0
			if s.router.unmatchedAdaptive {
				adaptive = 1
			}
			b.ReportMetric(adaptive, "adaptive")
			b.ReportMetric(float64(promoted)/float64(b.N), "promoted/op")
			gobrLayout(b, s.router)
		})
	}
}
