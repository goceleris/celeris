//go:build !linux

package wsstale1775test

import "testing"

// cells1775 on a platform without the native engines: no cell runs, each
// engine skips. std has no engine WebSocket either (UpgradeWebSocket returns
// false there).
func cells1775(t *testing.T) []cell1775 {
	t.Helper()
	for _, name := range []string{"epoll", "io_uring", "adaptive", "std"} {
		t.Run(name, func(t *testing.T) { t.Skip("the native engines need linux; std has no engine WebSocket") })
	}
	return nil
}
