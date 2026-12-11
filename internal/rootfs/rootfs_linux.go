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

// Open opens name, a path below dir, for reading, without leaving dir. name is
// the result of resolving the path, so it holds no symlink; "" is dir itself.
// The error wraps [ErrChanged] when a symlink has appeared in it.
func Open(dir, name string) (*os.File, error) {
	if name == "" {
		name = "."
	}
	if !openat2Off.Load() {
		fd, err := openBelow(dir, name, openFlags)
		switch err {
		case nil:
			return os.NewFile(uintptr(fd), filepath.Join(dir, name)), nil
		case unix.ELOOP, unix.EXDEV:
			return nil, changed("open", dir, name)
		case unix.ENOSYS, unix.EPERM:
			openat2Off.Store(true)
		case unix.EAGAIN:
		default:
			return nil, &fs.PathError{Op: "open", Path: filepath.Join(dir, name), Err: err}
		}
	}
	return rootOpen(dir, name)
}

// Stat is the Info of name below dir, as Open would reach it, without opening
// the file: a FIFO does not wait and a device's open is not called.
func Stat(dir, name string) (Info, error) {
	if name == "" {
		name = "."
	}
	if !openat2Off.Load() {
		info, err := statBelow(dir, name)
		switch err {
		case nil:
			return info, nil
		case unix.ELOOP, unix.EXDEV:
			return Info{}, changed("stat", dir, name)
		case unix.ENOSYS, unix.EPERM:
			openat2Off.Store(true)
		case unix.EAGAIN:
		default:
			return Info{}, &fs.PathError{Op: "stat", Path: filepath.Join(dir, name), Err: err}
		}
	}
	return rootStat(dir, name)
}

func quickDeep(full, dir, name string) (Info, bool, error) {
	if openat2Off.Load() {
		// os.Root follows a symlink that stays inside without saying so, and
		// Quick promises that there was none.
		return Info{}, false, nil
	}
	info, err := statBelow(dir, name)
	switch err {
	case nil:
		return info, true, nil
	case unix.ENOENT, unix.ENOTDIR:
		return Info{}, true, &fs.PathError{Op: "stat", Path: full, Err: err}
	case unix.ENOSYS, unix.EPERM:
		openat2Off.Store(true)
	}
	return Info{}, false, nil
}

// statBelow is openBelow with O_PATH and a fstat of the descriptor.
func statBelow(dir, name string) (Info, error) {
	fd, err := openBelow(dir, name, unix.O_PATH)
	if err != nil {
		return Info{}, err
	}
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	_ = unix.Close(fd)
	if err != nil {
		return Info{}, err
	}
	return Info{
		Mode:    fileMode(st.Mode),
		Size:    st.Size,
		ModTime: time.Unix(st.Mtim.Unix()),
	}, nil
}

// openBelow opens name below dir with no symlink anywhere below dir. The whole
// path is tried in one call first, which needs dir's own path to be free of
// symlinks too; a dir that has one (current -> release-N) is opened by itself,
// its symlinks followed, and name is looked up beneath that descriptor.
func openBelow(dir, name string, flags int) (int, error) {
	fd, err := openat2(unix.AT_FDCWD, filepath.Join(dir, name), flags, noLinks)
	if err != unix.ELOOP {
		return fd, err
	}
	var dfd int
	for {
		dfd, err = unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(dfd) }()
	return openat2(dfd, name, flags, noLinks|unix.RESOLVE_BENEATH)
}

func openat2(dirfd int, path string, flags int, resolve uint64) (int, error) {
	// O_NOFOLLOW is not set: with O_PATH it would return a descriptor for a
	// final symlink itself where RESOLVE_NO_SYMLINKS refuses it.
	how := unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Resolve: resolve}
	retried := false
	for {
		fd, err := unix.Openat2(dirfd, path, &how)
		switch {
		case err == unix.EINTR:
		case err == unix.EAGAIN && !retried:
			retried = true
		default:
			return fd, err
		}
	}
}

// fileMode keeps what the callers ask of a mode: regular, directory or neither.
func fileMode(m uint32) fs.FileMode {
	mode := fs.FileMode(m & 0o777)
	switch m & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case unix.S_IFSOCK:
		mode |= fs.ModeSocket
	case unix.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFBLK:
		mode |= fs.ModeDevice
	default:
		mode |= fs.ModeIrregular
	}
	return mode
}
