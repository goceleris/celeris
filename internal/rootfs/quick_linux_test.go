//go:build linux

package rootfs

import (
	"errors"
	"path/filepath"
	"testing"
)

func hasFast() bool { return !openat2Off.Load() }

// Without this a lookup that always fell back to os.Root would pass every other
// test.
func TestOpenat2IsUsed(t *testing.T) {
	root, _ := tree(t)
	if _, answered, err := fastStat(base(t, root), "a/b/f.txt"); !answered || err != nil {
		t.Errorf("openat2 did not answer for a plain file (answered %v, %v): not available on this kernel, or filtered", answered, err)
	}
	if got, err := content(mustAnswer(t)(fastOpen(base(t, root), "a/b/f.txt"))); err != nil || got != "inside" {
		t.Errorf("fastOpen = %q, %v", got, err)
	}
}

// Where openat2 is refused (openat2Off is what an ENOSYS from an old kernel or
// an EPERM from a seccomp filter sets), every lookup goes through os.Root.
func TestWithoutOpenat2(t *testing.T) {
	was := openat2Off.Load()
	openat2Off.Store(true)
	t.Cleanup(func() { openat2Off.Store(was) })
	root, outside := tree(t)
	symlink(t, "b", filepath.Join(root, "a", "link-b"))
	symlink(t, filepath.Join(root, "a", "b"), filepath.Join(root, "abs-b"))
	symlink(t, outside, filepath.Join(root, "dir-out"))
	if _, answered, _ := fastOpen(base(t, root), "a/b/f.txt"); answered {
		t.Error("fastOpen answered without openat2")
	}
	for _, c := range []struct{ requested, resolved string }{
		{"a/b/f.txt", "a/b/f.txt"},
		{"a/link-b/f.txt", "a/b/f.txt"},
		{"abs-b/f.txt", "a/b/f.txt"},
	} {
		if got, err := content(Open(root, c.requested, c.resolved)); err != nil || got != "inside" {
			t.Errorf("Open(%s) = %q, %v", c.requested, got, err)
		}
		if info, err := Stat(root, c.requested, c.resolved); err != nil || info.Size != 6 {
			t.Errorf("Stat(%s) = %+v, %v", c.requested, info, err)
		}
	}
	if _, err := content(Open(root, "dir-out/f.txt", "dir-out/f.txt")); !errors.Is(err, ErrChanged) {
		t.Errorf("Open out of the directory: %v", err)
	}
	if _, err := Stat(root, "dir-out/f.txt", "dir-out/f.txt"); !errors.Is(err, ErrChanged) {
		t.Errorf("Stat out of the directory: %v", err)
	}
	if _, ok, _ := Quick(filepath.Join(root, "a", "b", "f.txt"), root, "a/b/f.txt"); ok {
		t.Error("Quick answered a deep name without openat2")
	}
}
