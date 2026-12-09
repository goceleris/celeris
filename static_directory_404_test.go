package celeris

import (
	"os"
	"path/filepath"
	"testing"
)

// Server.Static and RouteGroup.Static serve files, never a directory and never
// an index file: a request for a directory, with or without an index.html in it,
// is a 404, at the root of the prefix ("/" or "/assets/") and below it, for GET
// and HEAD. (The static middleware is the one that serves an index file.)
func TestStaticDirectoryIsNotFound(t *testing.T) {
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
	write("a.txt", "A")
	write("index.html", "ROOT-INDEX")
	write("sub/b.txt", "B")
	write("sub/index.html", "SUB-INDEX")
	write("empty/.keep.txt", "K") // a directory with no index file

	for name, build := range map[string]func(*Server) string{
		`Server.Static("/")`:       func(s *Server) string { s.Static("/", dir); return "" },
		`Server.Static("/assets")`: func(s *Server) string { s.Static("/assets", dir); return "/assets" },
		`RouteGroup.Static`:        func(s *Server) string { s.Group("/g").Static("/assets", dir); return "/g/assets" },
		`Group("/").Static("/")`:   func(s *Server) string { s.Group("/").Static("/", dir); return "" },
	} {
		s := New(Config{})
		base := build(s)
		for _, rel := range []string{"/", "/sub/", "/sub", "/empty/", "/empty", "/sub/."} {
			p := base + rel
			if base == "" && rel == "/" {
				p = "/"
			}
			for _, method := range []string{"GET", "HEAD"} {
				if got := serve421(t, s, method, p); got.status != 404 {
					t.Errorf("%s: %s %s = %d %q, want 404", name, method, p, got.status, got.body)
				}
			}
		}
		// A file is served, and the index file only as the file it is.
		for rel, want := range map[string]string{"/a.txt": "A", "/sub/b.txt": "B", "/index.html": "ROOT-INDEX", "/sub/index.html": "SUB-INDEX"} {
			if got := serve421(t, s, "GET", base+rel); got.status != 200 || got.body != want {
				t.Errorf("%s: GET %s = %d %q, want 200 %q", name, base+rel, got.status, got.body, want)
			}
			if got := serve421(t, s, "HEAD", base+rel); got.status != 200 {
				t.Errorf("%s: HEAD %s = %d, want 200", name, base+rel, got.status)
			}
		}
		// OPTIONS on a path the route answers is the automatic 200 with Allow.
		if got := serve421(t, s, "OPTIONS", base+"/"); got.status != 200 || got.header("allow") != "GET, HEAD, OPTIONS" {
			t.Errorf("%s: OPTIONS %s/ = %d allow %q", name, base, got.status, got.header("allow"))
		}
	}
}

// Context.FileFromDir, the public call under Static, still answers a directory
// with the 400 it always did.
func TestFileFromDirDirectoryStaysBadRequest(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{})
	s.GET("/d", func(c *Context) error { return c.FileFromDir(dir, "") })
	if got := serve421(t, s, "GET", "/d"); got.status != 400 {
		t.Errorf("FileFromDir of a directory = %d, want 400", got.status)
	}
}
