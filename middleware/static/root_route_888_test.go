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

// A path with a symlink that stays inside the Root is served as it was, and by
// os.Root: the single-call lookup refuses every symlink, and what it refuses
// goes to os.Root, never to an open or a stat by name (celeris#888).
//
// Which lookup ran is seen from outside, with no hook in the product. The
// testing package keeps a log of the files a test opens (go test uses it for its
// cache), os.OpenRoot reports to it as "open <dir>", and the single-call lookup
// does not. So each request is made in a child of this test binary run with
// -test.testlogfile, and a line that opens the Root says os.Root was used.

const routeEnv888 = "CELERIS_888_ROUTE"

// inRootLinkRoute888 is the test; fastLookup says that the platform has a
// single-call lookup, so that a path with no symlink must not use os.Root.
func inRootLinkRoute888(t *testing.T, fastLookup bool) {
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

	type request struct {
		name, root, path string
		conditional      bool
		osRoot           bool // the lookup that must have answered
	}
	var requests []request
	for _, p := range []struct{ name, path string }{
		{"relative-directory-link", "/rel-dir/f.txt"},
		{"absolute-directory-link", "/abs-dir/f.txt"},
		{"relative-file-link", "/rel.txt"},
		{"absolute-file-link", "/abs.txt"},
	} {
		requests = append(requests,
			request{p.name + "/200", r.root, p.path, false, true},
			request{p.name + "/304", r.root, p.path, true, true})
	}
	requests = append(requests,
		// the control: no symlink, so no os.Root where there is a faster way
		request{"no-link/200", r.root, "/real/f.txt", false, !fastLookup},
		request{"no-link/304", r.root, "/real/f.txt", true, !fastLookup},
		// current -> release: the Root's own link is no reason for os.Root.
		// The 304 looks the path up beneath a handle of the Root, the 200
		// resolves the Root first. A link below it still goes to os.Root.
		request{"linked-root/304", current, "/real/f.txt", true, !fastLookup},
		request{"linked-root/200", current, "/real/f.txt", false, !fastLookup},
		request{"linked-root-and-link-below/304", current, "/rel-dir/f.txt", true, true},
		request{"linked-root-and-link-below/200", current, "/rel-dir/f.txt", false, true},
	)

	tag := weakETag(insideTime888, int64(len(insideBytes888)))
	for _, q := range requests {
		t.Run(q.name, func(t *testing.T) {
			actions := filepath.Join(t.TempDir(), "actions")
			cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.count=1", "-test.v", "-test.testlogfile="+actions)
			cmd.Env = append(os.Environ(), routeEnv888+"="+q.root+"\n"+q.path+"\n"+strconv.FormatBool(q.conditional))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("child: %v\n%s", err, out)
			}
			want := fmt.Sprintf("ROUTE status=200 etag=%s body=%q err=<nil>", tag, insideBytes888)
			if q.conditional {
				want = fmt.Sprintf("ROUTE status=304 etag=%s body=%q err=<nil>", tag, "")
			}
			if !strings.Contains(string(out), want+"\n") {
				t.Errorf("want %s, child said:\n%s", want, out)
			}
			log, err := os.ReadFile(actions)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(log), "\n")
			osRoot := slices.Contains(lines, "open "+q.root) || slices.Contains(lines, "open "+r.root)
			if osRoot != q.osRoot {
				t.Errorf("os.Root used: %v, want %v; the child's actions:\n%s", osRoot, q.osRoot, log)
			}
		})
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
	rec, err := get888(t, New(Config{Root: root}), path, hdr...)
	fmt.Printf("ROUTE status=%d etag=%s body=%q err=%v\n", rec.StatusCode, rec.Header("etag"), rec.Body, err)
}
