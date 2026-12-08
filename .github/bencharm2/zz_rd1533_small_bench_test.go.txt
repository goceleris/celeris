package celeris

// Scratch benchmark of the rd1533r read (not part of any PR): lookups on a
// small tree, copied byte-identical into main, the main control and the PR
// head. Every case gives the same answer on both trees; it is checked once
// after the timed loop.

import "testing"

func BenchmarkRD1533Small(b *testing.B) {
	r := newRouter()
	h := []HandlerFunc{func(_ *Context) error { return nil }}
	for _, p := range []string{
		"/", "/users", "/users/:id", "/users/:id/posts", "/users/:id/posts/:postId",
		"/static/*filepath", "/json", "/health", "/settings", "/search",
	} {
		r.addRoute("GET", p, h)
	}
	cases := []struct{ name, path, want string }{
		{"static_hit", "/json", "/json"},
		{"param_hit", "/users/42", "/users/:id"},
		{"param_hit_two", "/users/42/posts/7", "/users/:id/posts/:postId"},
		{"catchall_hit", "/static/css/app.css", "/static/*filepath"},
		{"miss_other_first_byte", "/nope/here", ""},
		{"miss_prefix_of_static", "/jsonx", ""},
		{"miss_shared_first_byte", "/sessions", ""},
		{"miss_deep", "/users/42/unknown", ""},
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
				var hh []HandlerFunc
				hh, fp, _ = r.find("GET", tc.path, &params)
				ok = hh != nil
			}
			b.StopTimer()
			if ok != (tc.want != "") || (ok && fp != tc.want) {
				b.Fatalf("GET %s reached %q (found=%v), want %q", tc.path, fp, ok, tc.want)
			}
		})
	}
}
