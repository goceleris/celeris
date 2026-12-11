//go:build linux

package rootfs

import (
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// openFlags is how a file is opened for serving: O_NONBLOCK changes nothing for
// a regular file, and keeps the open of a FIFO from waiting for a writer.
const openFlags = os.O_RDONLY | syscall.O_NONBLOCK

// noLinks refuses every symlink in the path, the magic links of /proc included.
const noLinks = unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS

// openat2Off is set once openat2 has answered ENOSYS (a kernel before 5.6) or
// EPERM (a seccomp filter that does not know the call). Every lookup from then
// on goes through os.Root.
var openat2Off atomic.Bool

// fastOpen opens name below dir in one openat2 call that follows no symlink.
// answered false means the call has no answer and os.Root must be asked.
func fastOpen(dir, name string) (f *os.File, answered bool, err error) {
	full := filepath.Join(dir, name)
	fd, err := openat2(full, openFlags)
	switch err {
	case nil:
		return os.NewFile(uintptr(fd), full), true, nil
	case unix.ENOENT, unix.ENOTDIR:
		// A symlink on the way would have been ELOOP before either.
		return nil, true, &fs.PathError{Op: "open", Path: full, Err: err}
	}
	return nil, false, nil
}

// fastStat is fastOpen with O_PATH and a fstat of the descriptor.
func fastStat(dir, name string) (info Info, answered bool, err error) {
	full := filepath.Join(dir, name)
	// O_NOFOLLOW is not set: with O_PATH it would return a descriptor for a
	// final symlink itself where RESOLVE_NO_SYMLINKS refuses it.
	fd, err := openat2(full, unix.O_PATH)
	switch err {
	case nil:
	case unix.ENOENT, unix.ENOTDIR:
		return Info{}, true, &fs.PathError{Op: "stat", Path: full, Err: err}
	default:
		return Info{}, false, nil
	}
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	_ = unix.Close(fd)
	if err != nil {
		return Info{}, false, nil
	}
	return Info{Mode: fileMode(st.Mode), Size: st.Size, ModTime: time.Unix(st.Mtim.Unix())}, true, nil
}

// openat2 opens path with every symlink refused. ENOSYS and EPERM turn it off
// for the life of the process.
func openat2(path string, flags int) (int, error) {
	if openat2Off.Load() {
		return -1, unix.ENOSYS
	}
	how := unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Resolve: noLinks}
	for {
		fd, err := unix.Openat2(unix.AT_FDCWD, path, &how)
		switch err {
		case unix.EINTR:
			continue
		case unix.ENOSYS, unix.EPERM:
			openat2Off.Store(true)
		}
		return fd, err
	}
}
