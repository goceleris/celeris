package static

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A path with a symlink that stays inside the Root is served as it was, by a
// lookup that cannot leave the Root (celeris#888): on Linux the kernel follows
// the link as it opens; where it will not (an absolute link, or macOS) the path
// is resolved and the result given to a lookup that follows no symlink. os.Root
// is for Windows and the rest, and for what those two refuse.
//
// Which way a request went is seen from outside, with no hook in the product.
// The testing package keeps a log of what a test stats and opens (go test uses it
// for its cache). os.OpenRoot writes "open <dir>" there. filepath.EvalSymlinks
// calls os.Lstat on every element of a path from the top, so resolving a path
// below the Root writes "stat <the Root's parent>". The kernel lookups write
// nothing. Each request is made in a child of this test binary run with
// -test.testlogfile.

const (
	routeEnv888 = "CELERIS_888_ROUTE"
	// routeBegins888 is stat-ed by the child just before the request: what the
	// log holds before it is the making of the middleware.
	routeBegins888 = "celeris888-request-begins"
)

type link888 int

const (
	noLink888 link888 = iota
	relativeLink888
	absoluteLink888
)

// route888 is the way a request must take.
type route888 struct {
	osRoot  bool // os.Root was used
	resolve bool // the path was resolved in user space
}

// inRootLinkRoute888 is the test; want says which way a platform takes.
// checkResolve false: only os.Root is checked.
func inRootLinkRoute888(t *testing.T, checkResolve bool, want func(link link888, conditional bool) route888) {
	t.Helper()
	if spec := os.Getenv(routeEnv888); spec != "" {
		routeChild888(t, strings.Split(spec, "\n"))
		return
	}
	test := t.Name()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := root888{root: filepath.Join(tmp, "release")}
	r.write(t, filepath.Join(r.root, "real", "f.txt"), []byte(insideBytes888), insideTime888)
	r.link(t, "real", "rel-dir")
	r.link(t, filepath.Join(r.root, "real"), "abs-dir")
	r.link(t, filepath.Join("real", "f.txt"), "rel.txt")
	r.link(t, filepath.Join(r.root, "real", "f.txt"), "abs.txt")
	current := filepath.Join(tmp, "current")
	if err := os.Symlink("release", current); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}

	tag := weakETag(insideTime888, int64(len(insideBytes888)))
	for _, p := range []struct {
		name, path string
		link       link888
	}{
		{"no-link", "/real/f.txt", noLink888},
		{"relative-directory-link", "/rel-dir/f.txt", relativeLink888},
		{"absolute-directory-link", "/abs-dir/f.txt", absoluteLink888},
		{"relative-file-link", "/rel.txt", relativeLink888},
		{"absolute-file-link", "/abs.txt", absoluteLink888},
	} {
		for _, root := range []struct{ name, dir string }{{"", r.root}, {"linked-root/", current}} {
			for _, conditional := range []bool{false, true} {
				status := "200"
				if conditional {
					status = "304"
				}
				t.Run(root.name+p.name+"/"+status, func(t *testing.T) {
					actions := filepath.Join(t.TempDir(), "actions")
					cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.count=1", "-test.v", "-test.testlogfile="+actions)
					cmd.Env = append(os.Environ(), routeEnv888+"="+root.dir+"\n"+p.path+"\n"+strconv.FormatBool(conditional))
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("child: %v\n%s", err, out)
					}
					body := insideBytes888
					if conditional {
						body = ""
					}
					said := fmt.Sprintf("ROUTE status=%s etag=%s body=%q err=<nil>", status, tag, body)
					if !strings.Contains(string(out), said+"\n") {
						t.Errorf("want %s, child said:\n%s", said, out)
					}
					log, err := os.ReadFile(actions)
					if err != nil {
						t.Fatal(err)
					}
					_, after, found := strings.Cut(string(log), "stat "+routeBegins888+"\n")
					if !found {
						t.Fatalf("the child's log has no start of the request:\n%s", log)
					}
					lines := strings.Split(after, "\n")
					got := route888{
						osRoot:  slices.Contains(lines, "open "+root.dir) || slices.Contains(lines, "open "+r.root),
						resolve: slices.Contains(lines, "stat "+tmp),
					}
					w := want(p.link, conditional)
					if !checkResolve {
						w.resolve = got.resolve
					}
					if got != w {
						t.Errorf("os.Root used %v, path resolved in user space %v; want %v and %v; the request did:\n%s",
							got.osRoot, got.resolve, w.osRoot, w.resolve, after)
					}
				})
			}
		}
	}
}

// routeChild888 makes the one request the parent asked for.
func routeChild888(t *testing.T, spec []string) {
	t.Helper()
	root, path := spec[0], spec[1]
	var hdr []string
	if spec[2] == "true" {
		hdr = []string{"if-none-match", weakETag(insideTime888, int64(len(insideBytes888)))}
	}
	mw := New(Config{Root: root})
	_, _ = os.Stat(routeBegins888)
	rec, err := get888(t, mw, path, hdr...)
	fmt.Printf("ROUTE status=%d etag=%s body=%q err=%v\n", rec.StatusCode, rec.Header("etag"), rec.Body, err)
}
