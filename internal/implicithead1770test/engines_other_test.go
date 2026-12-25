//go:build !linux

package implicithead1770test

import (
	"testing"

	"github.com/goceleris/celeris"
)

// cells1770 on a platform without the native engines: std only, so that the
// cells can be run on a developer machine. The others skip (CI is linux).
func cells1770(t *testing.T) []cell1770 {
	t.Helper()
	for _, name := range []string{"epoll", "io_uring", "adaptive"} {
		t.Run(name, func(t *testing.T) { t.Skip("the native engines need linux") })
	}
	return []cell1770{{"std", celeris.Std}}
}
