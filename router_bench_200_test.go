package celeris

import (
	"fmt"
	"testing"
)

// bench200Router builds a router with 200 GET routes shaped like an
// application's: nested groups (/api/v1, /api/v2, /admin), resources whose
// names share prefixes (settings, search, sessions, stats, status ...), each
// with a list, a :id route and nested :id routes, a few catch-alls, and a
// handful of fully static routes. It uses only newRouter, addRoute and find, so
// the same file runs on a tree without the router changes.
func bench200Router(tb testing.TB) *router {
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

	// Resources in two API versions, with names that share prefixes.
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
	// Static members of the users resource that share the prefix "se" and "s"
	// with the parameter route /api/v1/users/:id: the "/users/se" shape.
	for _, p := range []string{"/api/v1/users/settings", "/api/v1/users/search", "/api/v1/users/sessions", "/api/v1/users/stats"} {
		add(p)
	}
	// Nested :id routes two and three levels deep.
	for _, res := range resources[:6] {
		add("/api/v1/" + res + "/:id/items")
		add("/api/v1/" + res + "/:id/items/:item")
		add("/api/v1/" + res + "/:id/items/:item/history")
	}
	// An admin group with its own prefix-sharing names.
	for _, res := range resources {
		add("/admin/" + res)
		add("/admin/" + res + "/:id")
		add("/admin/" + res + "/:id/edit")
	}
	// Top-level pages that share prefixes with each other and with the groups.
	for i := 0; n < 200; i++ {
		add(fmt.Sprintf("/pages/p%d/:slug", i))
	}
	if n != 200 {
		tb.Fatalf("route set has %d routes, want 200", n)
	}
	return r
}

// BenchmarkRouterFind200 measures one lookup (router.find) per case on a
// 200-route tree. Every case is checked once before the timer starts: the
// "found" flag says whether the lookup is expected to reach a route. The
// "users_se" case is the shape where a static prefix node ("se" of settings and
// search) takes the whole request and no route ends there: a 404 before the
// router change, a match of /api/v1/users/:id after it, so its two columns
// measure different outcomes.
func BenchmarkRouterFind200(b *testing.B) {
	r := bench200Router(b)
	cases := []struct {
		name string
		path string
		want string // route pattern; "" for a miss on the tree built here
	}{
		{"static_hit", "/health", "/health"},
		{"static_hit_deep", "/api/v1/users/settings", "/api/v1/users/settings"},
		{"param_hit", "/api/v1/users/42", "/api/v1/users/:id"},
		{"param_hit_prefix_shared", "/api/v1/users/sam", "/api/v1/users/:id"},
		{"param_hit_nested", "/api/v1/orders/7/items/9/history", "/api/v1/orders/:id/items/:item/history"},
		{"param_hit_admin", "/admin/products/12/edit", "/admin/products/:id/edit"},
		{"catchall_hit", "/static/css/app/site.min.css", "/static/*filepath"},
		{"catchall_hit_exact", "/docs/", "/docs/*page"},
		{"miss_unknown_prefix", "/nothing/here", ""},
		{"miss_deep", "/api/v1/users/42/unknown", ""},
		{"miss_prefix_shared", "/api/v1/users/42/de", ""},
		{"users_se", "/api/v1/users/se", ""}, // a match after the router change, a miss before
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			params := make(Params, 0, 8)
			var fp string
			var ok bool
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				params = params[:0]
				var h []HandlerFunc
				h, fp, _ = r.find("GET", tc.path, &params)
				ok = h != nil
			}
			b.StopTimer()
			if tc.name != "users_se" && ok != (tc.want != "") || (ok && tc.name != "users_se" && fp != tc.want) {
				b.Fatalf("GET %s reached %q (found=%v), want %q", tc.path, fp, ok, tc.want)
			}
		})
	}
}
