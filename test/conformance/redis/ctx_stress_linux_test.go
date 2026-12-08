//go:build redis && linux

package redis_test

import (
	"testing"

	"github.com/goceleris/celeris"
	celredis "github.com/goceleris/celeris/driver/redis"
	"github.com/goceleris/celeris/internal/nativetest"
)

func stressPlatformModes(t *testing.T) map[string][]celredis.Option {
	m := map[string][]celredis.Option{
		"engine-not-started-epoll": {celredis.WithEngine(celeris.New(celeris.Config{Addr: "127.0.0.1:0", Engine: celeris.Epoll}))},
	}
	if srv := startServer(t, celeris.Epoll); srv != nil {
		m["engine-started-epoll (integrated)"] = []celredis.Option{celredis.WithEngine(srv)}
	}
	if srv := startServer(t, celeris.IOUring); srv != nil {
		m["engine-started-io_uring (integrated)"] = []celredis.Option{celredis.WithEngine(srv)}
	}
	return m
}

// startServer runs a celeris server on engine et, on a port it binds itself and with
// no routes, and returns it once it is listening; nil when this host cannot run
// that engine (the mode is then left out).
func startServer(t *testing.T, et celeris.EngineType) *celeris.Server {
	t.Helper()
	// The engine binds 127.0.0.1:0 and holds the port itself
	// (nativetest.StartAddr, celeris#1653). Any other Start error means this
	// host cannot run that engine and the mode is left out; an address
	// refusal is never read as that (it fails the test after the helper's
	// retries).
	// A server that does not bind now fails the test, where it used to
	// drop the mode (the helper never asks Absent about that).
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		return celeris.New(celeris.Config{Addr: addr, Engine: et})
	}, nativetest.Options[*celeris.Server]{
		Absent: func(error) bool { return true },
	})
	if r == nil {
		t.Logf("the %v engine cannot run on this host: no such mode", et)
		return nil
	}
	if r.Server.EventLoopProvider() == nil {
		t.Logf("the %v server has no EventLoopProvider: no such mode", et)
		return nil
	}
	return r.Server
}
