package celeris

import (
	"slices"
	"strings"
	"testing"
)

// A sibling registered after a route shares a prefix with it splits the node
// that holds the route. The route keeps its dispatch mode and a *Route kept
// from before the split still reaches its handlers.

// recorder returns a handler that appends tag to *log when run, so a test can
// read the order of a chain without a Context.
func recorder(log *[]string, tag string) HandlerFunc {
	return func(_ *Context) error {
		*log = append(*log, tag)
		return nil
	}
}

// runChain finds method+path and runs the chain it finds with a nil Context.
func runChain(t *testing.T, r *router, method, path string) {
	t.Helper()
	var params Params
	handlers, _, _ := r.find(method, path, &params)
	if handlers == nil {
		t.Fatalf("%s %s: no route", method, path)
	}
	for _, h := range handlers {
		if err := h(nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSiblingRegistrationKeepsAsync(t *testing.T) {
	for _, tc := range []struct{ marked, sibling string }{
		{"/u/:id/profile", "/u/:id/projects"},
		{"/u/:id/profile", "/u/:id/pro"},
		{"/u/:id/profile", "/u/:id/p"},
		{"/u/:id/:x/profile", "/u/:id/:x/projects"},
		{"/profile", "/projects"},
		{"/profile", "/pr"},
		{"/files/*fp", "/fi"},
	} {
		t.Run(tc.marked+" then "+tc.sibling, func(t *testing.T) {
			s := New(Config{})
			s.GET(tc.marked, noopHandler).Async()
			s.GET(tc.sibling, noopHandler)
			if got := s.router.asyncRouteCount; got != 1 {
				t.Errorf("asyncRouteCount = %d, want 1", got)
			}
			fill := strings.NewReplacer(":id", "1", ":x", "2", "*fp", "a/b")
			if p := fill.Replace(tc.marked); !s.router.routeAsync("GET", p) {
				t.Errorf("routeAsync(%q) = false after a sibling was registered, want true", p)
			}
			if p := fill.Replace(tc.sibling); s.router.routeAsync("GET", p) {
				t.Errorf("routeAsync(%q) = true, the sibling was not marked", p)
			}
		})
	}
}

// The flag is read from the node the tree search reaches, not from the static
// map, so check it there as well: a fully static route has both.
func TestSiblingRegistrationKeepsAsyncInTree(t *testing.T) {
	s := New(Config{})
	s.GET("/profile", noopHandler).Async()
	s.GET("/projects", noopHandler)
	var params Params
	handlers, _, async := search(s.router.trees[mGET], "profile", &params)
	if handlers == nil || !async {
		t.Fatalf("search(profile): handlers=%v async=%v, want a route with async true", handlers != nil, async)
	}
	handlers, _, async = search(s.router.trees[mGET], "projects", &params)
	if handlers == nil || async {
		t.Fatalf("search(projects): handlers=%v async=%v, want a route with async false", handlers != nil, async)
	}
}

func TestSiblingAfterAsyncThroughAdapter(t *testing.T) {
	s := New(Config{})
	s.GET("/u/:id/profile", noopHandler).Async()
	s.GET("/u/:id/projects", noopHandler)
	s.GET("/quick", noopHandler)
	a := &routerAdapter{server: s}
	for target, want := range map[string]bool{
		"/u/1/profile":          true,
		"/u/1/profile?x=1":      true,
		"/u/1/projects":         false,
		"/u/1/projects?x=/u/1/": false,
		"/quick":                false,
	} {
		if got := a.RouteAsync("GET", target); got != want {
			t.Errorf("RouteAsync(%q) = %v, want %v", target, got, want)
		}
	}
}

// Async called on the kept *Route after a sibling exists takes effect.
func TestRouteAsyncAfterSibling(t *testing.T) {
	for _, path := range []string{"/u/:id/profile", "/profile"} {
		t.Run(path, func(t *testing.T) {
			s := New(Config{})
			r := s.GET(path, noopHandler)
			s.GET(strings.TrimSuffix(path, "file")+"jects", noopHandler)
			if s.router.hasAsyncRoutes() {
				t.Fatal("no route is async yet")
			}
			r.Async()
			if !s.router.hasAsyncRoutes() {
				t.Error("Async on the kept route did not count an async route")
			}
			concrete := strings.ReplaceAll(path, ":id", "1")
			if !s.router.routeAsync("GET", concrete) {
				t.Errorf("routeAsync(%q) = false after Async, want true", concrete)
			}
			r.Sync()
			if s.router.routeAsync("GET", concrete) {
				t.Errorf("routeAsync(%q) = true after Sync, want false", concrete)
			}
			if s.router.hasAsyncRoutes() {
				t.Error("Sync on the kept route left an async route counted")
			}
		})
	}
}

// A group marked Async, then one route opted out with Sync after a sibling.
func TestRouteSyncAfterSiblingInAsyncGroup(t *testing.T) {
	s := New(Config{})
	g := s.Group("/api").Async()
	r := g.GET("/users/:id/profile", noopHandler)
	g.GET("/users/:id/projects", noopHandler)
	if !s.router.routeAsync("GET", "/api/users/1/profile") {
		t.Fatal("the group's mode is lost by the sibling")
	}
	r.Sync()
	if s.router.routeAsync("GET", "/api/users/1/profile") {
		t.Error("Sync on the kept route did not take effect")
	}
	if !s.router.routeAsync("GET", "/api/users/1/projects") {
		t.Error("Sync on one route changed its sibling")
	}
}

// useOrFail calls r.Use and reports a panic as a test failure, so the cases
// after it still run.
func useOrFail(t *testing.T, r *Route, mw ...HandlerFunc) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("Use on the kept route panicked: %v", p)
		}
	}()
	r.Use(mw...)
}

// Use on a *Route kept across a sibling registration.
func TestRouteUseAfterSibling(t *testing.T) {
	for _, tc := range []struct {
		path, sibling, request string
	}{
		{"/profile", "/projects", "/profile"},
		{"/u/:id/profile", "/u/:id/projects", "/u/1/profile"},
		{"/pr", "/profile", "/pr"},
		{"/files/*fp", "/fi", "/files/a"},
	} {
		t.Run(tc.path+" then "+tc.sibling, func(t *testing.T) {
			var log []string
			s := New(Config{})
			r := s.GET(tc.path, recorder(&log, "handler"))
			s.GET(tc.sibling, recorder(&log, "sibling"))
			useOrFail(t, r, recorder(&log, "mw1"), recorder(&log, "mw2"))
			runChain(t, s.router, "GET", tc.request)
			if want := []string{"mw1", "mw2", "handler"}; !slices.Equal(log, want) {
				t.Errorf("chain ran %v, want %v", log, want)
			}
		})
	}
}

// The static fast-path map and the tree must agree after Use on a kept route.
func TestRouteUseAfterSiblingKeepsStaticMapInSync(t *testing.T) {
	var log []string
	s := New(Config{})
	r := s.GET("/profile", recorder(&log, "handler"))
	s.GET("/projects", noopHandler)
	useOrFail(t, r, recorder(&log, "mw"))
	r.Async()
	e := s.router.staticRoutes[mGET]["/profile"]
	if len(e.handlers) != 2 || !e.async {
		t.Fatalf("static entry = %d handlers, async %v, want 2 and true", len(e.handlers), e.async)
	}
	var params Params
	handlers, _, async := search(s.router.trees[mGET], "profile", &params)
	if len(handlers) != 2 || !async {
		t.Fatalf("tree entry = %d handlers, async %v, want 2 and true", len(handlers), async)
	}
}

// Name on a kept route still registers the name and URL resolves it.
func TestRouteNameAfterSibling(t *testing.T) {
	s := New(Config{})
	r := s.GET("/u/:id/profile", noopHandler)
	s.GET("/u/:id/projects", noopHandler)
	r.Name("profile")
	if got, err := s.URL("profile", "7"); err != nil || got != "/u/7/profile" {
		t.Errorf("URL(profile, 7) = %q, %v", got, err)
	}
	if err := s.GET("/u/:id/pro", noopHandler).TryName("profile"); err == nil {
		t.Error("a second route named profile was accepted")
	}
}

// A chain of splits: the first *Route survives every later split of its node.
func TestRouteSurvivesRepeatedSplits(t *testing.T) {
	var log []string
	s := New(Config{})
	r := s.GET("/abcdef", recorder(&log, "handler"))
	for _, p := range []string{"/abcxyz", "/abq", "/a", "/abcdefg", "/abcde", "/ab", "/abc"} {
		s.GET(p, noopHandler)
	}
	useOrFail(t, r, recorder(&log, "mw"))
	r.Async()
	runChain(t, s.router, "GET", "/abcdef")
	if want := []string{"mw", "handler"}; !slices.Equal(log, want) {
		t.Errorf("chain ran %v, want %v", log, want)
	}
	if !s.router.routeAsync("GET", "/abcdef") {
		t.Error("routeAsync(/abcdef) = false")
	}
	for _, p := range []string{"/abcxyz", "/abq", "/a", "/abcdefg", "/abcde", "/ab", "/abc"} {
		if s.router.routeAsync("GET", p) {
			t.Errorf("routeAsync(%q) = true, only /abcdef was marked", p)
		}
	}
}

// Every route is still listed once after splits, in the same order.
func TestSplitKeepsWalkOrder(t *testing.T) {
	s := New(Config{})
	for _, p := range []string{"/settings", "/search", "/:id", "/se", "/s", "/*rest"} {
		s.GET(p, noopHandler)
	}
	var got []string
	for _, ri := range s.Routes() {
		got = append(got, ri.Path)
	}
	want := []string{"/s", "/se", "/settings", "/search", "/:id", "/*rest"}
	if !slices.Equal(got, want) {
		t.Errorf("Routes() = %v, want %v", got, want)
	}
}

// Route.Use puts its middleware after the server, group and earlier Use
// middleware and before the handler (the godoc of Route.Use says so).
func TestRouteUseChainOrderWithGroupAndRepeatedUse(t *testing.T) {
	var log []string
	s := New(Config{})
	s.Use(recorder(&log, "server"))
	g := s.Group("/g", recorder(&log, "group"))
	r := g.GET("/x", recorder(&log, "handler"))
	r.Use(recorder(&log, "use1"))
	r.Use(recorder(&log, "use2"), recorder(&log, "use3"))
	runChain(t, s.router, "GET", "/g/x")
	want := []string{"server", "group", "use1", "use2", "use3", "handler"}
	if !slices.Equal(log, want) {
		t.Errorf("chain ran %v, want %v", log, want)
	}
}
