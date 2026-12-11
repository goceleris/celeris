//go:build darwin

package rootfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// openDenied is the answer to an os.Root open that failed with err. os.Root
// opens every directory on the way for reading, so a directory that can only be
// searched (mode 0711, 0111) fails it with EACCES, where an open by path needs
// no more than the search permission. For that case the file is opened by path
// with O_NOFOLLOW_ANY, which refuses a symlink anywhere in the path.
func openDenied(dir, name string, err error) (*os.File, error) {
	if !errors.Is(err, fs.ErrPermission) {
		return nil, err
	}
	full := filepath.Join(dir, name)
	f, e := os.OpenFile(full, openFlags|unix.O_NOFOLLOW_ANY, 0)
	switch {
	case e == nil:
		return f, nil
	case errors.Is(e, syscall.ELOOP):
		return nil, changed("open", dir, name)
	}
	return nil, err
}
