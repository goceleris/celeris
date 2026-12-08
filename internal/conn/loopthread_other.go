//go:build !linux

package conn

// RegisterLoopThread is a no-op: the native engines are Linux only.
func RegisterLoopThread() (unregister func()) { return func() {} }

// OnLoopThread is false: there is no event loop to be on.
func OnLoopThread() bool { return false }
