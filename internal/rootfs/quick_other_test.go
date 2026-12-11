//go:build !linux

package rootfs

func hasQuickDeep() bool { return false }
