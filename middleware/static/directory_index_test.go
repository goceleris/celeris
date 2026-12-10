package static

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/internal/testutil"
)

// What the middleware does for a request that names a directory, as the docs
// state it: the directory's Config.Index file (default index.html) is served at
// the directory URL, with or without a trailing slash, at the root of the site
// and of a Prefix, for GET and HEAD; a directory without that file is passed to
// the next handler (a 404 by default) unless Browse lists it.
func TestDirectoryRequests(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", "ROOT-INDEX")
	write("main.html", "ROOT-MAIN")
	write("a.txt", "A")
	write("sub/index.html", "SUB-INDEX")
	write("empty/x.txt", "X")
	mapfs := fstest.MapFS{
		"index.html":     {Data: []byte("ROOT-INDEX")},
		"main.html":      {Data: []byte("ROOT-MAIN")},
		"a.txt":          {Data: []byte("A")},
		"sub/index.html": {Data: []byte("SUB-INDEX")},
		"empty/x.txt":    {Data: []byte("X")},
	}
	next := func(c *celeris.Context) error { return c.String(404, "next") }

	type want struct {
		status int
		body   string // "" is not compared; "next" is the next handler
	}
	for _, src := range []struct {
		name string
		set  func(*Config)
	}{
		{"Root", func(c *Config) { c.Root = dir }},
		{"FS", func(c *Config) { c.FS = mapfs }},
	} {
		for _, tc := range []struct {
			name string
			cfg  Config
			reqs map[string]want
		}{
			{"default", Config{}, map[string]want{
				"/": {200, "ROOT-INDEX"}, "/sub": {200, "SUB-INDEX"}, "/sub/": {200, "SUB-INDEX"},
				"/empty": {404, "next"}, "/empty/": {404, "next"}, "/a.txt": {200, "A"},
			}},
			{"Prefix /static", Config{Prefix: "/static"}, map[string]want{
				"/static": {200, "ROOT-INDEX"}, "/static/": {200, "ROOT-INDEX"}, "/static/sub/": {200, "SUB-INDEX"},
				"/static/empty/": {404, "next"}, "/": {404, "next"},
			}},
			{"Index main.html", Config{Index: "main.html"}, map[string]want{
				"/": {200, "ROOT-MAIN"}, "/sub/": {404, "next"},
			}},
			{"Browse", Config{Browse: true}, map[string]want{
				"/": {200, "ROOT-INDEX"}, "/sub/": {200, "SUB-INDEX"}, "/empty/": {200, "x.txt"},
			}},
		} {
			cfg := tc.cfg
			src.set(&cfg)
			chain := []celeris.HandlerFunc{New(cfg), next}
			for path, w := range tc.reqs {
				for _, method := range []string{"GET", "HEAD"} {
					rec, err := testutil.RunChain(t, chain, method, path)
					if err != nil {
						t.Errorf("%s/%s %s %s: %v", src.name, tc.name, method, path, err)
						continue
					}
					if rec.StatusCode != w.status {
						t.Errorf("%s/%s %s %s = %d, want %d", src.name, tc.name, method, path, rec.StatusCode, w.status)
						continue
					}
					if method == "GET" && w.body != "" && w.body != "next" && !strings.Contains(rec.BodyString(), w.body) {
						t.Errorf("%s/%s GET %s body %q, want it to hold %q", src.name, tc.name, path, rec.BodyString(), w.body)
					}
					if w.body == "next" && rec.BodyString() != "next" && method == "GET" {
						t.Errorf("%s/%s GET %s body %q, want the next handler's", src.name, tc.name, path, rec.BodyString())
					}
				}
			}
		}
	}
}

// Only GET and HEAD are served: any other method for a directory URL goes on to
// the next handler.
func TestDirectoryRequestOtherMethodsGoOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("ROOT-INDEX"), 0o600); err != nil {
		t.Fatal(err)
	}
	chain := []celeris.HandlerFunc{New(Config{Root: dir}), func(c *celeris.Context) error { return c.String(404, "next") }}
	for _, method := range []string{"OPTIONS", "POST", "PUT", "DELETE"} {
		rec, err := testutil.RunChain(t, chain, method, "/")
		if err != nil || rec.StatusCode != 404 || rec.BodyString() != "next" {
			t.Errorf("%s /: status %d body %q err %v, want the next handler's 404", method, rec.StatusCode, rec.BodyString(), err)
		}
	}
}
