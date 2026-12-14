//go:build !windows

package rootfs

// followJunctions is for Windows' directory junctions; there are none here.
func followJunctions(_, _ string) (string, bool) { return "", false }
