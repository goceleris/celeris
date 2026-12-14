//go:build darwin

package rootfs

import "testing"

func hasFast() bool { return fastWorks() }

// Without this a lookup that always fell back to os.Root would pass every other
// test.
func TestNoFollowAnyIsUsed(t *testing.T) {
	root, _ := tree(t)
	if !fastWorks() {
		t.Fatal("the kernel does not honour O_NOFOLLOW_ANY and AT_SYMLINK_NOFOLLOW_ANY")
	}
	if _, answered, err := fastStat(base(t, root), "a/b/f.txt"); !answered || err != nil {
		t.Errorf("fastStat did not answer for a plain file (answered %v, %v)", answered, err)
	}
	if got, err := content(mustAnswer(t)(fastOpen(base(t, root), "a/b/f.txt"))); err != nil || got != "inside" {
		t.Errorf("fastOpen = %q, %v", got, err)
	}
}
