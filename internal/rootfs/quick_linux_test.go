//go:build linux

package rootfs

import (
	"errors"
	"path/filepath"
	"testing"
)

func hasQuickDeep() bool { return !openat2Off.Load() }

// On Linux the lookup is openat2, which follows no symlink at all. Without this
// a lookup that always fell back to os.Root would pass every other test.
func TestOpenat2IsUsed(t *testing.T) {
	root, _ := tree(t)
	symlink(t, "b", filepath.Join(root, "a", "link-b"))
	if openat2Off.Load() {
		t.Fatal("openat2 is not available on this kernel, or is filtered")
	}
	if _, err := Stat(root, "a/link-b/f.txt"); !errors.Is(err, ErrChanged) {
		t.Errorf("Stat through a symlink: %v, want ErrChanged (openat2 with RESOLVE_NO_SYMLINKS)", err)
	}
	if _, err := rootStat(root, "a/link-b/f.txt"); err != nil {
		t.Errorf("os.Root follows a symlink that stays inside: %v", err)
	}
}

// Where openat2 is refused (openat2Off is what an ENOSYS or EPERM sets), Open
// and Stat go through os.Root and Quick has no deep answer.
func TestWithoutOpenat2(t *testing.T) {
	was := openat2Off.Load()
	openat2Off.Store(true)
	t.Cleanup(func() { openat2Off.Store(was) })
	root, outside := tree(t)
	symlink(t, "b", filepath.Join(root, "a", "link-b"))
	symlink(t, outside, filepath.Join(root, "dir-out"))
	if got, err := content(Open(root, "a/link-b/f.txt")); err != nil || got != "inside" {
		t.Errorf("Open = %q, %v", got, err)
	}
	if _, err := content(Open(root, "dir-out/f.txt")); !errors.Is(err, ErrChanged) {
		t.Errorf("Open out of the directory: %v", err)
	}
	if _, err := Stat(root, "dir-out/f.txt"); !errors.Is(err, ErrChanged) {
		t.Errorf("Stat out of the directory: %v", err)
	}
	if _, ok, _ := Quick(filepath.Join(root, "a", "b", "f.txt"), root, "a/b/f.txt"); ok {
		t.Error("Quick answered a deep name without openat2")
	}
}
