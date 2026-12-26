package celeris

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/rootfs/swaptest"
)

// ---- from file_from_dir_root_888_test.go ----

// Context.FileFromDir with a baseDir of ".", "./" and "/" (celeris#888 item
// 46). The containment check compared the cleaned path with base + "/", which
// no path below "." or "/" starts with, so every file below these bases was
// refused with a 400 ("invalid file path") and middleware/static, which serves
// through it, served nothing below such a Root. Server.Static and Group.Static
// serve through it as well.

func fileFromDir888(t *testing.T, base, userPath string) (status int, body string, err error) {
	t.Helper()
	s, rw := newTestStream("GET", "/f")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	err = c.FileFromDir(base, userPath)
	return rw.status, string(rw.body), err
}

func isInvalidPath888(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Code == 400
}

func TestFileFromDirDotAndSlashBases888(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "root")
	outside := filepath.Join(tmp, "outside")
	for p, body := range map[string]string{
		filepath.Join(root, "a.txt"):         "A",
		filepath.Join(root, "sub", "b.txt"):  "B",
		filepath.Join(outside, "secret.txt"): "SECRET",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		"in-abs":  filepath.Join(root, "a.txt"),
		"in-rel":  "a.txt",
		"esc-abs": filepath.Join(outside, "secret.txt"),
		"esc-rel": filepath.Join("..", "outside", "secret.txt"),
		"esc-dir": outside,
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Skipf("symlinks are not available here: %v", err)
		}
	}
	rootSlash := strings.TrimPrefix(filepath.ToSlash(root), "/") // below "/"

	type fcase struct {
		path string
		want string // the body, or "" for a 400
	}
	dotCases := []fcase{
		{"a.txt", "A"}, {"/a.txt", "A"}, {"sub/b.txt", "B"}, {"./sub/../a.txt", "A"},
		{"in-abs", "A"}, {"in-rel", "A"},
		{"esc-abs", ""}, {"esc-rel", ""}, {"esc-dir/secret.txt", ""},
		{"../outside/secret.txt", ""}, {"sub/../../outside/secret.txt", ""},
		{"../../../../../../etc/passwd", ""}, {"..", ""}, {"sub", ""},
		{"a.txt\x00", ""}, {`..\outside\secret.txt`, ""},
	}
	for _, base := range []string{".", "./"} {
		t.Run("base "+base, func(t *testing.T) {
			t.Chdir(root)
			for _, tc := range dotCases {
				status, body, err := fileFromDir888(t, base, tc.path)
				if strings.Contains(body, "SECRET") {
					t.Errorf("FileFromDir(%q, %q) sent the secret", base, tc.path)
				}
				if tc.want == "" {
					if err == nil || status == 200 {
						t.Errorf("FileFromDir(%q, %q): status %d err %v, want a refusal", base, tc.path, status, err)
					}
					continue
				}
				if err != nil || status != 200 || body != tc.want {
					t.Errorf("FileFromDir(%q, %q): status %d body %q err %v, want 200 %q", base, tc.path, status, body, err, tc.want)
				}
			}
			// The escapes are the 400 the check gives, not another error.
			for _, p := range []string{"../outside/secret.txt", "esc-abs", "esc-rel", "esc-dir/secret.txt"} {
				if _, _, err := fileFromDir888(t, base, p); !isInvalidPath888(err) {
					t.Errorf("FileFromDir(%q, %q) = %v, want an HTTPError 400", base, p, err)
				}
			}
		})
	}

	if runtime.GOOS == "windows" {
		return
	}
	t.Run("base /", func(t *testing.T) {
		// Everything is inside "/": the path below it is the absolute path
		// without its leading slash, ".." stops at the filesystem root, and a
		// symlink that leaves the tree still resolves inside "/".
		for _, tc := range []fcase{
			{rootSlash + "/a.txt", "A"}, {"/" + rootSlash + "/sub/b.txt", "B"}, {rootSlash + "/in-abs", "A"},
			{rootSlash + "/esc-abs", "SECRET"}, {rootSlash + "/../outside/secret.txt", "SECRET"},
			{strings.Repeat("../", 64) + rootSlash + "/a.txt", "A"},
			{rootSlash + "/sub", ""}, {rootSlash + "/missing.txt", ""},
		} {
			status, body, err := fileFromDir888(t, "/", tc.path)
			if tc.want == "" {
				if err == nil || status == 200 {
					t.Errorf("FileFromDir(%q, %q): status %d err %v, want a refusal", "/", tc.path, status, err)
				}
				continue
			}
			if err != nil || status != 200 || body != tc.want {
				t.Errorf("FileFromDir(%q, %q): status %d body %q err %v, want 200 %q", "/", tc.path, status, body, err, tc.want)
			}
		}
	})
}

// An empty baseDir is not the working directory: filepath.Clean("") is ".",
// and the check that now accepts everything below "." must not accept it.
// Server.Static and Group.Static pass their root on unchecked, so
// s.Static("/files", os.Getenv("STATIC_DIR")) with the variable unset was
// answered with a 400 for every file, and must still be.
func TestFileFromDirEmptyBaseIsRefused888(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, p := range []string{"a.txt", "/a.txt", "./a.txt", ""} {
		status, body, err := fileFromDir888(t, "", p)
		if !isInvalidPath888(err) || status == 200 || body != "" {
			t.Errorf("FileFromDir(%q, %q): status %d body %q err %v, want an HTTPError 400", "", p, status, body, err)
		}
	}
}

// A relative baseDir that is not "." widens a little with this change: a
// symlink with an absolute target that stays inside it is served (it was a 400:
// the resolved path is absolute, the resolved base relative); one that leaves
// it is refused as before.
func TestFileFromDirRelativeBaseAbsoluteSymlink888(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{
		filepath.Join(tmp, "public", "a.txt"):  "A",
		filepath.Join(tmp, "private", "s.txt"): "S",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"in":  filepath.Join(tmp, "public", "a.txt"),
		"out": filepath.Join(tmp, "private", "s.txt"),
	} {
		if err := os.Symlink(target, filepath.Join(tmp, "public", name)); err != nil {
			t.Skipf("symlinks are not available here: %v", err)
		}
	}
	t.Chdir(tmp)
	for _, base := range []string{"public", "./public"} {
		if status, body, err := fileFromDir888(t, base, "in"); err != nil || status != 200 || body != "A" {
			t.Errorf("FileFromDir(%q, in): status %d body %q err %v, want 200 A", base, status, body, err)
		}
		if status, body, err := fileFromDir888(t, base, "out"); !isInvalidPath888(err) || status == 200 || body != "" {
			t.Errorf("FileFromDir(%q, out): status %d body %q err %v, want a 400", base, status, body, err)
		}
	}
}

func isNotRegular888(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Code == 404 && errors.Is(err, ctxkit.ErrNotRegular)
}

// A symlink that leaves the base is still a 400 for a caller of FileFromDir
// (the path is the caller's to choose), and the error carries ctxkit.ErrEscapes
// so that middleware/static can answer it as a missing name (celeris#888 item
// 91). A lexical escape and a missing file are not it.
func TestFileFromDirEscapeCarriesErrEscapes888(t *testing.T) {
	tmp := t.TempDir()
	base := filepath.Join(tmp, "base")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "secret.txt"), []byte("S"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(tmp, "secret.txt"), filepath.Join(base, "link.txt")); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
	status, body, err := fileFromDir888(t, base, "link.txt")
	if !isInvalidPath888(err) || !errors.Is(err, ctxkit.ErrEscapes) || status == 200 || body != "" {
		t.Errorf("FileFromDir through a symlink out of the base: status %d body %q err %v, want an HTTPError 400 wrapping ErrEscapes", status, body, err)
	}
	if _, _, err := fileFromDir888(t, base, "nothing.txt"); errors.Is(err, ctxkit.ErrEscapes) {
		t.Errorf("a missing file reports ErrEscapes: %v", err)
	}
}

// Server.Static answers a symlink out of its root, and a path below a regular
// file ("a.txt/x", ENOTDIR), as it answers a name that is not there: a 404. A
// 400 for the link and a 500 for the file told a client which names exist
// (celeris#888 item 91).
func TestServeStaticFileEscapeAndNotDirAre404888(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "secret.txt"), []byte("S"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(tmp, "secret.txt"), filepath.Join(root, "leak.txt")); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
	for _, p := range []string{"leak.txt", "a.txt/x", "nothing.txt"} {
		s, rw := newTestStream("GET", "/s/"+p)
		c := acquireContext(s)
		err := c.serveStaticFile(root, p)
		var he *HTTPError
		if !errors.As(err, &he) || he.Code != 404 || rw.status != 0 || len(rw.body) != 0 {
			t.Errorf("Server.Static %s: status %d err %v, want the 404 of a missing name", p, rw.status, err)
		}
		releaseContext(c)
		s.Release()
	}
}

// ---- from file_from_dir_swap_888_test.go ----

// Tests for celeris#888: FileFromDir, and so Server.Static, Group.Static and
// middleware/static, resolved the symlinks of a path, checked that the result
// was inside the base, and then opened that result by name. A directory of it
// replaced by a symlink between the check and the open was followed, and the
// bytes of a file outside the base were sent.

const outsideBytes888 = "OUTSIDE-THE-BASE"

// swapTree888 is <tmp>/root with a/b/f.txt, and <tmp>/outside with the same
// names holding other bytes.
func swapTree888(t *testing.T) (root, outside string) {
	t.Helper()
	tmp := t.TempDir()
	root, outside = filepath.Join(tmp, "root"), filepath.Join(tmp, "outside")
	for p, body := range map[string]string{
		filepath.Join(root, "a", "b", "f.txt"):    "inside",
		filepath.Join(outside, "a", "b", "f.txt"): outsideBytes888,
		filepath.Join(outside, "b", "f.txt"):      outsideBytes888,
		filepath.Join(outside, "f.txt"):           outsideBytes888,
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root, outside
}

func symlink888(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("symlinks are not available here: %v", err) // a skip is absent, not a pass
	}
}

// beforeOpen888 runs swap once, after fileFromDir has made its checks and
// before the file is opened, through the openForServe variable. It wraps the
// variable by reflection, so that it holds whatever arguments the open takes.
func beforeOpen888(t *testing.T, swap func()) (ran *bool) {
	t.Helper()
	old := openForServe
	t.Cleanup(func() { openForServe = old })
	v := reflect.ValueOf(&openForServe).Elem()
	orig := reflect.ValueOf(old)
	ran = new(bool)
	v.Set(reflect.MakeFunc(v.Type(), func(args []reflect.Value) []reflect.Value {
		if !*ran {
			*ran = true
			swap()
		}
		return orig.Call(args)
	}))
	return ran
}

func TestFileFromDirParentSwappedBeforeOpen888(t *testing.T) {
	cases := []struct {
		name string
		// swapped is the element of root that becomes a symlink, to target
		// below outside.
		swapped, target string
	}{
		{"first-directory", "a", "a"},
		{"deeper-directory", filepath.Join("a", "b"), "b"},
		{"the-file", filepath.Join("a", "b", "f.txt"), "f.txt"},
	}
	serve := map[string]func(c *Context, root string) error{
		"FileFromDir":   func(c *Context, root string) error { return c.FileFromDir(root, "a/b/f.txt") },
		"Server.Static": func(c *Context, root string) error { return c.serveStaticFile(root, "a/b/f.txt") },
	}
	for _, tc := range cases {
		for how, call := range serve {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				root, outside := swapTree888(t)
				ran := beforeOpen888(t, func() {
					p := filepath.Join(root, tc.swapped)
					if err := os.Rename(p, p+".was"); err != nil {
						t.Error(err)
						return
					}
					symlink888(t, filepath.Join(outside, tc.target), p)
				})
				s, rw := newTestStream("GET", "/f")
				defer s.Release()
				c := acquireContext(s)
				defer releaseContext(c)
				err := call(c, root)
				if !*ran {
					t.Fatal("the swap did not run: the open does not go through openForServe")
				}
				if string(rw.body) == outsideBytes888 {
					t.Fatalf("the bytes of a file outside the base were sent (status %d)", rw.status)
				}
				var he *HTTPError
				if !errors.As(err, &he) || (he.Code != 400 && he.Code != 404) {
					t.Errorf("status %d body %q err %v, want the path refused as a path that leads out is", rw.status, rw.body, err)
				}
			})
		}
	}
}

// TestFileFromDirParentSwapStress888 has no hook: one goroutine exchanges a
// directory of the base with a symlink that leads out of it, atomically and
// without end, while others ask for a file below it.
func TestFileFromDirParentSwapStress888(t *testing.T) {
	root, outside := swapTree888(t)
	spare := filepath.Join(root, "spare")
	symlink888(t, filepath.Join(outside, "a"), spare)
	stop := swaptest.Start(t, filepath.Join(root, "a"), spare)

	var served, refused, leaked, requests atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(20 * time.Second)
	// At least 300 requests, and until both states of the tree have been seen:
	// a run in which no exchange was noticed would prove nothing.
	for range 4 {
		wg.Go(func() {
			for (requests.Add(1) <= 300 || served.Load() == 0 || refused.Load() == 0) && time.Now().Before(deadline) {
				s, rw := newTestStream("GET", "/f")
				c := acquireContext(s)
				err := c.FileFromDir(root, "a/b/f.txt")
				switch {
				case string(rw.body) == outsideBytes888:
					leaked.Add(1)
				case err == nil && string(rw.body) == "inside":
					served.Add(1)
				case err != nil:
					refused.Add(1)
				default:
					t.Errorf("status %d body %q with no error", rw.status, rw.body)
				}
				releaseContext(c)
				s.Release()
			}
		})
	}
	wg.Wait()
	exchanges := stop()
	t.Logf("%d exchanges: served %d, refused %d, outside bytes sent %d", exchanges, served.Load(), refused.Load(), leaked.Load())
	if n := leaked.Load(); n != 0 {
		t.Errorf("the bytes of a file outside the base were sent %d times", n)
	}
	if served.Load() == 0 || refused.Load() == 0 {
		t.Errorf("served %d, refused %d: the run did not see both states of the tree", served.Load(), refused.Load())
	}
}

// A directory below the base that can be searched but not listed (mode 0111)
// serves its files, as an open by path does, through a symlink too: the lookup
// that cannot leave the base must not need more.
func TestFileFromDirSearchOnlyDirectory888(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Log("os.Root needs to read the directory here: nothing to assert")
		return
	}
	root, _ := swapTree888(t)
	// a base without a symlink in its own path, as the fast lookup needs
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	symlink888(t, filepath.Join("a", "b"), filepath.Join(root, "link"))
	dir := filepath.Join(root, "a")
	if err := os.Chmod(dir, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	for _, p := range []string{"a/b/f.txt", "link/f.txt"} {
		status, body, err := fileFromDir888(t, root, p)
		if err != nil || status != 200 || body != "inside" {
			t.Errorf("%s: status %d body %q err %v, want 200 and the file", p, status, body, err)
		}
	}
}

// ---- from file_range_435_test.go ----

// Tests for celeris#435: Context.File answers a Range request the way
// RFC 9110 §14 and §13.1.5 say.
//
//   - A range set that no byte of the file satisfies gets 416 Range Not
//     Satisfiable with "Content-Range: bytes */<size>", not the whole file
//     as a 200 (§14.2, §15.5.17).
//   - A last-pos past the end, or a suffix longer than the file, is still a
//     satisfiable range: it is cut to the file (§14.1.2), not answered 200.
//   - If-Range: the range is served only while the validator the client sends
//     still matches the response's current one, with the strong comparison
//     for an entity-tag (a weak tag never matches) and an exact match for a
//     date; otherwise the whole file is sent as a 200 (§13.1.5). Without it,
//     a client that resumes a download after the file changed splices bytes
//     of the new file onto its copy of the old one: the corrupt 206.
//   - Range is defined for GET only, so HEAD (and any other method) ignores
//     it (§14.2).
//   - An invalid range set and an unknown range unit are ignored (the whole
//     file, 200), and so, until multipart/byteranges lands (#831), is a set
//     with more than one satisfiable range.

const (
	file435     = "0123456789"
	lm435       = "Wed, 01 Jul 2026 10:00:00 GMT"
	lmOlder435  = "Tue, 30 Jun 2026 10:00:00 GMT"
	lmRFC850435 = "Wednesday, 01-Jul-26 10:00:00 GMT" // same instant as lm435
)

type fileRangeCase435 struct {
	name     string
	method   string
	rng      string // Range request header ("" = absent)
	ifRange  string // If-Range request header ("" = absent)
	etag     string // ETag the handler sets before c.File ("" = none)
	lastMod  string // Last-Modified the handler sets before c.File ("" = none)
	status   int
	body     string
	crange   string // wanted Content-Range ("" = must be absent)
	headBody bool   // HEAD: the body handed to the writer is not checked
}

func fileRangeCases435() []fileRangeCase435 {
	return []fileRangeCase435{
		// 416: nothing in the set is satisfiable.
		{name: "416/first-pos-at-size", method: "GET", rng: "bytes=10-", status: 416, crange: "bytes */10"},
		{name: "416/first-pos-past-size", method: "GET", rng: "bytes=50-100", status: 416, crange: "bytes */10"},
		{name: "416/suffix-zero", method: "GET", rng: "bytes=-0", status: 416, crange: "bytes */10"},
		{name: "416/every-spec-past-size", method: "GET", rng: "bytes=20-30, 40-", status: 416, crange: "bytes */10"},
		{name: "416/huge-first-pos", method: "GET", rng: "bytes=99999999999999999999999-", status: 416, crange: "bytes */10"},

		// 206: satisfiable, cut to the file.
		{name: "206/single", method: "GET", rng: "bytes=2-5", status: 206, body: "2345", crange: "bytes 2-5/10"},
		{name: "206/open-end", method: "GET", rng: "bytes=7-", status: 206, body: "789", crange: "bytes 7-9/10"},
		{name: "206/suffix", method: "GET", rng: "bytes=-3", status: 206, body: "789", crange: "bytes 7-9/10"},
		{name: "206/last-pos-past-end", method: "GET", rng: "bytes=5-100", status: 206, body: "56789", crange: "bytes 5-9/10"},
		{name: "206/huge-last-pos", method: "GET", rng: "bytes=5-99999999999999999999999", status: 206, body: "56789", crange: "bytes 5-9/10"},
		{name: "206/suffix-longer-than-file", method: "GET", rng: "bytes=-20", status: 206, body: file435, crange: "bytes 0-9/10"},
		{name: "206/unit-case-insensitive", method: "GET", rng: "Bytes=2-5", status: 206, body: "2345", crange: "bytes 2-5/10"},
		{name: "206/ows-in-set", method: "GET", rng: "bytes= 2-5 ", status: 206, body: "2345", crange: "bytes 2-5/10"},
		{name: "206/one-satisfiable-of-two", method: "GET", rng: "bytes=2-5,50-60", status: 206, body: "2345", crange: "bytes 2-5/10"},

		// 200: Range ignored.
		{name: "200/no-range", method: "GET", status: 200, body: file435},
		{name: "200/invalid-reversed", method: "GET", rng: "bytes=5-3", status: 200, body: file435},
		{name: "200/invalid-sign", method: "GET", rng: "bytes=+2-5", status: 200, body: file435},
		{name: "200/invalid-garbage", method: "GET", rng: "bytes=abc", status: 200, body: file435},
		{name: "200/invalid-empty-set", method: "GET", rng: "bytes=", status: 200, body: file435},
		{name: "200/unknown-unit", method: "GET", rng: "chars=0-4", status: 200, body: file435},
		{name: "200/multi-range-until-831", method: "GET", rng: "bytes=0-1,5-6", status: 200, body: file435},
		{name: "200/head-ignores-range", method: "HEAD", rng: "bytes=2-5", status: 200, headBody: true},
		{name: "200/head-ignores-unsatisfiable", method: "HEAD", rng: "bytes=50-", status: 200, headBody: true},

		// If-Range with an entity-tag: strong comparison.
		{name: "if-range/etag-match", method: "GET", rng: "bytes=2-5", ifRange: `"v2"`, etag: `"v2"`, status: 206, body: "2345", crange: "bytes 2-5/10"},
		{name: "if-range/etag-changed", method: "GET", rng: "bytes=5-", ifRange: `"v1"`, etag: `"v2"`, status: 200, body: file435},
		{name: "if-range/etag-weak-both", method: "GET", rng: "bytes=5-", ifRange: `W/"v2"`, etag: `W/"v2"`, status: 200, body: file435},
		{name: "if-range/etag-current-weak", method: "GET", rng: "bytes=5-", ifRange: `"v2"`, etag: `W/"v2"`, status: 200, body: file435},
		{name: "if-range/etag-none-on-response", method: "GET", rng: "bytes=5-", ifRange: `"v2"`, lastMod: lm435, status: 200, body: file435},
		{name: "if-range/etag-changed-unsatisfiable", method: "GET", rng: "bytes=50-", ifRange: `"v1"`, etag: `"v2"`, status: 200, body: file435},

		// If-Range with an HTTP-date: exact match with Last-Modified.
		{name: "if-range/date-match", method: "GET", rng: "bytes=2-5", ifRange: lm435, lastMod: lm435, status: 206, body: "2345", crange: "bytes 2-5/10"},
		{name: "if-range/date-match-rfc850", method: "GET", rng: "bytes=2-5", ifRange: lmRFC850435, lastMod: lm435, status: 206, body: "2345", crange: "bytes 2-5/10"},
		{name: "if-range/date-changed", method: "GET", rng: "bytes=5-", ifRange: lmOlder435, lastMod: lm435, status: 200, body: file435},
		{name: "if-range/date-none-on-response", method: "GET", rng: "bytes=5-", ifRange: lm435, etag: `"v2"`, status: 200, body: file435},
		{name: "if-range/garbage", method: "GET", rng: "bytes=5-", ifRange: "yesterday", lastMod: lm435, etag: `"v2"`, status: 200, body: file435},
		{name: "if-range/without-range", method: "GET", ifRange: `"v1"`, etag: `"v2"`, status: 200, body: file435},
	}
}

func TestFileRange435(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(path, []byte(file435), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range fileRangeCases435() {
		t.Run(tc.name, func(t *testing.T) {
			s, rw := newTestStream(tc.method, "/f")
			defer s.Release()
			if tc.rng != "" {
				s.Headers = append(s.Headers, [2]string{"range", tc.rng})
			}
			if tc.ifRange != "" {
				s.Headers = append(s.Headers, [2]string{"if-range", tc.ifRange})
			}
			c := acquireContext(s)
			defer releaseContext(c)
			if tc.etag != "" {
				c.SetHeader("etag", tc.etag)
			}
			if tc.lastMod != "" {
				c.SetHeader("last-modified", tc.lastMod)
			}
			if err := c.File(path); err != nil {
				t.Fatalf("File: %v", err)
			}
			if rw.status != tc.status {
				t.Fatalf("status %d, want %d (body %q)", rw.status, tc.status, rw.body)
			}
			if !tc.headBody && string(rw.body) != tc.body {
				t.Fatalf("body %q, want %q", rw.body, tc.body)
			}
			var cr []string
			for _, h := range rw.headers {
				if h[0] == "content-range" {
					cr = append(cr, h[1])
				}
			}
			switch {
			case tc.crange == "" && len(cr) != 0:
				t.Fatalf("content-range %q on a %d, want none", cr, rw.status)
			case tc.crange != "" && (len(cr) != 1 || cr[0] != tc.crange):
				t.Fatalf("content-range %q, want exactly [%q]", cr, tc.crange)
			}
		})
	}
}

// ---- from serve_open_recheck_888_test.go ----

// serveOpenFile checks the open descriptor again, not only the stat that came
// before it: a path that was a regular file when it was stat-ed and is something
// else when it is opened (a swap needs write access to the tree) is refused,
// whatever the path says. The test puts a device under the path after the stat.
func TestServeOpenFileChecksTheOpenDescriptor888(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no /dev/null")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "reg.txt"), []byte("REG"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(os.DevNull); err != nil {
		t.Skip(err)
	}
	old := openForServe
	t.Cleanup(func() { openForServe = old })
	openForServe = func(string, string, bool, func(string) bool) (*os.File, string, error) {
		f, err := os.Open(os.DevNull)
		return f, "reg.txt", err
	}
	status, body, err := fileFromDir888(t, dir, "reg.txt")
	if !isNotRegular888(err) || status == 200 || body != "" {
		t.Errorf("FileFromDir with a device under the path: status %d body %q err %v, want an HTTPError 404 (not a regular file)", status, body, err)
	}
}

// ---- from static_directory_404_test.go ----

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
