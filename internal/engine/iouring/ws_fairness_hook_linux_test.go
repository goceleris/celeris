//go:build linux

package iouring_test

import (
	"net"
	"os"
	"sync/atomic"
	"testing"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/iouring"
)

// fairYields counts the WebSocket yields of the test's own server (-1 when
// the build makes none: the yieldoff placement control).
type fairYields struct {
	addr atomic.Pointer[string]
	n    *atomic.Int64
}

func fairYieldCounter(t *testing.T) *fairYields {
	t.Helper()
	y := &fairYields{n: new(atomic.Int64)}
	// WSFAIR_NOHOOK=1: no hook, for throughput windows compared with a
	// build that has none (main, -tags yieldoff).
	if !engine.WSYieldAsk || os.Getenv("WSFAIR_NOHOOK") == "1" {
		y.n.Store(-1 << 40)
		return y
	}
	p := &y.addr
	n := y.n
	iouring.SetTestHookWSYield(func(a net.Addr) {
		if s := p.Load(); s != nil && a != nil && a.String() == *s {
			n.Add(1)
		}
	})
	t.Cleanup(func() { iouring.SetTestHookWSYield(nil) })
	return y
}

func (y *fairYields) own(addr string) { y.addr.Store(&addr) }

func (y *fairYields) load() int64 {
	if v := y.n.Load(); v < 0 {
		return -1
	}
	return y.n.Load()
}

func fairEngineStats() string { return "" }
