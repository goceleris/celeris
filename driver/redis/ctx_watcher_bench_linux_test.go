//go:build linux

package redis_test

import (
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/driver/redis"
	"github.com/goceleris/celeris/internal/nativetest"
)

type benchMode = struct {
	name string
	opts []redis.Option
}

func benchStarted(b *testing.B, et celeris.EngineType) *celeris.Server {
	b.Helper()
	// The engine binds 127.0.0.1:0 and holds the port itself
	// (nativetest.StartAddr, celeris#1653). Any other Start error leaves the
	// mode out (nil); an address refusal is never read as that.
	// A server that does not bind now fails the test, where it used to
	// drop the mode (the helper never asks Absent about that).
	r := nativetest.StartAddr(b, func(addr string) *celeris.Server {
		return celeris.New(celeris.Config{Addr: addr, Engine: et})
	}, nativetest.Options[*celeris.Server]{
		Absent: func(error) bool { return true },
	})
	if r == nil {
		return nil
	}
	return r.Server
}

// benchPlatformModes are the integrated modes: a started epoll and a started
// io_uring engine (left out where the host cannot run one).
func benchPlatformModes(b *testing.B) []benchMode {
	var m []benchMode
	if srv := benchStarted(b, celeris.Epoll); srv != nil {
		m = append(m, benchMode{"integrated-epoll", []redis.Option{redis.WithEngine(srv)}})
	}
	if srv := benchStarted(b, celeris.IOUring); srv != nil {
		m = append(m, benchMode{"integrated-io_uring", []redis.Option{redis.WithEngine(srv)}})
	}
	return m
}
