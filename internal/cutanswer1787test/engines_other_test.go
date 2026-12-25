//go:build !linux

package cutanswer1787test

import (
	"testing"

	"github.com/goceleris/celeris"
)

// cells on a platform without the native engines: std only.
func cells(t *testing.T) []cell {
	t.Helper()
	for _, name := range []string{"epoll", "io_uring", "adaptive"} {
		t.Run(name, func(t *testing.T) { t.Skip("the native engines need linux") })
	}
	return []cell{{"std", celeris.Std}}
}
