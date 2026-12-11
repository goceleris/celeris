//go:build !darwin

package rootfs

import "os"

// openDenied is the answer to an os.Root open that failed with err: err.
func openDenied(_, _ string, err error) (*os.File, error) { return nil, err }
