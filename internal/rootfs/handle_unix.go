//go:build linux || darwin

package rootfs

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// at is what the fast lookup of name is given: full, the whole path, while the
// base has no handle, and name beneath the handle once it has one.
func (b *Base) at(full, name string) (dirfd int, path string) {
	if b.handle == 0 || !filepath.IsLocal(name) {
		return unix.AT_FDCWD, full
	}
	return b.handle - 1, name
}

// retry reports, after a lookup of name ended in err, whether to run it again
// beneath a handle of the base, which it opens: the symlink that was refused may
// be one in the base's own path. Only a name that cannot lead out of a directory
// by itself is looked up beneath a handle.
func (b *Base) retry(name string, err error) bool {
	if err != unix.ELOOP || b.handle != 0 || !filepath.IsLocal(name) {
		return false
	}
	return b.open()
}

// open opens the handle of the base, following the symlinks in Dir, unless it is
// open already.
func (b *Base) open() bool {
	if b.handle != 0 {
		return true
	}
	for {
		fd, err := openDir(b.Dir)
		switch err {
		case nil:
			b.handle = fd + 1
			return true
		case unix.EINTR:
			continue
		}
		return false
	}
}

func closeHandle(fd int) { _ = unix.Close(fd) }
