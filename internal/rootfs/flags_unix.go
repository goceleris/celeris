//go:build !linux && !windows

package rootfs

import (
	"os"
	"syscall"
)

// openFlags is how a file is opened for serving: O_NONBLOCK changes nothing for
// a regular file, and keeps the open of a FIFO from waiting for a writer.
const openFlags = os.O_RDONLY | syscall.O_NONBLOCK
