//go:build !linux

package rootfs

import "os"

// Open opens name, a path below dir, for reading, without leaving dir. name is
// the result of resolving the path, so it holds no symlink; "" is dir itself.
// The error wraps [ErrChanged] when a symlink that leads out of dir has
// appeared in it.
func Open(dir, name string) (*os.File, error) {
	if name == "" {
		name = "."
	}
	return rootOpen(dir, name)
}

// Stat is the Info of name below dir, as Open would reach it, without opening
// the file.
func Stat(dir, name string) (Info, error) {
	if name == "" {
		name = "."
	}
	return rootStat(dir, name)
}

// quickDeep has no answer: os.Root follows a symlink that stays inside without
// saying so, and Quick promises that there was none.
func quickDeep(_, _, _ string) (Info, bool, error) { return Info{}, false, nil }
