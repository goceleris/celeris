package celeris

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/rootfs/swaptest"
)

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
