//go:build !linux && !darwin

package rootfs

import "os"

// There is no single-call lookup here that refuses every symlink: every Open and
// Stat is os.Root's.
func fastOpen(_ *Base, _ string) (f *os.File, answered bool, err error) { return nil, false, nil }

func fastStat(_ *Base, _ string) (info Info, answered bool, err error) { return Info{}, false, nil }

// closeHandle has nothing to close: a Base opens no handle here.
func closeHandle(int) {}
