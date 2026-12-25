//go:build linux

package implicithead1770test

import (
	"fmt"
	"testing"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/probe"
)

// cells1770 returns the engines this runner can run, and emits a skip with its
// reason for each of io_uring and adaptive that it cannot: t.Run(name, Skip)
// directly under the top-level test, so that its line is
// "--- SKIP: <Top>/io_uring (" and "--- SKIP: <Top>/adaptive (" and one regex
// covers every top-level test of this package (the shape of cells1759 in
// middleware/sse/internal/h2cclose1759test). epoll and std never skip: a start
// that fails there fails the test.
func cells1770(t *testing.T) []cell1770 {
	t.Helper()
	cells := []cell1770{{"epoll", celeris.Epoll}}
	if p := probe.Probe(); p.IOUringTier >= celerisengine.High && p.ProvidedBuffers {
		cells = append(cells, cell1770{"io_uring", celeris.IOUring}, cell1770{"adaptive", celeris.Adaptive})
	} else {
		reason := fmt.Sprintf("io_uring tier=%s kernel=%s provided_buffers=%v: no io_uring cell on this runner", p.IOUringTier.String(), p.KernelVersion, p.ProvidedBuffers)
		for _, name := range []string{"io_uring", "adaptive"} {
			t.Run(name, func(t *testing.T) { t.Skip(reason) })
		}
	}
	return append(cells, cell1770{"std", celeris.Std})
}
