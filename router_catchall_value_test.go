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
	r := routeSet("/files/*rest", "/a/b/*tail", "/m/x*mid")
	checkLookups(t, r, []lookupCase{
		{"/files/", "/files/*rest", map[string]string{"rest": "/"}},
		{"/files//", "/files/*rest", map[string]string{"rest": "/"}},
		{"/files/a", "/files/*rest", map[string]string{"rest": "/a"}},
		{"/files/a/b", "/files/*rest", map[string]string{"rest": "/a/b"}},
		{"/files/a/", "/files/*rest", map[string]string{"rest": "/a/"}},
		{"/a/b/", "/a/b/*tail", map[string]string{"tail": "/"}},
		{"/a/b/c", "/a/b/*tail", map[string]string{"tail": "/c"}},
		{"/m/x", "/m/x*mid", map[string]string{"mid": "/"}},
		{"/m/xy", "/m/x*mid", map[string]string{"mid": "/y"}},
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

// Static serves what it served before at the exact prefix: its tail is "/"
// now, where it was "", and both name the root of the directory.
func TestStaticAtTheExactPrefix(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{})
	s.Static("/assets", dir)
	g := s.Group("/g")
	g.Static("/assets", dir)
	// The exact prefix, however many slashes, answers as the directory does:
	// never the 200 of a file, and the same before the tail took the "/" form.
	for _, p := range []string{"/assets/", "//assets//", "/g/assets/"} {
		if got := serve421(t, s, "GET", p); got.status != 400 {
			t.Errorf("GET %s = %d, want 400 (invalid file path, as for an empty tail)", p, got.status)
		}
	}
	if got := serve421(t, s, "GET", "/assets/a.txt"); got.status != 200 || got.body != "A" {
		t.Errorf("GET /assets/a.txt = %d %q, want 200 A", got.status, got.body)
	}
	if got := serve421(t, s, "GET", "/g/assets/a.txt"); got.status != 200 || got.body != "A" {
		t.Errorf("GET /g/assets/a.txt = %d %q, want 200 A", got.status, got.body)
	}
	// The directory itself is never a 200 body, at "/assets/" as at "/assets/.".
	if a, b := serve421(t, s, "GET", "/assets/"), serve421(t, s, "GET", "/assets/."); a.status != b.status || a.status == 200 {
		t.Errorf("GET /assets/ = %d, GET /assets/. = %d, want the same status and not 200", a.status, b.status)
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
