//go:build !linux && !darwin

package rootfs

func hasFast() bool { return false }
