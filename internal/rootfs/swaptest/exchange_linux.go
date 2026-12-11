//go:build linux

package swaptest

import "golang.org/x/sys/unix"

// Exchange swaps the two names in one step.
func Exchange(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}
