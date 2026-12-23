//go:build linux

package wsstale1775test

import (
	"fmt"
	"testing"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/probe"
)

// cells1775 returns the native engines this runner can run, and emits a skip
// with its reason for each of io_uring and adaptive that it cannot. std is not
// a cell: it has no engine WebSocket (UpgradeWebSocket returns false there).
func cells1775(t *testing.T) []cell1775 {
	t.Helper()
	cells := []cell1775{{"epoll", celeris.Epoll}}
	if p := probe.Probe(); p.IOUringTier >= celerisengine.High && p.ProvidedBuffers {
		cells = append(cells, cell1775{"io_uring", celeris.IOUring}, cell1775{"adaptive", celeris.Adaptive})
	} else {
		reason := fmt.Sprintf("io_uring tier=%s kernel=%s provided_buffers=%v: no io_uring cell on this runner", p.IOUringTier.String(), p.KernelVersion, p.ProvidedBuffers)
		for _, name := range []string{"io_uring", "adaptive"} {
			t.Run(name, func(t *testing.T) { t.Skip(reason) })
		}
	}
	return cells
}
