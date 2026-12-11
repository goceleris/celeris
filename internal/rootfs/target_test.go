package rootfs

import (
	"strings"
	"testing"

	"github.com/goceleris/celeris/internal/ctxkit"
)

func TestLinkedPath(t *testing.T) {
	for _, c := range []struct {
		link string
		size int
		ok   bool
	}{
		{"/srv/site/a.js", 4096, true},
		{"/", 4096, true},
		{"/srv/site/a (deleted) b", 4096, true},
		{"/srv/site/a.js (deleted)", 4096, false}, // removed or replaced since
		{"", 4096, false},
		{"pipe:[1234]", 4096, false},
		{"(unreachable)/a", 4096, false},
		{"/abcdefg", 8, false}, // as long as the buffer: it may have been cut
		{"/abcdef", 8, true},
	} {
		got, ok := linkedPath([]byte(c.link), c.size)
		if ok != c.ok || (ok && got != c.link) {
			t.Errorf("linkedPath(%q, %d) = %q, %v, want ok %v", c.link, c.size, got, ok, c.ok)
		}
	}
}

// Only the part of a target below the base is judged: what is above it is the
// operator's.
func TestAllowed(t *testing.T) {
	for _, c := range []struct {
		target, root string
		want         bool
		asksRoot     bool
	}{
		{"/srv/site/a/b.js", "/srv/site", true, false},
		{"/srv/site/.well-known/x", "/srv/site", true, false},
		{"/srv/site/.env", "/srv/site", false, true},
		{"/srv/site/a/.git/config", "/srv/site", false, true},
		{"/home/u/.local/site/a.js", "/home/u/.local/site", true, true},
		{"/home/u/.local/site/.env", "/home/u/.local/site", false, true},
		{"/.hidden/a", "/", false, true},
		{"/a/.b", "/a/", false, true},
		// not below the root it was asked about: cannot be judged
		{"/elsewhere/.x/a", "/srv/site", false, true},
		{"/srv/site-other/.x", "/srv/site", false, true},
	} {
		asked := false
		root := func() (string, bool) { asked = true; return c.root, true }
		if got := allowed(c.target, root, ctxkit.HiddenPath); got != c.want || asked != c.asksRoot {
			t.Errorf("allowed(%q below %q) = %v (root asked %v), want %v (%v)", c.target, c.root, got, asked, c.want, c.asksRoot)
		}
	}
	// A rule with an exception, as the static middleware's for an Index with a
	// directory in it: on the whole path the exception matches across root's own
	// name; below root it does not, and the file is hidden.
	exceptIndex := func(rel string) bool {
		if rel == "d/.index.html" || strings.HasSuffix(rel, "/d/.index.html") {
			rel = strings.TrimSuffix(rel, "d/.index.html")
		}
		return ctxkit.HiddenPath(rel)
	}
	if allowed("/srv/x/d/.index.html", func() (string, bool) { return "/srv/x/d", true }, exceptIndex) {
		t.Error("a dot file below root that only the whole path's exception allows: want it refused")
	}
	if !allowed("/srv/x/d/.index.html", func() (string, bool) { return "/srv/x", true }, exceptIndex) {
		t.Error("the excepted Index below root: want it allowed")
	}
	unknown := func() (string, bool) { return "", false }
	if allowed("/srv/.x/a", unknown, ctxkit.HiddenPath) {
		t.Error("a hidden element and no root to compare with: want it refused")
	}
	if !allowed("/srv/.x/"+strings.Repeat("a", 10), unknown, nil) {
		t.Error("no hidden rule: want it allowed")
	}
}
