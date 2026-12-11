package static

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/internal/rootfs/swaptest"
)

// Tests for celeris#888: the Root 304 took its ETag and Last-Modified from an
// os.Stat made before the check that the path is inside the Root. A symlink in
// the path at the time of the stat, gone by the time of the check, put the size
// and mtime of a file outside the Root into the 304.

var insideTime888 = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

const insideBytes888 = "inside"

// fastLookup888 says that the platform looks a path up in one call that needs
// only the permission to search the directories on the way.
const fastLookup888 = runtime.GOOS == "linux" || runtime.GOOS == "darwin"

// outsideValidators888 reports that the response says something about the file
// outside the Root.
func outsideValidators888(rec *celeristest.ResponseRecorder) bool {
	return rec.Header("etag") == weakETag(secretTime888, int64(len(secretBytes888))) ||
		rec.Header("last-modified") == secretTime888.UTC().Format(http.TimeFormat) ||
		string(rec.Body) == string(secretBytes888)
}

// conditions888 are the conditional headers a request is made with: "*", the
// tag of the outside file, and a date after both files.
func conditions888() map[string][]string {
	return map[string][]string{
		"star":              {"if-none-match", "*"},
		"outside-tag":       {"if-none-match", weakETag(secretTime888, int64(len(secretBytes888)))},
		"if-modified-since": {"if-modified-since", secretTime888.Add(time.Hour).Format(http.TimeFormat)},
	}
}

// TestRoot304SwapBetweenStatAndCheck888: the element is a symlink out of the
// Root when the path is first stat-ed, and the real thing by the time of the
// containment check (serveOSHook runs between the two).
func TestRoot304SwapBetweenStatAndCheck888(t *testing.T) {
	cases := []struct {
		name string
		// swapped is the element of the path that is a symlink at first, and
		// file the file below the Root once it is not.
		swapped, file, path string
	}{
		{"the-file", "f.txt", "f.txt", "/f.txt"},
		{"parent-directory", "a", "a/f.txt", "/a/f.txt"},
		{"deep-parent-directory", "a/b/c", "a/b/c/f.txt", "/a/b/c/f.txt"},
		{"directory-index", "a", "a/index.html", "/a/"},
	}
	for _, tc := range cases {
		for cond, hdr := range conditions888() {
			t.Run(tc.name+"/"+cond, func(t *testing.T) {
				r := newRoot888(t)
				file := filepath.FromSlash(tc.file)
				swapped := filepath.Join(r.root, filepath.FromSlash(tc.swapped))
				// the real tree is built under the Root, then moved aside
				r.write(t, filepath.Join(r.root, file), []byte(insideBytes888), insideTime888)
				aside := filepath.Join(r.root, "aside")
				if err := os.Rename(swapped, aside); err != nil {
					t.Fatal(err)
				}
				// and the same names outside, which the symlink leads to
				target := filepath.Join(r.outside, "tree")
				rest, err := filepath.Rel(filepath.FromSlash(tc.swapped), file)
				if err != nil {
					t.Fatal(err)
				}
				r.write(t, filepath.Join(target, rest), secretBytes888, secretTime888)
				r.link(t, target, filepath.FromSlash(tc.swapped))

				ran := false
				serveOSHook = func() {
					ran = true
					if err := os.Rename(swapped, swapped+".link"); err != nil {
						t.Error(err)
					}
					if err := os.Rename(aside, swapped); err != nil {
						t.Error(err)
					}
				}
				t.Cleanup(func() { serveOSHook = nil })
				rec, err := get888(t, New(Config{Root: r.root, MaxAge: time.Hour}), tc.path, hdr...)
				if !ran {
					t.Fatalf("the swap did not run (status %d, err %v)", rec.StatusCode, err)
				}
				if outsideValidators888(rec) {
					t.Fatalf("status %d carries the file outside the Root: etag %q, last-modified %q",
						rec.StatusCode, rec.Header("etag"), rec.Header("last-modified"))
				}
				// The file that is there now is inside, so it is answered.
				want := weakETag(insideTime888, int64(len(insideBytes888)))
				if err != nil || rec.Header("etag") != want {
					t.Errorf("status %d etag %q err %v, want the inside file's %q", rec.StatusCode, rec.Header("etag"), err, want)
				}
			})
		}
	}
}

// TestRoot304SwapAfterStat888: the other order. The path is real when it is
// first stat-ed and a symlink out of the Root afterwards.
func TestRoot304SwapAfterStat888(t *testing.T) {
	for cond, hdr := range conditions888() {
		t.Run(cond, func(t *testing.T) {
			r := newRoot888(t)
			r.write(t, filepath.Join(r.root, "a", "f.txt"), []byte(insideBytes888), insideTime888)
			r.write(t, filepath.Join(r.outside, "tree", "f.txt"), secretBytes888, secretTime888)
			spare := filepath.Join(r.root, "spare")
			r.link(t, filepath.Join(r.outside, "tree"), "spare")
			ran := false
			serveOSHook = func() {
				ran = true
				a := filepath.Join(r.root, "a")
				if err := os.Rename(a, a+".was"); err != nil {
					t.Error(err)
				}
				if err := os.Rename(spare, a); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(func() { serveOSHook = nil })
			rec, _ := get888(t, New(Config{Root: r.root, MaxAge: time.Hour}), "/a/f.txt", hdr...)
			if !ran {
				t.Fatal("the swap did not run")
			}
			if outsideValidators888(rec) {
				t.Errorf("status %d carries the file outside the Root: etag %q, body %q", rec.StatusCode, rec.Header("etag"), rec.Body)
			}
		})
	}
}

// stress888 exchanges root/<swapped> with a symlink to outside while four
// goroutines send requests for path, and reports how many answers said anything
// about what is outside. inside says that an answer came from the real tree.
func stress888(t *testing.T, r root888, swapped, linkTarget string, mw celeris.HandlerFunc, path string,
	requestsOf [][]string, outside, inside func(rec *celeristest.ResponseRecorder, err error) bool,
) {
	t.Helper()
	r.link(t, linkTarget, "spare")
	stop := swaptest.Start(t, filepath.Join(r.root, swapped), filepath.Join(r.root, "spare"))
	var seenInside, seenOther, bad, requests atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(20 * time.Second)
	// At least 400 requests, and until both states of the tree have been seen:
	// a run in which no exchange was noticed would prove nothing.
	for range 4 {
		wg.Go(func() {
			for i := 0; (requests.Add(1) <= 400 || seenInside.Load() == 0 || seenOther.Load() == 0) && time.Now().Before(deadline); i++ {
				hdr := requestsOf[i%len(requestsOf)]
				opts := []celeristest.Option{celeristest.WithHandlers(mw)}
				for j := 0; j+1 < len(hdr); j += 2 {
					opts = append(opts, celeristest.WithHeader(hdr[j], hdr[j+1]))
				}
				ctx, rec := celeristest.NewContext("GET", path, opts...)
				err := ctx.Next()
				switch {
				case outside(rec, err):
					bad.Add(1)
				case inside(rec, err):
					seenInside.Add(1)
				default:
					seenOther.Add(1)
				}
				celeristest.ReleaseContext(ctx)
			}
		})
	}
	wg.Wait()
	exchanges := stop()
	t.Logf("%d exchanges: from inside %d, refused or missing %d, from outside %d", exchanges, seenInside.Load(), seenOther.Load(), bad.Load())
	if n := bad.Load(); n != 0 {
		t.Errorf("%d answers carried something from outside the Root", n)
	}
	if seenInside.Load() == 0 || seenOther.Load() == 0 {
		t.Errorf("from inside %d, other %d: the run did not see both states of the tree", seenInside.Load(), seenOther.Load())
	}
}

// TestRoot304SwapStress888: a directory of the path is exchanged with a symlink
// out of the Root while conditional requests run, with no hook. The Root is
// taken as the temporary directory names it (on macOS through /var, a symlink),
// with its own symlinks resolved (the single-call lookup of the whole path), and
// as a symlink to it (the lookup beneath a handle of the Root). In the
// in-root-link cases the request names the directory through a symlink that
// stays inside the Root, relative or absolute.
func TestRoot304SwapStress888(t *testing.T) {
	for _, tc := range []struct {
		name, file, path        string
		resolveRoot, linkedRoot bool
		via                     string // see via888
	}{
		{"depth2", "a/f.txt", "/a/f.txt", false, false, ""},
		{"depth4", "a/b/c/f.txt", "/a/b/c/f.txt", false, false, ""},
		{"depth2-resolved-root", "a/f.txt", "/a/f.txt", true, false, ""},
		{"depth4-resolved-root", "a/b/c/f.txt", "/a/b/c/f.txt", true, false, ""},
		{"depth2-linked-root", "a/f.txt", "/a/f.txt", true, true, ""},
		{"depth4-linked-root", "a/b/c/f.txt", "/a/b/c/f.txt", true, true, ""},
		{"in-root-link-relative", "a/f.txt", "/via/f.txt", true, false, "relative"},
		{"in-root-link-absolute", "a/f.txt", "/via/f.txt", true, false, "absolute"},
		{"in-root-link-relative-linked-root", "a/b/c/f.txt", "/via/b/c/f.txt", true, true, "relative"},
		{"in-root-link-absolute-linked-root", "a/b/c/f.txt", "/via/b/c/f.txt", true, true, "absolute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRoot888(t)
			if tc.resolveRoot {
				root, err := filepath.EvalSymlinks(r.root)
				if err != nil {
					t.Fatal(err)
				}
				r.root = root
			}
			r.write(t, filepath.Join(r.root, filepath.FromSlash(tc.file)), []byte(insideBytes888), insideTime888)
			r.write(t, filepath.Join(r.outside, "tree", filepath.FromSlash(strings.TrimPrefix(tc.file, "a/"))), secretBytes888, secretTime888)
			via888(t, r, tc.via)
			var reqs [][]string
			for _, hdr := range conditions888() {
				reqs = append(reqs, hdr)
			}
			want := weakETag(insideTime888, int64(len(insideBytes888)))
			served := r.root
			if tc.linkedRoot {
				served = r.root + "-current"
				if err := os.Symlink(r.root, served); err != nil {
					t.Skipf("symlinks are not available here: %v", err)
				}
			}
			stress888(t, r, "a", filepath.Join(r.outside, "tree"), New(Config{Root: served, MaxAge: time.Hour}), tc.path, reqs,
				func(rec *celeristest.ResponseRecorder, _ error) bool { return outsideValidators888(rec) },
				func(rec *celeristest.ResponseRecorder, _ error) bool { return rec.Header("etag") == want })
		})
	}
}

// via888 adds <root>/via, a symlink to <root>/a, the directory the swap tests
// exchange: "relative" or "absolute"; "" adds nothing.
func via888(t *testing.T, r root888, kind string) {
	t.Helper()
	switch kind {
	case "relative":
		r.link(t, "a", "via")
	case "absolute":
		r.link(t, filepath.Join(r.root, "a"), "via")
	}
}

// TestRootSendSwapStress888: the same for requests that send the file.
func TestRootSendSwapStress888(t *testing.T) {
	for _, tc := range []struct{ name, path, via string }{
		{"plain", "/a/f.txt", ""},
		{"in-root-link-relative", "/via/f.txt", "relative"},
		{"in-root-link-absolute", "/via/f.txt", "absolute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRoot888(t)
			root, err := filepath.EvalSymlinks(r.root)
			if err != nil {
				t.Fatal(err)
			}
			r.root = root
			r.write(t, filepath.Join(r.root, "a", "f.txt"), []byte(insideBytes888), insideTime888)
			r.write(t, filepath.Join(r.outside, "tree", "f.txt"), secretBytes888, secretTime888)
			via888(t, r, tc.via)
			stress888(t, r, "a", filepath.Join(r.outside, "tree"), New(Config{Root: r.root}), tc.path,
				[][]string{nil, {"if-none-match", `"other"`}},
				func(rec *celeristest.ResponseRecorder, _ error) bool { return outsideValidators888(rec) },
				func(rec *celeristest.ResponseRecorder, _ error) bool { return string(rec.Body) == insideBytes888 })
		})
	}
}

// TestRootBrowseSwapStress888: the directory listing was read by name after the
// containment check as well.
func TestRootBrowseSwapStress888(t *testing.T) {
	r := newRoot888(t)
	r.write(t, filepath.Join(r.root, "a", "b", "inside-name.txt"), []byte(insideBytes888), insideTime888)
	r.write(t, filepath.Join(r.outside, "tree", "b", "outside-name.txt"), secretBytes888, secretTime888)
	has := func(name string) func(rec *celeristest.ResponseRecorder, err error) bool {
		return func(rec *celeristest.ResponseRecorder, _ error) bool { return strings.Contains(string(rec.Body), name) }
	}
	stress888(t, r, "a", filepath.Join(r.outside, "tree"), New(Config{Root: r.root, Browse: true}), "/a/b/",
		[][]string{nil}, has("outside-name.txt"), has("inside-name.txt"))
}

// TestRoot304RootRepointed888: a Root that is a symlink to the current release
// is followed on every request, so a conditional request is answered from the
// release it points to now, and the old one can be removed.
func TestRoot304RootRepointed888(t *testing.T) {
	for _, file := range []string{"f.txt", "a/b/f.txt"} {
		t.Run(file, func(t *testing.T) {
			tmp := t.TempDir()
			r := root888{root: tmp}
			mods := []time.Time{insideTime888, insideTime888.Add(time.Hour)}
			for i, rel := range []string{"rel1", "rel2"} {
				r.write(t, filepath.Join(tmp, rel, filepath.FromSlash(file)), []byte(rel), mods[i])
			}
			current := filepath.Join(tmp, "current")
			if err := os.Symlink("rel1", current); err != nil {
				t.Skipf("symlinks are not available here: %v", err)
			}
			mw := New(Config{Root: current})
			check := func(i int) {
				t.Helper()
				want := weakETag(mods[i], 4)
				rec, err := get888(t, mw, "/"+file, "if-none-match", want)
				if err != nil || rec.StatusCode != 304 || rec.Header("etag") != want {
					t.Errorf("release %d, conditional: status %d etag %q err %v, want 304 %q", i+1, rec.StatusCode, rec.Header("etag"), err, want)
				}
				rec, err = get888(t, mw, "/"+file)
				if err != nil || rec.StatusCode != 200 || rec.Header("etag") != want {
					t.Errorf("release %d: status %d etag %q err %v, want 200 %q", i+1, rec.StatusCode, rec.Header("etag"), err, want)
				}
			}
			check(0)
			if err := os.Symlink("rel2", current+".new"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(current+".new", current); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(tmp, "rel1")); err != nil {
				t.Fatal(err)
			}
			check(1)
		})
	}
}

// A directory that can be searched but not listed (mode 0111) serves its files,
// through a symlink too, and below a Root that is itself a symlink. A
// conditional request there is a 304 on Linux and macOS; elsewhere os.Root needs
// to read the directory.
func TestRootSearchOnlyDirectory888(t *testing.T) {
	r := newRoot888(t)
	r.write(t, filepath.Join(r.root, "a", "b", "f.txt"), []byte(insideBytes888), insideTime888)
	paths := []string{"/a/b/f.txt"}
	if fastLookup888 {
		r.link(t, filepath.Join("a", "b"), "link")
		paths = append(paths, "/link/f.txt")
	}
	dir := filepath.Join(r.root, "a")
	if err := os.Chmod(dir, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if !fastLookup888 {
		t.Log("os.Root needs to read the directory here: nothing to assert")
		return
	}
	// A Root without a symlink in its own path, as the fast lookup needs.
	root, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		t.Fatal(err)
	}
	current := root + "-current"
	if err := os.Symlink(root, current); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
	for _, served := range []string{root, current} {
		mw := New(Config{Root: served})
		for _, p := range paths {
			rec, err := get888(t, mw, p)
			if err != nil || rec.StatusCode != 200 || string(rec.Body) != insideBytes888 {
				t.Errorf("Root %s, %s: status %d body %q err %v, want 200 and the file", filepath.Base(served), p, rec.StatusCode, rec.Body, err)
			}
			rec, err = get888(t, mw, p, "if-none-match", weakETag(insideTime888, int64(len(insideBytes888))))
			if err != nil || rec.StatusCode != 304 {
				t.Errorf("Root %s, %s, conditional: status %d err %v, want 304", filepath.Base(served), p, rec.StatusCode, err)
			}
		}
	}
}
