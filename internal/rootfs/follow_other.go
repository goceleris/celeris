//go:build !linux

package rootfs

import "os"

// Follows reports whether the kernel can follow the symlinks of a path and keep
// it below a base. Only Linux can here: elsewhere the caller resolves the path
// and calls Open or Stat with the result.
func Follows() bool { return false }

func followStat(_ *Base, _ string, _ func(rel string) bool) (Info, bool) { return Info{}, false }

func followOpen(_ *Base, _ string, _ func(rel string) bool) (*os.File, string, bool) {
	return nil, "", false
}
