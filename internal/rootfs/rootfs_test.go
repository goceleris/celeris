package rootfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// tree is <tmp>/root with a/b/f.txt, <tmp>/outside with f.txt and b/f.txt, and
// in root symlinks of every kind.
func tree(t *testing.T) (root, outside string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, outside = filepath.Join(tmp, "root"), filepath.Join(tmp, "outside")
	for p, body := range map[string]string{
		filepath.Join(root, "f.txt"):           "inside",
		filepath.Join(root, "a", "b", "f.txt"): "inside",
		filepath.Join(outside, "f.txt"):        "OUTSIDE",
		filepath.Join(outside, "b", "f.txt"):   "OUTSIDE",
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

func symlink(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
}

func content(f *os.File, err error) (string, error) {
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	return string(b), err
}

// base is a Base for dir that is closed when the test ends.
func base(t *testing.T, dir string) *Base {
	t.Helper()
	b := &Base{Dir: dir}
	t.Cleanup(b.Close)
	return b
}

type form struct {
	name string
	open func(dir, name string) (*os.File, error)
	stat func(dir, name string) (Info, error)
}

// forms are Open and Stat as built for this platform, and the os.Root form on
// its own, which is what they use for whatever the single call does not answer.
var forms = []form{
	{"lookup", Open, Stat},
	{"os.Root", rootOpen, rootStat},
}

// A path through a symlink that stays inside, relative or absolute, is served
// once resolved: the single call refuses it as asked for, and answers for the
// resolved name, which holds no symlink. os.Root is not needed for it.
func TestSymlinksInsideAreServedByTheirResolvedName(t *testing.T) {
	root, _ := tree(t)
	symlink(t, "b", filepath.Join(root, "a", "rel-dir"))
	symlink(t, filepath.Join(root, "a", "b"), filepath.Join(root, "abs-dir"))
	symlink(t, "f.txt", filepath.Join(root, "a", "b", "rel-file"))
	symlink(t, filepath.Join(root, "f.txt"), filepath.Join(root, "a", "b", "abs-file"))
	for _, c := range []struct{ requested, resolved string }{
		{"a/rel-dir/f.txt", "a/b/f.txt"},
		{"abs-dir/f.txt", "a/b/f.txt"},
		{"a/b/rel-file", "a/b/f.txt"},
		{"a/b/abs-file", "f.txt"},
	} {
		if f, answered, err := fastOpen(base(t, root), c.requested); answered {
			t.Errorf("fastOpen(%s) answered (%v, %v) for a path with a symlink", c.requested, f, err)
		}
		if info, answered, err := fastStat(base(t, root), c.requested); answered {
			t.Errorf("fastStat(%s) answered (%+v, %v) for a path with a symlink", c.requested, info, err)
		}
		if hasFast() {
			if got, err := content(mustAnswerAny(t)(fastOpen(base(t, root), c.resolved))); err != nil || got != "inside" {
				t.Errorf("fastOpen of the resolved %s = %q, %v", c.resolved, got, err)
			}
		}
		if got, err := content(Open(root, c.resolved)); err != nil || got != "inside" {
			t.Errorf("Open(%s) = %q, %v", c.resolved, got, err)
		}
		if info, err := Stat(root, c.resolved); err != nil || info.Size != 6 || !info.Mode.IsRegular() {
			t.Errorf("Stat(%s) = %+v, %v", c.resolved, info, err)
		}
	}
}

// mustAnswerAny is for a platform-independent test: it fails when there was no
// answer.
func mustAnswerAny(t *testing.T) func(*os.File, bool, error) (*os.File, error) {
	return func(f *os.File, answered bool, err error) (*os.File, error) {
		t.Helper()
		if !answered {
			t.Fatal("the single-call lookup did not answer")
		}
		return f, err
	}
}

func TestPlainFilesAreFound(t *testing.T) {
	root, _ := tree(t)
	rel := filepath.Join(filepath.Dir(root), "current")
	symlink(t, "root", rel) // the directory's own path may go through a symlink
	for _, f := range forms {
		for _, dir := range []string{root, rel} {
			for _, name := range []string{"f.txt", "a/b/f.txt"} {
				if got, err := content(f.open(dir, name)); err != nil || got != "inside" {
					t.Errorf("%s: open(%s, %s) = %q, %v", f.name, dir, name, got, err)
				}
				info, err := f.stat(dir, name)
				if err != nil || info.Size != 6 || !info.Mode.IsRegular() {
					t.Errorf("%s: stat(%s, %s) = %+v, %v", f.name, dir, name, info, err)
				}
				fi, err := os.Stat(filepath.Join(dir, name))
				if err != nil || !info.ModTime.Equal(fi.ModTime()) {
					t.Errorf("%s: stat(%s, %s) mtime %v, os.Stat %v (%v)", f.name, dir, name, info.ModTime, fi.ModTime(), err)
				}
			}
			if info, err := f.stat(dir, "a"); err != nil || !info.IsDir() {
				t.Errorf("%s: stat of a directory = %+v, %v", f.name, info, err)
			}
			for _, name := range []string{"no", "a/no", "a/b/no/x"} {
				if _, err := f.stat(dir, name); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s: stat(%s) of a missing name: %v", f.name, name, err)
				}
				if _, err := content(f.open(dir, name)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s: open(%s) of a missing name: %v", f.name, name, err)
				}
			}
		}
	}
}

func TestSymlinksOutAreRefused(t *testing.T) {
	root, outside := tree(t)
	symlink(t, filepath.Join(outside, "f.txt"), filepath.Join(root, "abs-file"))
	symlink(t, filepath.Join("..", "outside", "f.txt"), filepath.Join(root, "rel-file"))
	symlink(t, outside, filepath.Join(root, "abs-dir"))
	symlink(t, filepath.Join("..", "..", "outside"), filepath.Join(root, "a", "rel-dir"))
	for _, f := range forms {
		for _, name := range []string{"abs-file", "rel-file", "abs-dir/f.txt", "abs-dir/b/f.txt", "a/rel-dir/f.txt", "a/rel-dir/b/f.txt"} {
			if got, err := content(f.open(root, name)); !errors.Is(err, ErrChanged) {
				t.Errorf("%s: open(%s) = %q, %v, want ErrChanged", f.name, name, got, err)
			}
			if info, err := f.stat(root, name); !errors.Is(err, ErrChanged) {
				t.Errorf("%s: stat(%s) = %+v, %v, want ErrChanged", f.name, name, info, err)
			}
		}
	}
}

// Quick answers for a path with no symlink, and on Linux for one whose symlinks
// stay inside. It never answers for one that leaves, nor, on Linux, for an
// absolute one.
func TestQuick(t *testing.T) {
	root, outside := tree(t)
	symlink(t, "f.txt", filepath.Join(root, "link-in"))
	symlink(t, filepath.Join(outside, "f.txt"), filepath.Join(root, "link-out"))
	symlink(t, outside, filepath.Join(root, "dir-out"))
	symlink(t, "b", filepath.Join(root, "a", "link-b"))
	symlink(t, filepath.Join(root, "f.txt"), filepath.Join(root, "link-abs"))
	// the last element of a deep name: the macOS fstatat returns such a link
	// itself instead of failing
	symlink(t, "f.txt", filepath.Join(root, "a", "b", "last-in"))
	symlink(t, filepath.Join("..", "..", "..", "outside", "f.txt"), filepath.Join(root, "a", "b", "last-out"))
	quick := func(name string) (Info, bool, error) {
		return Quick(filepath.Join(root, filepath.FromSlash(name)), root, name, nil)
	}
	for _, name := range []string{"link-out", "dir-out/f.txt", "dir-out/no", "link-abs", "a/b/last-out"} {
		if info, ok, err := quick(name); ok {
			t.Errorf("Quick(%s) answered %+v, %v", name, info, err)
		}
	}
	for _, name := range []string{"link-in", "a/link-b/f.txt", "a/b/last-in"} {
		info, ok, err := quick(name)
		switch {
		case Follows() && (!ok || err != nil || info.Size != 6 || !info.Mode.IsRegular()):
			t.Errorf("Quick(%s) = %+v, %v, %v, want the file it leads to", name, info, ok, err)
		case !Follows() && ok:
			t.Errorf("Quick(%s) answered %+v, %v for a path with a symlink", name, info, err)
		}
	}
	if info, ok, err := quick("f.txt"); !ok || err != nil || info.Size != 6 {
		t.Errorf("Quick of one element = %+v, %v, %v", info, ok, err)
	}
	if _, ok, err := quick("no"); !ok || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Quick of a missing element = %v, %v", ok, err)
	}
	// More than one element needs the single-call lookup: Linux and macOS.
	info, ok, err := quick("a/b/f.txt")
	if hasFast() {
		if !ok || err != nil || info.Size != 6 {
			t.Errorf("Quick of three elements = %+v, %v, %v", info, ok, err)
		}
		if _, ok, err := quick("a/b/no"); !ok || !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Quick of a missing deep name = %v, %v", ok, err)
		}
	} else if ok {
		t.Errorf("Quick of three elements answered %+v, %v", info, err)
	}
}

// A FIFO is stat-ed and opened without waiting for a writer.
func TestFIFODoesNotWait(t *testing.T) {
	root, _ := tree(t)
	if err := mkfifo(filepath.Join(root, "a", "pipe")); err != nil {
		t.Skip(err)
	}
	for _, f := range forms {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if info, err := f.stat(root, "a/pipe"); err != nil || info.Mode&fs.ModeNamedPipe == 0 {
				t.Errorf("%s: stat of a FIFO = %+v, %v", f.name, info, err)
			}
			if file, err := f.open(root, "a/pipe"); err == nil {
				_ = file.Close()
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: a lookup of a FIFO did not return", f.name)
		}
	}
}
