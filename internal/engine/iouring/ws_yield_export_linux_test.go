//go:build linux

package iouring

import "net"

// SetTestHookWSYield installs f to run at every WebSocket yield of every
// worker of the process, or removes the hook when f is nil (for the external
// test of the yield).
func SetTestHookWSYield(f func(listenAddr net.Addr)) {
	if f == nil {
		testHookWSYield.Store(nil)
		return
	}
	testHookWSYield.Store(&f)
}
