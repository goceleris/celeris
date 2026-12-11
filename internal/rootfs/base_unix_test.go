//go:build linux || darwin

package rootfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Below a base that is a symlink the fast lookup still answers: the base is
// opened, once, and the lookup runs beneath it. A symlink below the base is
// refused there as anywhere.
func TestLinkedBaseIsLookedUpBeneathAHandle(t *testing.T) {
	root, outside := tree(t)
	current := filepath.Join(filepath.Dir(root), "current")
	symlink(t, "root", current)
	symlink(t, outside, filepath.Join(root, "dir-out"))
	symlink(t, filepath.Join("..", "..", "..", "outside", "f.txt"), filepath.Join(root, "a", "b", "file-out"))
	symlink(t, "b", filepath.Join(root, "a", "link-b"))

	plain := base(t, root)
	if _, answered, err := fastStat(plain, "a/b/f.txt"); !answered || err != nil || plain.handle != 0 {
		t.Errorf("a base with no symlink: answered %v, %v, handle %d, want the one call and no handle", answered, err, plain.handle)
	}

	b := base(t, current)
	if info, answered, err := fastStat(b, "a/b/f.txt"); !answered || err != nil || info.Size != 6 {
		t.Fatalf("fastStat below a linked base = %+v, %v, %v", info, answered, err)
	}
	handle := b.handle
	if handle == 0 {
		t.Fatal("no handle was opened for a linked base")
	}
	if got, err := content(mustAnswer(t)(fastOpen(b, "f.txt"))); err != nil || got != "inside" {
		t.Errorf("fastOpen below a linked base = %q, %v", got, err)
	}
	if info, answered, err := fastStat(b, "."); !answered || err != nil || !info.IsDir() {
		t.Errorf("fastStat of the linked base itself = %+v, %v, %v", info, answered, err)
	}
	if _, answered, err := fastStat(b, "a/no"); !answered || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("fastStat of a missing name = %v, %v", answered, err)
	}
	for _, name := range []string{"dir-out/f.txt", "a/b/file-out", "a/link-b/f.txt"} {
		if info, answered, err := fastStat(b, name); answered {
			t.Errorf("fastStat(%s) answered %+v, %v for a path with a symlink below the base", name, info, err)
		}
		if f, answered, err := fastOpen(b, name); answered {
			t.Errorf("fastOpen(%s) answered %v, %v for a path with a symlink below the base", name, f, err)
		}
	}
	for _, name := range []string{"dir-out/f.txt", "a/b/file-out"} {
		if got, err := content(b.Open(name, name)); !errors.Is(err, ErrChanged) {
			t.Errorf("Open(%s) = %q, %v, want ErrChanged", name, got, err)
		}
		if info, err := b.Stat(name, name); !errors.Is(err, ErrChanged) {
			t.Errorf("Stat(%s) = %+v, %v, want ErrChanged", name, info, err)
		}
	}
	if b.handle != handle {
		t.Errorf("the base was opened again: handle %d, then %d", handle, b.handle)
	}
	b.Close()
	if b.handle != 0 {
		t.Error("Close left the handle")
	}
}

// One Base sees one directory; the next one follows the link to where it points
// now.
func TestBaseFollowsItsLinkAfresh(t *testing.T) {
	root, _ := tree(t)
	tmp := filepath.Dir(root)
	other := filepath.Join(tmp, "other")
	if err := os.MkdirAll(filepath.Join(other, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "a", "b", "f.txt"), []byte("the next release"), 0o644); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(tmp, "current")
	symlink(t, "root", current)
	size := func(b *Base) int64 {
		t.Helper()
		info, err := b.Stat("a/b/f.txt", "a/b/f.txt")
		if err != nil {
			t.Fatal(err)
		}
		return info.Size
	}
	first := base(t, current)
	if got := size(first); got != 6 {
		t.Fatalf("size %d before the link moved", got)
	}
	symlink(t, "other", current+".new")
	if err := os.Rename(current+".new", current); err != nil {
		t.Fatal(err)
	}
	if got := size(first); got != 6 {
		t.Errorf("size %d: a Base that holds a handle went to another directory", got)
	}
	if got := size(base(t, current)); got != 16 {
		t.Errorf("size %d from a new Base, want the 16 of where the link points now", got)
	}
}
