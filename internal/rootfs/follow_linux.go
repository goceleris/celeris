//go:build linux

package rootfs

import (
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// followed lets the kernel follow the symlinks of a path and refuses, in the
// same step, every one that leaves the directory the path is looked up beneath:
// an absolute target, or a ".." that climbs above it. The magic links of /proc
// are refused.
const followed = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS

// procOff is set once /proc has not said where a descriptor leads. Without that
// a followed path cannot be judged by the name it ends at.
var procOff atomic.Bool

// Follows reports whether the kernel can follow the symlinks of a path and keep
// it below a base: it needs openat2.
func Follows() bool { return !openat2Off.Load() }

// openFollowed opens name beneath the handle of b, which it opens if need be,
// following symlinks as far as they stay beneath it. ok false: refused, nothing
// there, or no openat2.
func (b *Base) openFollowed(name string, flags int) (fd int, ok bool) {
	if openat2Off.Load() || !filepath.IsLocal(name) || !b.open() {
		return -1, false
	}
	how := unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Resolve: followed}
	// EAGAIN is the kernel asking again: something was renamed while it was
	// taking a "..", and it could not be sure where that led.
	for range 8 {
		fd, err := unix.Openat2(b.handle-1, name, &how)
		switch err {
		case nil:
			return fd, true
		case unix.EINTR, unix.EAGAIN:
			continue
		case unix.ENOSYS, unix.EPERM:
			openat2Off.Store(true)
		}
		return -1, false
	}
	return -1, false
}

// followStat is the Info of the file name leads to, by openat2 with O_PATH: the
// file is not opened for reading, so a FIFO does not wait and a device's open is
// not called.
func followStat(b *Base, name string, hidden func(rel string) bool) (Info, bool) {
	if hidden != nil && procOff.Load() {
		return Info{}, false
	}
	fd, ok := b.openFollowed(name, unix.O_PATH)
	if !ok {
		return Info{}, false
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return Info{}, false
	}
	// Where it ended up matters only to a caller that hides names.
	if hidden != nil {
		if _, ok := b.target(fd, hidden); !ok {
			return Info{}, false
		}
	}
	return Info{Mode: fileMode(st.Mode), Size: st.Size, ModTime: time.Unix(st.Mtim.Unix())}, true
}

// followOpen opens the file name leads to for reading.
func followOpen(b *Base, name string, hidden func(rel string) bool) (*os.File, string, bool) {
	if procOff.Load() {
		return nil, "", false
	}
	fd, ok := b.openFollowed(name, openFlags)
	if !ok {
		return nil, "", false
	}
	target, ok := b.target(fd, hidden)
	if !ok {
		_ = unix.Close(fd)
		return nil, "", false
	}
	return os.NewFile(uintptr(fd), target), target, true
}

// target is the path, with no symlink in it, of the file fd has open, if hidden
// allows the part of it below the base. ok false also when it cannot be told.
func (b *Base) target(fd int, hidden func(rel string) bool) (string, bool) {
	p, ok := pathOf(fd)
	if !ok || !allowed(p, func() (string, bool) { return pathOf(b.handle - 1) }, hidden) {
		return "", false
	}
	return p, true
}

// pathOf asks /proc what file a descriptor has open.
func pathOf(fd int) (string, bool) {
	var buf [4096]byte // PATH_MAX
	n, err := unix.Readlink("/proc/self/fd/"+strconv.Itoa(fd), buf[:])
	if err != nil {
		// The descriptor is open, so it is /proc that is missing or closed to
		// this process.
		procOff.Store(true)
		return "", false
	}
	return linkedPath(buf[:n], len(buf))
}
