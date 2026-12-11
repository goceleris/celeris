//go:build linux

package static

import "golang.org/x/sys/unix"

// row1Facts is the filesystem type of dir (statfs f_type) and whether openat2
// answers there (1) or not (0).
func row1Facts(dir string) (fsMagic int64, openat2 int) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err == nil {
		fsMagic = int64(uint32(st.Type))
	}
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC}
	if fd, err := unix.Openat2(unix.AT_FDCWD, dir, &how); err == nil {
		_ = unix.Close(fd)
		openat2 = 1
	}
	return fsMagic, openat2
}
