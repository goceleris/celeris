package celeris

import (
	"os"
	"path/filepath"
	"testing"
)

// A catch-all value has one form (see the Routing section of the package
// documentation).

// A catch-all value is the rest of the path with its leading slash, at the
// prefix as below it.
func TestCatchAllValueHasOneForm(t *testing.T) {
	r := routeSet("/files/*rest", "/a/b/*tail")
	checkLookups(t, r, []lookupCase{
		{"/files/", "/files/*rest", map[string]string{"rest": "/"}},
		{"/files//", "/files/*rest", map[string]string{"rest": "/"}},
		{"/files/a", "/files/*rest", map[string]string{"rest": "/a"}},
		{"/files/a/b", "/files/*rest", map[string]string{"rest": "/a/b"}},
		{"/files/a/", "/files/*rest", map[string]string{"rest": "/a/"}},
		{"/a/b/", "/a/b/*tail", map[string]string{"tail": "/"}},
		{"/a/b/c", "/a/b/*tail", map[string]string{"tail": "/c"}},
		{"/files", "", nil},
	})
	// Through a handler, under another name, behind a static prefix node.
	s := New(Config{})
	s.GET("/f/settings", noopHandler)
	s.GET("/f/search", noopHandler)
	s.GET("/f/*rest", func(c *Context) error { return c.String(200, "[%s]", c.Param("rest")) })
	for path, want := range map[string]string{"/f/": "[/]", "/f/se": "[/se]", "/f/x/y": "[/x/y]"} {
		if got := serve421(t, s, "GET", path); got.body != want {
			t.Errorf("GET %s body %q, want %q", path, got.body, want)
		}
	}
}

// Static at the exact prefix: its tail is "/" now, where it was "", and both
// name the root of the directory, which Static answers as a missing file.
func TestStaticAtTheExactPrefix(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{})
	s.Static("/assets", dir)
	g := s.Group("/g")
	g.Static("/assets", dir)
	// The exact prefix, however many slashes, is the directory: a 404.
	for _, p := range []string{"/assets/", "//assets//", "/g/assets/"} {
		if got := serve421(t, s, "GET", p); got.status != 404 {
			t.Errorf("GET %s = %d, want 404", p, got.status)
		}
	}
	if got := serve421(t, s, "GET", "/assets/a.txt"); got.status != 200 || got.body != "A" {
		t.Errorf("GET /assets/a.txt = %d %q, want 200 A", got.status, got.body)
	}
	if got := serve421(t, s, "GET", "/g/assets/a.txt"); got.status != 200 || got.body != "A" {
		t.Errorf("GET /g/assets/a.txt = %d %q, want 200 A", got.status, got.body)
	}
	// The directory is the same 404 at "/assets/" as at "/assets/.".
	if got := serve421(t, s, "GET", "/assets/."); got.status != 404 {
		t.Errorf("GET /assets/. = %d, want 404", got.status)
	}
	if got := serve421(t, s, "GET", "/assets"); got.status != 404 {
		t.Errorf("GET /assets = %d, want 404 (no route without the slash)", got.status)
	}
}

// BindParams and Param read the same value: a catch-all field is "/" at the
// exact prefix, where it was left unset (the empty value counts as absent).
func TestCatchAllValueThroughBindParams(t *testing.T) {
	s := New(Config{})
	s.GET("/files/*rest", func(c *Context) error {
		var in struct {
			Rest string `param:"rest"`
		}
		if err := c.BindParams(&in); err != nil {
			return err
		}
		return c.String(200, "[%s][%s]", in.Rest, c.Param("rest"))
	})
	for path, want := range map[string]string{"/files/": "[/][/]", "/files/a/b": "[/a/b][/a/b]"} {
		if got := serve421(t, s, "GET", path); got.body != want {
			t.Errorf("GET %s body %q, want %q", path, got.body, want)
		}
	}
}

// A catch-all at the root answers "/" with the value "/", as /files/*rest
// answers /files/; a route registered for "/" itself wins over it, and the
// other methods and the dispatch decision see it the same way.
func TestRootCatchAllAnswersTheRoot(t *testing.T) {
	r := routeSet("/*all")
	checkLookups(t, r, []lookupCase{
		{"/", "/*all", map[string]string{"all": "/"}},
		{"//", "/*all", map[string]string{"all": "/"}},
		{"/a", "/*all", map[string]string{"all": "/a"}},
		{"/a/b/", "/*all", map[string]string{"all": "/a/b/"}},
	})
	r = routeSet("/*all", "/")
	checkLookups(t, r, []lookupCase{
		{"/", "/", map[string]string{}},
		{"/a", "/*all", map[string]string{"all": "/a"}},
	})
	r = routeSet("/*all", "/a", "/:id")
	checkLookups(t, r, []lookupCase{
		{"/", "/*all", map[string]string{"all": "/"}},
		{"/a", "/a", map[string]string{}},
		{"/b", "/:id", map[string]string{"id": "b"}},
		{"/b/c", "/*all", map[string]string{"all": "/b/c"}},
	})

	s := New(Config{})
	s.GET("/*all", func(c *Context) error { return c.String(200, "[%s]", c.Param("all")) }).Async()
	s.POST("/x", noopHandler)
	for _, tc := range []struct {
		method, path string
		status       int
		body, allow  string
	}{
		{"GET", "/", 200, "[/]", ""},
		{"GET", "//", 200, "[/]", ""},
		{"HEAD", "/", 200, "", ""},
		{"OPTIONS", "/", 200, "", "GET, HEAD, OPTIONS"},
		{"POST", "/", 405, "405 Method Not Allowed", "GET, HEAD, OPTIONS"},
	} {
		got := serve421(t, s, tc.method, tc.path)
		if got.status != tc.status || (tc.method != "HEAD" && got.body != tc.body) || got.header("allow") != tc.allow {
			t.Errorf("%s %s = %d %q allow %q, want %d %q allow %q", tc.method, tc.path, got.status, got.body, got.header("allow"), tc.status, tc.body, tc.allow)
		}
	}
	a := &routerAdapter{server: s}
	if !a.RouteAsync("GET", "/") || !a.RouteAsync("HEAD", "/?x=1") {
		t.Error("RouteAsync does not see the async root catch-all at /")
	}
}

// findRootCatchAll is the out-of-line half of find's answer for "/": it
// appends the catch-all parameter only when the root has a catch-all child,
// and leaves params as they were when it has none.
func TestFindRootCatchAllContract(t *testing.T) {
	r := routeSet("/*all", "/a")
	root := r.trees[methodIndex("GET")]
	params := Params{{Key: "keep", Value: "1"}}
	handlers, fp, _ := findRootCatchAll(root, &params)
	if handlers == nil || fp != "/*all" {
		t.Fatalf("findRootCatchAll = %v %q, want the /*all route", handlers != nil, fp)
	}
	if len(params) != 2 || params[0] != (Param{Key: "keep", Value: "1"}) || params[1] != (Param{Key: "all", Value: "/"}) {
		t.Errorf("params = %v, want keep=1 then all=/", params)
	}

	for _, patterns := range [][]string{{"/a", "/:id"}, {"/a/*rest"}, {"/a"}} {
		r = routeSet(patterns...)
		root = r.trees[methodIndex("GET")]
		params = Params{{Key: "keep", Value: "1"}}
		if handlers, fp, async := findRootCatchAll(root, &params); handlers != nil || fp != "" || async || len(params) != 1 {
			t.Errorf("routes %v: findRootCatchAll = %v %q %v params %v, want no route and params unchanged", patterns, handlers != nil, fp, async, params)
		}
		if got, _ := lookup(r, "/"); got != "" {
			t.Errorf("routes %v: GET / reached %q, want no route", patterns, got)
		}
	}
}
