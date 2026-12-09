package celeris

import (
	"slices"
	"strings"
	"testing"
)

// A pattern that no request can reach, or that the tree cannot hold, is refused
// at registration with a panic that names the pattern and says why: a repeated
// slash (a request path is collapsed before the lookup), and a catch-all that
// is not a whole last segment (see the Routing section of the package
// documentation).

func TestRepeatedSlashInAPatternIsRefused(t *testing.T) {
	for _, p := range []string{"//", "/h//x", "/k//:id", "//a", "/a//", "/files//*rest", "/a///b"} {
		msg := mustPanic(t, func() { newRouter().addRoute("GET", p, []HandlerFunc{noopHandler}) })
		if !strings.Contains(msg, `"`+p+`"`) || !strings.Contains(msg, "repeated slash") {
			t.Errorf("%s: panic %q does not name the pattern and the reason", p, msg)
		}
	}
	// Through a server and groups, whichever side holds the slashes.
	s := New(Config{})
	for name, f := range map[string]func(){
		"server":       func() { s.GET("/h//x", noopHandler) },
		"group prefix": func() { s.Group("/h//").GET("/x", noopHandler) },
		"group path":   func() { s.Group("/h/").GET("//x", noopHandler) },
		"subgroup":     func() { s.Group("/h/").Group("//v").GET("/x", noopHandler) },
		"static":       func() { s.Static("/a//b", ".") },
		"handle":       func() { s.Handle("PROPFIND", "/d//x", noopHandler) },
	} {
		if msg := mustPanic(t, f); !strings.Contains(msg, "repeated slash") {
			t.Errorf("%s: panic %q", name, msg)
		}
	}
	if got := len(s.Routes()); got != 0 {
		t.Errorf("%d routes registered by refused calls", got)
	}
	// One slash, a trailing slash and the join of a prefix that ends in "/" are
	// not repeated slashes.
	s.Group("/h/").GET("/x", noopHandler)
	s.Group("/k/").GET("/", noopHandler)
	s.Group("/").GET("/y", noopHandler)
	if got := len(s.Routes()); got != 3 {
		t.Errorf("Routes() lists %d, want 3", got)
	}
}

func TestCatchAllInsideASegmentIsRefused(t *testing.T) {
	for _, p := range []string{"/m/x*mid", "/ab*rest", "/a/b*", "/a/:id*rest", "/a:x*y", "/x*"} {
		msg := mustPanic(t, func() { newRouter().addRoute("GET", p, []HandlerFunc{noopHandler}) })
		if !strings.Contains(msg, p) || !strings.Contains(msg, "whole") && !strings.Contains(msg, "empty") {
			t.Errorf("%s: panic %q does not name the pattern and the reason", p, msg)
		}
	}
	for _, p := range []string{"/m/x*mid", "/:a*b"} {
		msg := mustPanic(t, func() { New(Config{}).GET(p, noopHandler) })
		if !strings.Contains(msg, `"`+p+`"`) || !strings.Contains(msg, "whole last segment") {
			t.Errorf("%s: panic %q", p, msg)
		}
	}
	// A catch-all that is a whole last segment is as before.
	r := routeSet("/*all", "/f/*rest", "/f/:id/*rest")
	if got := len(r.walk()); got != 3 {
		t.Errorf("walk() lists %d routes, want 3", got)
	}
}

// Any validates every method before it registers the first, so a refused
// pattern leaves nothing behind: not the methods before the conflicting one,
// not an adaptive entry.
func TestAnyRefusesBeforeRegisteringAnyMethod(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.Handle("PUT", "/u/:id", noopHandler)
	g := s.Group("/g")
	g.Handle("DELETE", "/v/:id", noopHandler)
	before := slices.Clone(s.Routes())
	count := s.router.asyncRouteCount

	for name, f := range map[string]func(){
		"server any, name conflict at PUT":   func() { s.Any("/u/:name", noopHandler) },
		"group any, name conflict at DELETE": func() { g.Any("/v/:name", noopHandler) },
		"server any, repeated slash":         func() { s.Any("/a//b", noopHandler) },
		"group any, catch-all in a segment":  func() { g.Any("/a*b", noopHandler) },
	} {
		msg := mustPanic(t, f)
		if name == "server any, name conflict at PUT" && (!strings.Contains(msg, "PUT /u/:name") || !strings.Contains(msg, "PUT /u/:id")) {
			t.Errorf("%s: panic %q does not name both routes", name, msg)
		}
		if got := s.Routes(); !slices.Equal(got, before) {
			t.Errorf("%s: Routes() = %v, want %v (nothing registered)", name, got, before)
		}
		if s.router.asyncRouteCount != count || len(s.router.adaptiveRoutes) != 2 {
			t.Errorf("%s: async count %d, adaptive entries %d: the refused call left state behind", name, s.router.asyncRouteCount, len(s.router.adaptiveRoutes))
		}
	}
	// A pattern every method accepts still registers all seven.
	if got := len(s.Any("/ok/:id", noopHandler)); got != 7 {
		t.Errorf("Any registered %d routes, want 7", got)
	}
}
