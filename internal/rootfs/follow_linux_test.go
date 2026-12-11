//go:build linux

package rootfs

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/ctxkit"
)

// linkTree is tree with symlinks of every kind in it.
func linkTree(t *testing.T) (root, outside string) {
	t.Helper()
	root, outside = tree(t)
	// stay inside
	symlink(t, "b", filepath.Join(root, "a", "rel-dir"))
	symlink(t, "f.txt", filepath.Join(root, "a", "b", "rel-file"))
	symlink(t, filepath.Join("..", "b", "f.txt"), filepath.Join(root, "a", "b", "up-and-down"))
	symlink(t, "rel-dir", filepath.Join(root, "a", "chain"))
	// leave
	symlink(t, filepath.Join("..", "..", "outside"), filepath.Join(root, "a", "rel-out"))
	symlink(t, filepath.Join("..", "outside", "f.txt"), filepath.Join(root, "rel-out-file"))
	symlink(t, outside, filepath.Join(root, "abs-out"))
	// absolute, or climbing out and back: inside, and still refused by the kernel
	symlink(t, filepath.Join(root, "a", "b"), filepath.Join(root, "abs-in"))
	symlink(t, filepath.Join("..", "root", "f.txt"), filepath.Join(root, "out-and-back"))
	return root, outside
}

var staying = []string{"a/rel-dir/f.txt", "a/b/rel-file", "a/b/up-and-down", "a/chain/f.txt"}

// What the whole design rests on: beneath a handle of the base the kernel
// follows a symlink that stays there and answers EXDEV for one that leaves,
// relative or absolute. Without RESOLVE_BENEATH it would follow both.
func TestKernelRefusesALinkThatLeaves(t *testing.T) {
	root, _ := linkTree(t)
	b := base(t, root)
	if !b.open() {
		t.Fatal("the base could not be opened")
	}
	lookup := func(name string) error {
		how := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: followed}
		for {
			fd, err := unix.Openat2(b.handle-1, name, &how)
			if err == nil {
				_ = unix.Close(fd)
			}
			// EAGAIN: something on the machine was renamed during a ".."
			if err != unix.EAGAIN {
				return err
			}
		}
	}
	for _, name := range staying {
		if err := lookup(name); err != nil {
			t.Errorf("%s stays inside: %v", name, err)
		}
	}
	for _, name := range []string{"a/rel-out/f.txt", "rel-out-file", "abs-out/f.txt", "abs-in/f.txt", "out-and-back"} {
		if err := lookup(name); err != unix.EXDEV {
			t.Errorf("%s: %v, want EXDEV", name, err)
		}
	}
}

func TestOpenFollowAndQuick(t *testing.T) {
	root, _ := linkTree(t)
	current := filepath.Join(filepath.Dir(root), "current")
	symlink(t, "root", current)
	if !Follows() {
		t.Fatal("openat2 is not available on this kernel, or is filtered")
	}
	for _, dir := range []string{root, current} {
		for _, name := range append([]string{"a/b/f.txt"}, staying...) {
			f, target, ok := base(t, dir).OpenFollow(name, ctxkit.HiddenPath)
			if !ok {
				t.Errorf("OpenFollow(%s, %s) did not open", filepath.Base(dir), name)
				continue
			}
			if got, err := content(f, nil); err != nil || got != "inside" {
				t.Errorf("OpenFollow(%s) read %q, %v", name, got, err)
			}
			if !strings.HasSuffix(target, "a/b/f.txt") {
				t.Errorf("OpenFollow(%s) says it ended at %q", name, target)
			}
			info, ok, err := base(t, dir).Quick(filepath.Join(dir, filepath.FromSlash(name)), name, ctxkit.HiddenPath)
			if !ok || err != nil || info.Size != 6 || !info.Mode.IsRegular() {
				t.Errorf("Quick(%s, %s) = %+v, %v, %v", filepath.Base(dir), name, info, ok, err)
			}
		}
		for _, name := range []string{"a/rel-out/f.txt", "rel-out-file", "abs-out/f.txt", "abs-in/f.txt", "out-and-back"} {
			if f, target, ok := base(t, dir).OpenFollow(name, nil); ok {
				got, _ := content(f, nil)
				t.Errorf("OpenFollow(%s) opened %q: %q", name, target, got)
			}
			if info, ok, _ := base(t, dir).Quick(filepath.Join(dir, filepath.FromSlash(name)), name, nil); ok {
				t.Errorf("Quick(%s) answered %+v", name, info)
			}
		}
	}
}

// A visible name that is a link to a hidden one is not answered, and a hidden
// element above the base does not count.
func TestFollowAsksAboutWhereItEnded(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, ".above", "site")
	for p, body := range map[string]string{"f.txt": "inside", ".secret/f.txt": "hidden", ".env": "hidden"} {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	symlink(t, "f.txt", filepath.Join(root, "ok"))
	symlink(t, ".secret", filepath.Join(root, "visible-dir"))
	symlink(t, ".env", filepath.Join(root, "visible-file"))
	f, _, ok := base(t, root).OpenFollow("ok", ctxkit.HiddenPath)
	if !ok {
		t.Fatal("a link below a base that has a hidden element above it was not followed")
	}
	_ = f.Close()
	for _, name := range []string{"visible-dir/f.txt", "visible-file"} {
		full := filepath.Join(root, filepath.FromSlash(name))
		if f, target, ok := base(t, root).OpenFollow(name, ctxkit.HiddenPath); ok {
			_ = f.Close()
			t.Errorf("OpenFollow(%s) opened the hidden %q", name, target)
		}
		if info, ok, _ := base(t, root).Quick(full, name, ctxkit.HiddenPath); ok {
			t.Errorf("Quick(%s) answered %+v for a hidden target", name, info)
		}
		// no rule, no refusal
		f, _, ok := base(t, root).OpenFollow(name, nil)
		if !ok {
			t.Errorf("OpenFollow(%s) with no hidden rule did not open", name)
			continue
		}
		_ = f.Close()
		if _, ok, _ := base(t, root).Quick(full, name, nil); !ok {
			t.Errorf("Quick(%s) with no hidden rule had no answer", name)
		}
	}
}

// Without /proc (procOff is what a failed readlink sets) a followed path cannot
// be judged by where it ended: it is left to the caller to resolve. A path with
// no symlink needs no /proc, and neither does a stat with no hidden rule.
func TestFollowWithoutProc(t *testing.T) {
	was := procOff.Load()
	procOff.Store(true)
	t.Cleanup(func() { procOff.Store(was) })
	root, _ := linkTree(t)
	full := filepath.Join(root, "a", "rel-dir", "f.txt")
	if f, _, ok := base(t, root).OpenFollow("a/rel-dir/f.txt", nil); ok {
		_ = f.Close()
		t.Error("OpenFollow followed with no /proc")
	}
	if _, ok, _ := base(t, root).Quick(full, "a/rel-dir/f.txt", ctxkit.HiddenPath); ok {
		t.Error("Quick followed with a hidden rule and no /proc")
	}
	if info, ok, err := base(t, root).Quick(full, "a/rel-dir/f.txt", nil); !ok || err != nil || info.Size != 6 {
		t.Errorf("Quick with no hidden rule needs no /proc: %+v, %v, %v", info, ok, err)
	}
	f, _, ok := base(t, root).OpenFollow("a/b/f.txt", ctxkit.HiddenPath)
	if !ok {
		t.Fatal("a path with no symlink needs no /proc")
	}
	_ = f.Close()
}

func TestFollowedFIFODoesNotWait(t *testing.T) {
	root, _ := tree(t)
	if err := syscall.Mkfifo(filepath.Join(root, "a", "pipe"), 0o644); err != nil {
		t.Skip(err)
	}
	symlink(t, "pipe", filepath.Join(root, "a", "to-pipe"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		b := base(t, root)
		if info, ok, err := b.Quick(filepath.Join(root, "a", "to-pipe"), "a/to-pipe", nil); !ok || err != nil || info.Mode&fs.ModeNamedPipe == 0 {
			t.Errorf("Quick of a link to a FIFO = %+v, %v, %v", info, ok, err)
		}
		if f, _, ok := b.OpenFollow("a/to-pipe", nil); ok {
			_ = f.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a lookup of a link to a FIFO did not return")
	}
}
