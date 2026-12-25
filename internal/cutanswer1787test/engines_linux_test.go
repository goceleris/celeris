//go:build linux

package cutanswer1787test

import (
	"fmt"
	"testing"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/probe"
)

// cells returns the engines this runner can run, with a skip and its reason for
// io_uring and adaptive when it cannot run them (the shape of cells1766 in
// internal/swclose1766test).
func cells(t *testing.T) []cell {
	t.Helper()
	out := []cell{{"epoll", celeris.Epoll}}
	if p := probe.Probe(); p.IOUringTier >= celerisengine.High && p.ProvidedBuffers {
		out = append(out, cell{"io_uring", celeris.IOUring}, cell{"adaptive", celeris.Adaptive})
	} else {
		reason := fmt.Sprintf("io_uring tier=%s kernel=%s provided_buffers=%v: no io_uring cell on this runner", p.IOUringTier.String(), p.KernelVersion, p.ProvidedBuffers)
		for _, name := range []string{"io_uring", "adaptive"} {
			t.Run(name, func(t *testing.T) { t.Skip(reason) })
		}
	}
	return append(out, cell{"std", celeris.Std})
}
