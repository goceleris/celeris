package static

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/celeristest"
)

// Tests for a Root that is itself a symlink (current -> release-N). The link is
// the operator's own configuration and is followed afresh by every request;
// what is below it is still looked up without following a symlink out
// (celeris#888).

// repoint888 makes the symlink name point to target.
func repoint888(t *testing.T, target, name string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		// Windows does not rename over a directory link.
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.Symlink(target, name+".new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(name+".new", name); err != nil {
		t.Fatal(err)
	}
}

// TestRootLinkRepointedBetweenRequests888: the Root link is moved to another
// release between two requests, and the second is answered from the new one.
// The old release stays on disk, so a handle of the Root kept from the first
// request would still find it.
func TestRootLinkRepointedBetweenRequests888(t *testing.T) {
	tmp := t.TempDir()
	// A temporary directory may itself be reached through a symlink; here only
	// "current" is one.
	tmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	r := root888{root: tmp}
	files := []string{"f.txt", "a/b/f.txt", "a/b/c/d/f.txt"}
	releases := []struct {
		dir, body string
		mod       time.Time
	}{
		{"release-1", "first", insideTime888},
		{"release-2", "second release", insideTime888.Add(time.Hour)},
	}
	for _, rel := range releases {
		for _, f := range files {
			p := filepath.Join(tmp, rel.dir, filepath.FromSlash(f))
			r.write(t, p, []byte(rel.body), rel.mod)
			r.write(t, p+".gz", []byte("gz of "+rel.body), rel.mod)
		}
	}
	current := filepath.Join(tmp, "current")
	if err := os.Symlink("release-1", current); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
	for _, compress := range []bool{false, true} {
		repoint888(t, "release-1", current)
		mw := New(Config{Root: current, Compress: compress})
		var hdr []string
		body := func(i int) string { return releases[i].body }
		if compress {
			hdr = []string{"accept-encoding", "br, gzip"}
			body = func(i int) string { return "gz of " + releases[i].body }
		}
		tag := func(i int) string { return weakETag(releases[i].mod, int64(len(body(i)))) }
		// check asks for every file: a validator of release i is a 304 for it,
		// and the validator of the other release, or none, gets its bytes.
		check := func(now, other int) {
			t.Helper()
			for _, f := range files {
				rec, err := get888(t, mw, "/"+f, append([]string{"if-none-match", tag(now)}, hdr...)...)
				if err != nil || rec.StatusCode != 304 || rec.Header("etag") != tag(now) {
					t.Errorf("compress %v, %s, %s: its own tag: status %d etag %q err %v, want 304 %q",
						compress, releases[now].dir, f, rec.StatusCode, rec.Header("etag"), err, tag(now))
				}
				for _, cond := range [][]string{nil, {"if-none-match", tag(other)}} {
					rec, err := get888(t, mw, "/"+f, append(append([]string{}, cond...), hdr...)...)
					if err != nil || rec.StatusCode != 200 || string(rec.Body) != body(now) || rec.Header("etag") != tag(now) {
						t.Errorf("compress %v, %s, %s, %v: status %d body %q etag %q err %v, want 200 %q",
							compress, releases[now].dir, f, cond, rec.StatusCode, rec.Body, rec.Header("etag"), err, body(now))
					}
				}
			}
		}
		check(0, 1)
		repoint888(t, "release-2", current)
		check(1, 0)
	}
}

// TestLinkedRootLinkOutIsRefused888: the Root is a symlink, which is followed,
// and a symlink inside it points out of it, which is not: no 304, no bytes and
// none of the target's validators.
func TestLinkedRootLinkOutIsRefused888(t *testing.T) {
	r := newRoot888(t)
	resolved, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		t.Fatal(err)
	}
	r.root = resolved
	outside := filepath.Join(filepath.Dir(resolved), "outside")
	r.write(t, filepath.Join(r.root, "a", "b", "plain.txt"), []byte(insideBytes888), insideTime888)
	r.link(t, filepath.Join(outside, "secret.txt"), "leak.txt")
	r.link(t, filepath.Join("..", "..", "outside", "secret.txt"), filepath.Join("a", "leak.txt"))
	r.link(t, outside, filepath.Join("a", "abs-dir"))
	r.link(t, filepath.Join("..", "..", "..", "outside"), filepath.Join("a", "b", "rel-dir"))
	current := filepath.Join(filepath.Dir(resolved), "current")
	if err := os.Symlink("root", current); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
	mw := New(Config{Root: current, MaxAge: time.Hour})

	// the control: the link of the Root itself is followed
	tag := weakETag(insideTime888, int64(len(insideBytes888)))
	rec, err := get888(t, mw, "/a/b/plain.txt", "if-none-match", tag)
	if err != nil || rec.StatusCode != 304 || rec.Header("etag") != tag {
		t.Fatalf("a file below the linked Root: status %d etag %q err %v, want 304", rec.StatusCode, rec.Header("etag"), err)
	}

	conds := conditions888()
	conds["unconditional"] = nil
	conds["if-modified-since-exact"] = []string{"if-modified-since", secretTime888.Format(http.TimeFormat)}
	for _, path := range []string{"/leak.txt", "/a/leak.txt", "/a/abs-dir/secret.txt", "/a/b/rel-dir/secret.txt"} {
		for cond, hdr := range conds {
			t.Run(path[1:]+"/"+cond, func(t *testing.T) {
				rec, err := get888(t, mw, path, hdr...)
				if outsideValidators888(rec) {
					t.Errorf("status %d carries the file outside the Root: etag %q, body %q", rec.StatusCode, rec.Header("etag"), rec.Body)
				}
				if !refused888(rec, err) {
					t.Errorf("status %d err %v, want the request passed on, as for a name that is not there", rec.StatusCode, err)
				}
				for _, h := range []string{"etag", "last-modified", "cache-control"} {
					if v := rec.Header(h); v != "" {
						t.Errorf("%s %q on a refused request, want none", h, v)
					}
				}
			})
		}
	}
}

// A symlink inside the Root is served with the content type of the file it leads
// to, relative or absolute, as before.
func TestContentTypeThroughALinkIsTheTargets888(t *testing.T) {
	r := newRoot888(t)
	r.write(t, filepath.Join(r.root, "real", "page.css"), []byte(insideBytes888), insideTime888)
	r.link(t, filepath.Join("real", "page.css"), "rel.js")
	r.link(t, filepath.Join(r.root, "real", "page.css"), "abs.js")
	r.link(t, "rel.js", "chain")
	root, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, served := range []string{r.root, root} {
		mw := New(Config{Root: served})
		for _, p := range []string{"/real/page.css", "/rel.js", "/abs.js", "/chain"} {
			rec, err := get888(t, mw, p)
			if err != nil || rec.StatusCode != 200 || !strings.HasPrefix(rec.Header("content-type"), "text/css") {
				t.Errorf("GET %s: status %d content-type %q err %v, want 200 text/css", p, rec.StatusCode, rec.Header("content-type"), err)
			}
		}
	}
}

// A FIFO reached through a symlink inside the Root does not hold the request,
// with a validator or without one.
func TestFIFOThroughALinkDoesNotBlock888(t *testing.T) {
	skipWindows888(t)
	r := newRoot888(t)
	root, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		t.Fatal(err)
	}
	r.root = root
	r.write(t, filepath.Join(r.root, "dir", "f.txt"), []byte(insideBytes888), insideTime888)
	if err := mkfifo888(filepath.Join(r.root, "dir", "pipe")); err != nil {
		t.Skip(err)
	}
	r.link(t, "dir", "via")
	r.link(t, filepath.Join("dir", "pipe"), "to-pipe")
	r.link(t, filepath.Join(r.root, "dir", "pipe"), "to-pipe-abs")
	mw := New(Config{Root: r.root})
	conds := conditions888()
	conds["unconditional"] = nil
	for _, p := range []string{"/dir/pipe", "/via/pipe", "/to-pipe", "/to-pipe-abs"} {
		for cond, hdr := range conds {
			rec := within888(t, "GET "+p+" "+cond, 5*time.Second, func() *celeristest.ResponseRecorder {
				rec, _ := get888(t, mw, p, hdr...)
				return rec
			})
			if rec.StatusCode != 0 || len(rec.Body) != 0 {
				t.Errorf("GET %s %s: status %d body %q, want it passed on as a missing file", p, cond, rec.StatusCode, rec.Body)
			}
		}
	}
}
