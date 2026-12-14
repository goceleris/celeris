package celeris

import (
	"strings"
	"testing"
)

// One name for a parameter at one position (see the Routing section of the
// package documentation).

// mustPanic returns the text of the panic f raises, and fails when f does not.
func mustPanic(t *testing.T, f func()) (msg string) {
	t.Helper()
	defer func() {
		v := recover()
		if v == nil {
			t.Fatal("no panic")
		}
		msg, _ = v.(string)
	}()
	f()
	return ""
}

func TestParamNamesAtOnePositionAreRefused(t *testing.T) {
	for _, tc := range []struct{ first, second string }{
		{"/u/:id/:x", "/u/:name/static"},
		{"/u/:id", "/u/:name"},
		{"/u/:id", "/u/:name/b"},
		{"/u/:id/a", "/u/:name"},
		{"/a:x", "/a:y"},
		{"/v/:id/files/:a", "/v/:name/files/:b"},
		{"/:id/x", "/:name"},
	} {
		for _, order := range [][2]string{{tc.first, tc.second}, {tc.second, tc.first}} {
			r := newRouter()
			r.addRoute("GET", order[0], []HandlerFunc{noopHandler})
			msg := mustPanic(t, func() { r.addRoute("GET", order[1], []HandlerFunc{noopHandler}) })
			for _, want := range []string{"GET " + order[0], "GET " + order[1]} {
				if !strings.Contains(msg, want) {
					t.Errorf("%s then %s: panic %q does not name %q", order[0], order[1], msg, want)
				}
			}
		}
	}
}

func TestParamNamesThatAreNotConflicts(t *testing.T) {
	r := newRouter()
	for _, p := range []string{
		"/u/:id", "/u/:id/a", "/u/:id/:x", "/u/:id/:x/c", // one name at each position
		"/v/:name", // another prefix
		"/ab:x",    // follows other text than "/a:y" does
		"/a:y",     //
		"/w/:p/z",  // a parameter and a catch-all at one position
		"/w/*rest", //
		"/t/:name", // the catch-all name may equal a parameter name
		"/t/*name", //
		"/s/settings", "/s/search", "/s/:id", "/s/*rest",
	} {
		r.addRoute("GET", p, []HandlerFunc{noopHandler})
	}
	// The same pattern under another method is a tree of its own.
	r.addRoute("POST", "/u/:name", []HandlerFunc{noopHandler})
	r.addRoute("POST", "/u/:name/x", []HandlerFunc{noopHandler})
	if got := len(r.walk()); got != 17 {
		t.Errorf("walk() lists %d routes, want 17", got)
	}
}

// With one name at the position, a static segment beats a parameter below it
// whichever route is registered first.
func TestStaticBeatsParameterBelowASharedParameter(t *testing.T) {
	for _, order := range [][]string{{"/u/:id/:x", "/u/:id/static"}, {"/u/:id/static", "/u/:id/:x"}} {
		r := routeSet(order...)
		checkLookups(t, r, []lookupCase{
			{"/u/1/static", "/u/:id/static", map[string]string{"id": "1"}},
			{"/u/1/other", "/u/:id/:x", map[string]string{"id": "1", "x": "other"}},
		})
	}
}

// A refused registration changes nothing: not the tree, not the route count,
// not the adaptive bookkeeping a server default of async keeps per path.
func TestRefusedParamNameLeavesTheRouterAsItWas(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/u/:id/:x", noopHandler)
	routes := len(s.Routes())
	count := s.router.asyncRouteCount
	adaptive := len(s.router.adaptiveRoutes)
	msg := mustPanic(t, func() { s.GET("/new/:q/:name/static", noopHandler); s.GET("/u/:name/static", noopHandler) })
	if !strings.Contains(msg, "GET /u/:name/static") || !strings.Contains(msg, "GET /u/:id/:x") {
		t.Errorf("panic %q does not name both routes", msg)
	}
	if got := len(s.Routes()); got != routes+1 {
		t.Errorf("Routes() lists %d, want %d (the route before the refused one registered)", got, routes+1)
	}
	if got := len(s.router.adaptiveRoutes); got != adaptive+1 {
		t.Errorf("adaptiveRoutes holds %d, want %d: the refused route left an entry", got, adaptive+1)
	}
	if s.router.asyncRouteCount != count+1 {
		t.Errorf("asyncRouteCount = %d, want %d", s.router.asyncRouteCount, count+1)
	}
	if _, ok := s.router.adaptiveRoutes["/u/:name/static"]; ok {
		t.Error("the refused route is in adaptiveRoutes")
	}
	checkLookups(t, s.router, []lookupCase{
		{"/u/1/2", "/u/:id/:x", map[string]string{"id": "1", "x": "2"}},
		{"/u/1/static", "/u/:id/:x", map[string]string{"id": "1", "x": "static"}},
	})
}

func TestParamNameConflictThroughServerGroupAndAny(t *testing.T) {
	s := New(Config{})
	s.GET("/u/:id", noopHandler)
	g := s.Group("/u/")
	if msg := mustPanic(t, func() { g.GET("/:name", noopHandler) }); !strings.Contains(msg, "GET /u/:name") || !strings.Contains(msg, "GET /u/:id") {
		t.Errorf("group: panic %q does not name both routes", msg)
	}
	if msg := mustPanic(t, func() { s.Handle("GET", "/u/:other/x", noopHandler) }); !strings.Contains(msg, "/u/:other/x") {
		t.Errorf("Handle: panic %q", msg)
	}
	// Any registers every method: the methods that have no route there take
	// the name, and GET, which has one, refuses it.
	mustPanic(t, func() { s.Any("/u/:name", noopHandler) })
	g.GET("/:id/more", noopHandler)
}
