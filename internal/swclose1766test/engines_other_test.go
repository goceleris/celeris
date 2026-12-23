//go:build !linux

package swclose1766test

import (
	"testing"

	"github.com/goceleris/celeris"
)

// cells1766 on a platform without the native engines: std only, so that the
// cells can be run on a developer machine. The others skip (CI is linux).
func cells1766(t *testing.T) []cell1766 {
	t.Helper()
	for _, name := range []string{"epoll", "io_uring", "adaptive"} {
		t.Run(name, func(t *testing.T) { t.Skip("the native engines need linux") })
	}
	return []cell1766{{"std", celeris.Std}}
}
