//go:build linux

package redis

import (
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/driver/internal/busypolltest"
	"github.com/goceleris/celeris/internal/nativetest"
)

// ctxWatcherStartedModes are the modes that need a platform's own engine: an
// epoll engine that has not started (its standalone loop runs the commands on
// the event loop) and one that has (its command conns run direct, "integrated"),
// and a started io_uring engine where the host runs one (its conns are direct as
// well; a host without io_uring just does not have the mode).
func ctxWatcherStartedModes(t *testing.T) map[string][]Option {
	m := map[string][]Option{
		"engine-not-started-epoll":          {WithEngine(busypolltest.NewServer(0))},
		"engine-started-epoll (integrated)": {WithEngine(busypolltest.StartServer(t, 0))},
	}
	if srv := startIOUringServer(t); srv != nil {
		m["engine-started-io_uring (integrated)"] = []Option{WithEngine(srv)}
	}
	return m
}

// startIOUringServer runs a celeris server on the io_uring engine, with no routes,
// and returns it once it is listening, or nil if this host cannot run one.
func startIOUringServer(t *testing.T) *celeris.Server {
	t.Helper()
	// The engine binds 127.0.0.1:0 and holds the port itself
	// (nativetest.StartAddr, celeris#1653). Any other Start error means this
	// host cannot run io_uring and the mode is left out; an address refusal
	// is never read as that (it fails the test after the helper's retries).
	// A server that does not bind now fails the test, where it used to
	// drop the mode (the helper never asks Absent about that).
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		return celeris.New(celeris.Config{Addr: addr, Engine: celeris.IOUring})
	}, nativetest.Options[*celeris.Server]{
		Absent: func(error) bool { return true },
	})
	if r == nil {
		t.Log("the io_uring engine cannot run on this host: no io_uring mode")
		return nil
	}
	if r.Server.EventLoopProvider() == nil {
		t.Log("the io_uring server has no EventLoopProvider: no io_uring mode")
		return nil
	}
	return r.Server
}
