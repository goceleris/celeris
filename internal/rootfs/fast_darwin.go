//go:build darwin

package rootfs

import (
	"io/fs"
	"os"
	"path/filepath"
	"sync"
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

// oSearch is O_SEARCH of <sys/fcntl.h> (O_EXEC|O_DIRECTORY): a descriptor of a
// directory to look names up in, which needs only the permission to search it.
const oSearch = 0x40000000 | unix.O_DIRECTORY

// openDir opens a base directory, following its symlinks.
func openDir(dir string) (int, error) {
	return unix.Open(dir, oSearch|unix.O_CLOEXEC, 0)
}

// fastOpen opens name below b with O_NOFOLLOW_ANY, which refuses a symlink
// anywhere in the path it is given: the whole path while b has no handle, name
// beneath the handle once it has one. answered false means the call has no
// answer (ELOOP, ENOTSUP, any other error) and os.Root must be asked.
func fastOpen(b *Base, name string) (f *os.File, answered bool, err error) {
	if !fastWorks() {
		return nil, false, nil
	}
	full := filepath.Join(b.Dir, name)
	dirfd, path := b.at(full, name)
	fd, err := openNoFollowAny(dirfd, path)
	if b.retry(name, err) {
		dirfd, path = b.at(full, name)
		fd, err = openNoFollowAny(dirfd, path)
	}
	switch err {
	case nil:
		// O_NONBLOCK was for the open (a FIFO must not wait for a writer) and
		// is cleared before os.NewFile: given a non-blocking descriptor it
		// adds the file to kqueue, which os does not do for the files it
		// opens itself and which costs microseconds on each.
		_ = unix.SetNonblock(fd, false)
		return os.NewFile(uintptr(fd), full), true, nil
	case unix.ENOENT, unix.ENOTDIR:
		return nil, true, &fs.PathError{Op: "open", Path: full, Err: err}
	}
	return nil, false, nil
}

func openNoFollowAny(dirfd int, path string) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, path, openFlags|unix.O_NOFOLLOW_ANY|unix.O_CLOEXEC, 0)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

// fastStat is one fstatat that follows no symlink below b; the file is not
// opened.
func fastStat(b *Base, name string) (info Info, answered bool, err error) {
	if !fastWorks() {
		return Info{}, false, nil
	}
	full := filepath.Join(b.Dir, name)
	var st unix.Stat_t
	dirfd, path := b.at(full, name)
	err = statNoFollowAny(dirfd, path, &st)
	if b.retry(name, err) {
		dirfd, path = b.at(full, name)
		err = statNoFollowAny(dirfd, path, &st)
	}
	switch err {
	case nil:
		return Info{Mode: fileMode(uint32(st.Mode)), Size: st.Size, ModTime: time.Unix(st.Mtim.Unix())}, true, nil
	case unix.ENOENT, unix.ENOTDIR:
		return Info{}, true, &fs.PathError{Op: "stat", Path: full, Err: err}
	}
	return Info{}, false, nil
}

// statNoFollowAny is fstatat with AT_SYMLINK_NOFOLLOW_ANY. A symlink that is the
// last element comes back as itself: it is refused here like any other.
func statNoFollowAny(dirfd int, path string, st *unix.Stat_t) error {
	for {
		err := unix.Fstatat(dirfd, path, st, atSymlinkNofollowAny)
		switch {
		case err == unix.EINTR:
			continue
		case err == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK:
			return unix.ELOOP
		}
		return err
	}
}
