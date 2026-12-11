//go:build darwin

package rootfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// atSymlinkNofollowAny is AT_SYMLINK_NOFOLLOW_ANY of <sys/fcntl.h>, which
// x/sys/unix does not define: fstatat follows no symlink in the path. A symlink
// that is the last element is not an error; its own stat is returned.
const atSymlinkNofollowAny = 0x0800

// fastWorks asks the kernel once whether it honours both flags: /var is a
// symlink on macOS, so a path through it must be refused. A kernel that ignored
// a flag would follow the link, and then only os.Root is used.
var fastWorks = sync.OnceValue(func() bool {
	const throughALink = "/var/tmp"
	var st unix.Stat_t
	if unix.Fstatat(unix.AT_FDCWD, throughALink, &st, atSymlinkNofollowAny) != unix.ELOOP {
		return false
	}
	fd, err := unix.Open(throughALink, unix.O_RDONLY|unix.O_NOFOLLOW_ANY|unix.O_CLOEXEC, 0)
	if err == nil {
		_ = unix.Close(fd)
	}
	return err == unix.ELOOP
})

// fastOpen opens name below dir with O_NOFOLLOW_ANY, which refuses a symlink
// anywhere in the path. answered false means the call has no answer (ELOOP,
// ENOTSUP, any other error) and os.Root must be asked.
func fastOpen(dir, name string) (f *os.File, answered bool, err error) {
	if !fastWorks() {
		return nil, false, nil
	}
	f, err = os.OpenFile(filepath.Join(dir, name), openFlags|unix.O_NOFOLLOW_ANY, 0)
	switch {
	case err == nil:
		return f, true, nil
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENOTDIR):
		return nil, true, err
	}
	return nil, false, nil
}

// fastStat is one fstatat that follows no symlink; nothing is opened.
func fastStat(dir, name string) (info Info, answered bool, err error) {
	if !fastWorks() {
		return Info{}, false, nil
	}
	full := filepath.Join(dir, name)
	var st unix.Stat_t
	for {
		err = unix.Fstatat(unix.AT_FDCWD, full, &st, atSymlinkNofollowAny)
		if err != unix.EINTR {
			break
		}
	}
	switch {
	case err == unix.ENOENT, err == unix.ENOTDIR:
		return Info{}, true, &fs.PathError{Op: "stat", Path: full, Err: err}
	case err != nil, st.Mode&unix.S_IFMT == unix.S_IFLNK:
		// A final symlink comes back as itself: refused like any other.
		return Info{}, false, nil
	}
	return Info{Mode: fileMode(uint32(st.Mode)), Size: st.Size, ModTime: time.Unix(st.Mtim.Unix())}, true, nil
}
