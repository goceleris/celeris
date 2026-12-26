package celeris

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ---- from bench_test.go ----

func BenchmarkRouterFind(b *testing.B) {
	r := newRouter()
	handler := func(_ *Context) error { return nil }

	r.addRoute("GET", "/", []HandlerFunc{handler})
	r.addRoute("GET", "/users", []HandlerFunc{handler})
	r.addRoute("GET", "/users/:id", []HandlerFunc{handler})
	r.addRoute("GET", "/users/:id/posts", []HandlerFunc{handler})
	r.addRoute("GET", "/users/:id/posts/:postId", []HandlerFunc{handler})
	r.addRoute("POST", "/users", []HandlerFunc{handler})
	r.addRoute("GET", "/static/*filepath", []HandlerFunc{handler})

	var params Params
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		params = params[:0]
		r.find("GET", "/users/123/posts/456", &params)
	}
}

func BenchmarkRouterFindStatic(b *testing.B) {
	r := newRouter()
	handler := func(_ *Context) error { return nil }

	r.addRoute("GET", "/users", []HandlerFunc{handler})

	var params Params
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		params = params[:0]
		r.find("GET", "/users", &params)
	}
}

func BenchmarkRouterFindCatchAll(b *testing.B) {
	r := newRouter()
	handler := func(_ *Context) error { return nil }

	r.addRoute("GET", "/static/*filepath", []HandlerFunc{handler})

	var params Params
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		params = params[:0]
		r.find("GET", "/static/css/style.css", &params)
	}
}

func BenchmarkContextAcquireRelease(b *testing.B) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c := acquireContext(s)
		releaseContext(c)
	}
}

func BenchmarkContextJSON(b *testing.B) {
	s, rw := newTestStream("GET", "/")
	defer s.Release()

	data := map[string]string{"message": "hello"}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rw.status = 0
		rw.body = nil
		c := acquireContext(s)
		_ = c.JSON(200, data)
		releaseContext(c)
	}
}

func BenchmarkContextString(b *testing.B) {
	s, rw := newTestStream("GET", "/")
	defer s.Release()

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rw.status = 0
		rw.body = nil
		c := acquireContext(s)
		_ = c.String(200, "Hello, World!")
		releaseContext(c)
	}
}

func BenchmarkContextBlob(b *testing.B) {
	s, rw := newTestStream("GET", "/")
	defer s.Release()

	payload := []byte("Hello, World!")

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rw.status = 0
		rw.body = nil
		c := acquireContext(s)
		_ = c.Blob(200, "text/plain", payload)
		releaseContext(c)
	}
}

// BenchmarkContextBlobFullStackHeadersCold measures a Blob response carrying a
// fullstack-volume header set (18 user + content-type + content-length = 20)
// on a cold Context — each iteration resets respHeaders to the inline buffer
// and nils the scratch arrays, mirroring the first header-heavy request a
// freshly-pooled Context serves under production pool churn. With the old
// 16-slot respHdrBuf this path allocated the overflow scratch every iteration;
// the 24-slot buffer keeps it inline (zero allocations).
func BenchmarkContextBlobFullStackHeadersCold(b *testing.B) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	s.ResponseWriter = nopRW{} // isolate the header-buffer path from writer copies

	keys := make([]string, 18)
	for i := range keys {
		keys[i] = "x-h" + string(rune('a'+i))
	}
	payload := []byte("Hello, World!")
	c := acquireContext(s)
	defer releaseContext(c)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		// Simulate a cold pooled Context: inline buffer, no warm scratch.
		c.respHeaders = c.respHdrBuf[:0]
		c.respHdrScratch = nil
		c.blobHdrScratch = nil
		c.written = false
		for _, k := range keys {
			c.SetHeaderTrust(k, "v")
		}
		_ = c.Blob(200, "application/json", payload)
	}
}

func BenchmarkHandlerChain(b *testing.B) {
	s, rw := newTestStream("GET", "/")
	defer s.Release()

	middleware := func(c *Context) error {
		return c.Next()
	}
	handler := func(c *Context) error {
		return c.String(200, "ok")
	}

	chain := []HandlerFunc{middleware, middleware, middleware, handler}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rw.status = 0
		rw.body = nil
		c := acquireContext(s)
		c.handlers = chain
		c.index = -1
		_ = c.Next()
		releaseContext(c)
	}
}

func BenchmarkContextQuery(b *testing.B) {
	s, _ := newTestStream("GET", "/search?q=hello&page=1&limit=10")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = c.Query("q")
	}
}

func BenchmarkContextQueryFirstParse(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s := stream.NewStream(1)
		s.Headers = [][2]string{
			{":method", "GET"},
			{":path", "/search?q=hello&page=1&limit=10"},
			{":scheme", "http"},
			{":authority", "localhost"},
		}
		rw := &mockResponseWriter{}
		s.ResponseWriter = rw

		c := acquireContext(s)
		_ = c.Query("q")
		releaseContext(c)
		s.Release()
	}
}

func BenchmarkContextSetGet(b *testing.B) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c.Set("key", "value")
		_, _ = c.Get("key")
	}
}

func BenchmarkContextParam(b *testing.B) {
	s, _ := newTestStream("GET", "/users/42")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)
	c.params = Params{{Key: "id", Value: "42"}, {Key: "name", Value: "alice"}}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = c.Param("id")
		_ = c.Param("name")
	}
}

func BenchmarkContextSetHeader(b *testing.B) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c.respHeaders = c.respHeaders[:0]
		c.SetHeader("x-request-id", "abc-123")
		c.SetHeader("x-trace-id", "def-456")
	}
}

func BenchmarkHandleStreamFull(b *testing.B) {
	srv := New(Config{})
	srv.Use(func(c *Context) error {
		return c.Next()
	})
	srv.GET("/users/:id", func(c *Context) error {
		return c.String(200, "user-%s", c.Param("id"))
	})

	adapter := &routerAdapter{server: srv}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		st, _ := newTestStream("GET", "/users/42")
		_ = adapter.HandleStream(context.Background(), st)
		st.Release()
	}
}

func BenchmarkRouterFindManyRoutes(b *testing.B) {
	r := newRouter()
	handler := func(_ *Context) error { return nil }

	paths := []string{
		"/api/v1/users",
		"/api/v1/users/:id",
		"/api/v1/users/:id/posts",
		"/api/v1/users/:id/posts/:postId",
		"/api/v1/teams",
		"/api/v1/teams/:id",
		"/api/v1/teams/:id/members",
		"/api/v2/users",
		"/api/v2/users/:id",
		"/api/v2/products",
		"/api/v2/products/:id",
		"/api/v2/products/:id/reviews",
		"/health",
		"/ready",
		"/metrics",
		"/static/*filepath",
	}
	for _, p := range paths {
		r.addRoute("GET", p, []HandlerFunc{handler})
	}

	var params Params
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		params = params[:0]
		r.find("GET", "/api/v2/products/99/reviews", &params)
	}
}

// ---- from bridge_bench_1545_test.go ----

// The cost of the request Adapt builds (celeris#1545): allocations and bytes
// per adapted request, with a peer address on the stream. The request sets
// r.RemoteAddr from the connection's own address string, which is not copied.

type nopResponseWriter1545 struct{}

func (nopResponseWriter1545) WriteResponse(*stream.Stream, int, [][2]string, []byte) error {
	return nil
}

func benchAdapt1545(b *testing.B, method string, body []byte) {
	adapted := Adapt(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	s := stream.NewStream(1)
	s.ResponseWriter = nopResponseWriter1545{}
	s.Headers = [][2]string{
		{":method", method},
		{":path", "/api/items/42"},
		{":scheme", "http"},
		{":authority", "api.example.com"},
		{"user-agent", "bench/1.0"},
		{"accept", "application/json"},
		{"authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.e30.ZRrHA1JJJW8opsbCGfG_HACGpVUMN_a9IV7pAx_Zmeo"},
		{"x-request-id", "0f8c2a3e-6b1d-4c9e-9a57-3d2e1f0b7c64"},
	}
	s.RemoteAddr = "192.0.2.7:51234"
	if body != nil {
		s.SetRawBody(body)
	}
	handlers := []HandlerFunc{adapted}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c := acquireContext(s)
		c.handlers = handlers
		if err := c.Next(); err != nil {
			b.Fatal(err)
		}
		releaseContext(c)
	}
}

func BenchmarkAdaptRequest1545GET(b *testing.B) { benchAdapt1545(b, "GET", nil) }

func BenchmarkAdaptRequest1545POST(b *testing.B) {
	benchAdapt1545(b, "POST", []byte(`{"name":"widget","qty":3}`))
}

// ---- from bridge_headers_bench_test.go ----

type nopHeadersWriter struct{}

func (nopHeadersWriter) WriteResponse(*stream.Stream, int, [][2]string, []byte) error { return nil }

// benchAdaptHeaders runs one adapted request per iteration after a middleware
// set the headers in before; the handler is h.
func benchAdaptHeaders(b *testing.B, before [][2]string, h http.HandlerFunc) {
	s, _ := newTestStream("GET", "/h")
	s.ResponseWriter = nopHeadersWriter{}
	defer s.Release()
	adapted := AdaptFunc(h)
	b.ReportAllocs()
	for b.Loop() {
		c := acquireContext(s)
		for _, kv := range before {
			c.AddHeader(kv[0], kv[1])
		}
		_ = adapted(c)
		releaseContext(c)
	}
}

var benchBeforeCORS = [][2]string{
	{"access-control-allow-origin", "https://a.example"},
	{"vary", "Origin"},
	{"x-request-id", "0f8c2a3e"},
	{"x-content-type-options", "nosniff"},
}

// The handler sets only its Content-Type: the copy loop has nothing else to do.
func BenchmarkAdaptHeadersNone(b *testing.B) {
	benchAdaptHeaders(b, benchBeforeCORS, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
}

// The handler sets three headers, one of which a middleware set already.
func BenchmarkAdaptHeadersSetThree(b *testing.B) {
	benchAdaptHeaders(b, benchBeforeCORS, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://b.example")
		w.Header().Set("X-Handler", "1")
		w.Header().Add("Set-Cookie", "pref=dark")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
}

// The handler sets three headers no middleware set: no replace happens.
func BenchmarkAdaptHeadersSetThreeFresh(b *testing.B) {
	benchAdaptHeaders(b, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-A", "1")
		w.Header().Set("X-B", "2")
		w.Header().Set("X-C", "3")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
}

// The handler sets no Content-Type: the body's type is detected from its first
// bytes, as net/http does. The cost is paid only by handlers that set none.
func BenchmarkAdaptHeadersNoType(b *testing.B) {
	benchAdaptHeaders(b, benchBeforeCORS, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
}

// ---- from context_copy_bench_1575_test.go ----

// The cost of Context.Copy (celeris#1575), on HTTP/1 Contexts of three shapes:
// 3 headers and no params; 10 typical headers and 2 params; the same plus 3
// stored values (a pointer, an int and a struct pointer, which are shared), or
// plus 3 stored strings (which are copied, one allocation each). Run without
// -race.
func BenchmarkCopy1575(b *testing.B) {
	three := [][2]string{
		{"host", "api.example.com"},
		{"user-agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36"},
		{"accept", "*/*"},
	}
	ten := append(append([][2]string{}, three...),
		[2]string{"accept-encoding", "gzip, deflate, br"},
		[2]string{"accept-language", "en-US,en;q=0.9"},
		[2]string{"authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.abc"},
		[2]string{"content-type", "application/json"},
		[2]string{"cookie", "sid=0123456789abcdef; theme=dark"},
		[2]string{"x-request-id", "7b0c3f2e-9d1a-4c55-b1f6-2a7e9c0d4b11"},
		[2]string{"x-forwarded-for", "203.0.113.7"},
	)
	type user struct{ id int }
	cases := []struct {
		name    string
		headers [][2]string
		params  int
		keys    func(c *Context)
	}{
		{"3headers", three, 0, nil},
		{"10headers_2params", ten, 2, nil},
		{"10headers_2params_3keys", ten, 2, func(c *Context) {
			c.Set("user", &user{1})
			c.Set("n", 7)
			c.Set("claims", &struct{ sub string }{"123"})
		}},
		{"10headers_2params_3stringkeys", ten, 2, func(c *Context) {
			c.Set("role", "admin")
			c.SetString("tenant", "acme")
			c.SetRequestID("7b0c3f2e")
		}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			s := stream.NewH1Stream(1)
			s.Method, s.Path = "GET", "/v1/orgs/acme/users/42?expand=roles"
			s.RemoteAddr = "198.51.100.4:51234"
			s.Headers = tc.headers
			s.ResponseWriter = &mockResponseWriter{}
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)
			if tc.params > 0 {
				addTestParam(c, "org", "acme")
				addTestParam(c, "id", "42")
			}
			if tc.keys != nil {
				tc.keys(c)
			}
			var sink *RequestCopy
			b.ReportAllocs()
			for b.Loop() {
				sink = c.Copy()
			}
			if sink.Method() != "GET" {
				b.Fatal(sink.Method())
			}
		})
	}
}

// ---- from router_async_bench_857_test.go ----

var routeAsyncSink857 bool

// BenchmarkRouterAdapterRouteAsync857 is the per-request dispatch decision the H1
// engines take before a handler runs (internal/conn/h1.go). noquery is the
// common case and must stay allocation free; query is the request target of
// celeris#857, which used to miss the static map and walk the tree.
func BenchmarkRouterAdapterRouteAsync857(b *testing.B) {
	s := New(Config{})
	for _, p := range []string{"/", "/ping", "/json", "/plaintext", "/api/v1/health", "/api/v1/items"} {
		s.GET(p, noopHandler)
	}
	s.GET("/mc-multiget", noopHandler).Async()
	s.GET("/db/users", noopHandler).Async()
	s.GET("/users/:id", noopHandler)
	s.GET("/u/:id", noopHandler).Async()
	s.POST("/db/users", noopHandler).Async()
	a := &routerAdapter{server: s}
	for _, tc := range []struct{ name, method, target string }{
		{"static_async_noquery", "GET", "/mc-multiget"},
		{"static_sync_noquery", "GET", "/plaintext"},
		{"param_async_noquery", "GET", "/u/12345"},
		{"unmatched_noquery", "GET", "/nope"},
		{"static_async_query", "GET", "/mc-multiget?keys=10"},
		{"static_async_query_long", "GET", "/db/users?limit=50&offset=100&order=name&fields=id,name,email"},
		{"param_async_query", "GET", "/u/12345?limit=50"},
		{"unmatched_query", "GET", "/nope?a=1"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var r bool
			for i := 0; i < b.N; i++ {
				r = a.RouteAsync(tc.method, tc.target)
			}
			routeAsyncSink857 = r
		})
	}
}

// ---- from router_bench_200_test.go ----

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

// ---- from stdlib_bench_949_test.go ----

type toHandlerBenchRW struct{ h http.Header }

func (w *toHandlerBenchRW) Header() http.Header         { return w.h }
func (w *toHandlerBenchRW) Write(p []byte) (int, error) { return len(p), nil }
func (w *toHandlerBenchRW) WriteHeader(int)             {}

// BenchmarkToHandler measures one request through ToHandler, whose
// c.Context() ends with r.Context() (celeris#949) for HTTP/1 and HTTP/2
// alike. Background: a request context that can never end (httptest's).
// Cancelable: one cancelable context for every iteration. Fresh: a new
// cancelable context per request, as net/http gives every request (the first
// registration with a parent allocates its children map). PreCancelled: the
// context is over before the handler starts.
func BenchmarkToHandler(b *testing.B) {
	h := ToHandler(func(c *Context) error { return c.NoContent(200) })
	base := httptest.NewRequest(http.MethodGet, "/", nil)
	w := &toHandlerBenchRW{h: http.Header{}}
	b.Run("Background", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			clear(w.h)
			h.ServeHTTP(w, base)
		}
	})
	b.Run("Cancelable", func(b *testing.B) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := base.WithContext(ctx)
		b.ReportAllocs()
		for b.Loop() {
			clear(w.h)
			h.ServeHTTP(w, req)
		}
	})
	for _, pre := range []bool{false, true} {
		name := "Fresh"
		if pre {
			name = "PreCancelled"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ctx, cancel := context.WithCancel(context.Background())
				if pre {
					cancel()
				}
				clear(w.h)
				h.ServeHTTP(w, base.WithContext(ctx))
				cancel()
			}
		})
	}
}

// ---- from unmatched_bench_852_test.go ----

// discardRW852 accepts a response and keeps nothing.
type discardRW852 struct{}

func (discardRW852) WriteResponse(*stream.Stream, int, [][2]string, []byte) error { return nil }

// BenchmarkUnmatched852 measures a matched route (whose path celeris#852 does
// not change) and the 404 / 405 / OPTIONS answers, on an adapter built the way Start
// builds it, with no global middleware and with three that call Next (what
// an unmatched request now runs, by design), under the sync default and
// under AsyncHandlers (where the unmatched chain is timed like an adaptive
// route and never settles, celeris#886: two clock reads per request).
func BenchmarkUnmatched852(b *testing.B) {
	pass := func(c *Context) error { return c.Next() }
	for _, v := range []struct {
		name  string
		mw    int
		async bool
	}{{"middleware=0", 0, false}, {"middleware=3", 3, false}, {"async/middleware=3", 3, true}} {
		s := New(Config{AsyncHandlers: v.async})
		for range v.mw {
			s.Use(pass)
		}
		s.GET("/exists", func(c *Context) error { return c.String(200, "ok") })
		ra := &routerAdapter{server: s}
		ra.buildUnmatchedChains()
		for _, rq := range []struct{ name, method, path string }{
			{"route-200", "GET", "/exists"},
			{"404", "GET", "/missing"},
			{"405", "POST", "/exists"},
			// celeris#889: the automatic OPTIONS answer, and an OPTIONS for a
			// path with no route (a 404 that used to walk the router twice).
			{"options-200", "OPTIONS", "/exists"},
			{"options-404", "OPTIONS", "/missing"},
			// celeris#891: a HEAD for a path with a GET route and no HEAD route,
			// which find misses before findHEADAsGET finds the GET route.
			{"head-200", "HEAD", "/exists"},
		} {
			b.Run(rq.name+"/"+v.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					st, _ := newTestStream(rq.method, rq.path)
					st.ResponseWriter = discardRW852{}
					_ = ra.HandleStream(context.Background(), st)
					st.Release()
				}
			})
		}
	}
}

// BenchmarkRouteAsync852 measures the engines' per-request dispatch question
// (RouteAsync, asked before the handler runs on an inline H1 connection or H2
// stream under AsyncHandlers) for a static route, a parameterised route and
// an unmatched path, with three global middlewares: the case where celeris#852
// makes an unmatched request's answer depend on the unmatched chain.
func BenchmarkRouteAsync852(b *testing.B) {
	pass := func(c *Context) error { return c.Next() }
	s := New(Config{AsyncHandlers: true})
	for range 3 {
		s.Use(pass)
	}
	s.GET("/exists", func(c *Context) error { return nil })
	s.GET("/users/:id", func(c *Context) error { return nil })
	ra := &routerAdapter{server: s}
	ra.buildUnmatchedChains()
	for _, rq := range []struct{ name, method, path string }{
		{"static", "GET", "/exists"},
		{"param", "GET", "/users/42"},
		{"unmatched", "GET", "/missing/path"},
	} {
		b.Run(rq.name, func(b *testing.B) {
			b.ReportAllocs()
			var n int
			for b.Loop() {
				if ra.RouteAsync(rq.method, rq.path) {
					n++
				}
			}
			_ = n
		})
	}
}
