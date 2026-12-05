package celeris

import (
	"slices"
	"testing"
)

// Repeated slashes collapse first and a trailing slash is never removed (see the
// Routing section of the package documentation).

// Repeated slashes collapse first and a trailing slash is never removed.
func TestCleanPathKeepsTheTrailingSlash(t *testing.T) {
	for in, want := range map[string]string{
		"/":              "/",
		"//":             "/",
		"///":            "/",
		"/a":             "/a",
		"/a/":            "/a/",
		"/a//":           "/a/",
		"//a//":          "/a/",
		"//files//":      "/files/",
		"/users/42//":    "/users/42/",
		"/a//b///c":      "/a/b/c",
		"/a//b///c//":    "/a/b/c/",
		"/users//42/":    "/users/42/",
		"/users/42":      "/users/42",
		"":               "/",
		"/a/b/":          "/a/b/",
		"/%2F//x":        "/%2F/x",
		"//x/y//z/w///":  "/x/y/z/w/",
		"/api/v1///":     "/api/v1/",
		"/a/./b//":       "/a/./b/",
		"//////a//////":  "/a/",
		"/users/:id//":   "/users/:id/",
		"/files///a/b//": "/files/a/b/",
	} {
		if got := cleanPath(in); got != want {
			t.Errorf("cleanPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTrailingSlashIsNeverStripped(t *testing.T) {
	r := routeSet("/users/:id", "/files/*rest", "/docs", "/slash/", "/both", "/both/")
	checkLookups(t, r, []lookupCase{
		{"/users/42", "/users/:id", map[string]string{"id": "42"}},
		{"//users//42", "/users/:id", map[string]string{"id": "42"}},
		{"/users/42/", "", nil},
		{"/users/42//", "", nil},
		{"//users//42//", "", nil},
		{"/docs", "/docs", map[string]string{}},
		{"/docs/", "", nil},
		{"/docs//", "", nil},
		{"/slash/", "/slash/", map[string]string{}},
		{"//slash//", "/slash/", map[string]string{}},
		{"/slash", "", nil},
		{"/both", "/both", map[string]string{}},
		{"/both/", "/both/", map[string]string{}},
		{"/both//", "/both/", map[string]string{}},
		{"//both//", "/both/", map[string]string{}},
		// The catch-all takes a trailing slash as part of its value.
		{"/files/", "/files/*rest", map[string]string{"rest": "/"}},
		{"//files//", "/files/*rest", map[string]string{"rest": "/"}},
		{"/files/a//", "/files/*rest", map[string]string{"rest": "/a/"}},
		{"/files", "", nil},
	})
}

// Through a server: the 404, the Allow list of a 405 and of the automatic
// OPTIONS answer, and HEAD all see the cleaned path, with its trailing slash.
func TestTrailingSlashThroughServerHEADOPTIONSAndAllow(t *testing.T) {
	s := New(Config{})
	s.GET("/users/:id", func(c *Context) error { return c.String(200, "user %s", c.Param("id")) })
	s.POST("/items/", func(c *Context) error { return c.String(201, "made") })
	s.GET("/async/:id", noopHandler).Async()

	for _, tc := range []struct {
		method, path string
		status       int
		allow        string
	}{
		{"GET", "/users/42", 200, ""},
		{"GET", "//users//42", 200, ""},
		{"HEAD", "//users//42", 200, ""},
		{"OPTIONS", "//users//42", 200, "GET, HEAD, OPTIONS"},
		{"GET", "/users/42/", 404, ""},
		{"GET", "/users/42//", 404, ""},
		{"HEAD", "/users/42//", 404, ""},
		{"OPTIONS", "/users/42//", 404, ""},
		{"POST", "/users/42//", 404, ""},
		{"POST", "/items/", 201, ""},
		{"POST", "/items//", 201, ""},
		{"POST", "/items", 404, ""},
		{"GET", "/items//", 405, "POST, OPTIONS"},
		{"OPTIONS", "/items//", 200, "POST, OPTIONS"},
		{"OPTIONS", "/items", 404, ""},
	} {
		r := serve421(t, s, tc.method, tc.path)
		if r.status != tc.status || r.header("allow") != tc.allow {
			t.Errorf("%s %s = %d, allow %q; want %d, %q", tc.method, tc.path, r.status, r.header("allow"), tc.status, tc.allow)
		}
	}

	a := &routerAdapter{server: s}
	for _, tc := range []struct {
		target string
		want   bool
	}{
		{"/async/1", true},
		{"/async/1?x=1", true},
		{"//async//1?x=//", true},
		{"/async/1/", false},
		{"/async/1//?x=1", false},
	} {
		if got := a.RouteAsync("GET", tc.target); got != tc.want {
			t.Errorf("RouteAsync(GET %s) = %v, want %v", tc.target, got, tc.want)
		}
	}
	if got := s.router.allowedMethods("/users/42//", ""); got != nil {
		t.Errorf("Allow for /users/42// = %v, want none", got)
	}
	if got := s.router.allowedMethods("/items//", ""); !slices.Equal(got, []string{"POST", "OPTIONS"}) {
		t.Errorf("Allow for /items// = %v, want POST, OPTIONS", got)
	}
}
