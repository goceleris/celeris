//go:build darwin

package swaptest

import "golang.org/x/sys/unix"

// Exchange swaps the two names in one step.
func Exchange(a, b string) error {
	return unix.RenamexNp(a, b, unix.RENAME_SWAP)
}
