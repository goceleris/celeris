//go:build windows

package rootfs

import (
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
)

func mkfifo(string) error { return errors.New("no FIFOs on Windows") }

// A directory junction that points inside the directory has served files and
// still does; one that points out of it is refused.
func TestJunctions(t *testing.T) {
	root, outside := tree(t)
	junction := func(name, target string) {
		t.Helper()
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", name, target).CombinedOutput(); err != nil {
			t.Skipf("cannot make a junction: %v: %s", err, out)
		}
	}
	junction(filepath.Join(root, "in"), filepath.Join(root, "a"))
	junction(filepath.Join(root, "out"), outside)
	if got, err := content(Open(root, "in/b/f.txt", "in/b/f.txt")); err != nil || got != "inside" {
		t.Errorf("Open through a junction inside = %q, %v", got, err)
	}
	if info, err := Stat(root, "in/b/f.txt", "in/b/f.txt"); err != nil || info.Size != 6 {
		t.Errorf("Stat through a junction inside = %+v, %v", info, err)
	}
	if got, err := content(Open(root, "out/f.txt", "out/f.txt")); err == nil {
		t.Errorf("Open through a junction out of the directory = %q", got)
	}
	if info, err := Stat(root, "out/f.txt", "out/f.txt"); err == nil {
		t.Errorf("Stat through a junction out of the directory = %+v", info)
	}
}
