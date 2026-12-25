//go:build linux

package keepalive1786test

import (
	"fmt"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/nativetest"
	"github.com/goceleris/celeris/internal/probe"
	"github.com/goceleris/celeris/internal/sockopts"
	"github.com/goceleris/celeris/internal/sockopts/sockoptstest"
)

type cell struct {
	name   string
	engine celeris.EngineType
}

// cells returns the engines this runner can run, with a skip and its reason for
// io_uring and adaptive when it cannot run them (as internal/cutanswer1787test).
func cells(t *testing.T) []cell {
	t.Helper()
	out := []cell{{"epoll", celeris.Epoll}}
	if p := probe.Probe(); p.IOUringTier >= celerisengine.High && p.ProvidedBuffers {
		return append(out, cell{"io_uring", celeris.IOUring}, cell{"adaptive", celeris.Adaptive})
	}
	p := probe.Probe()
	reason := fmt.Sprintf("io_uring tier=%s kernel=%s provided_buffers=%v: no io_uring cell on this runner", p.IOUringTier.String(), p.KernelVersion, p.ProvidedBuffers)
	for _, name := range []string{"io_uring", "adaptive"} {
		t.Run(name, func(t *testing.T) { t.Skip(reason) })
	}
	return out
}

func start(t *testing.T, c cell, cfg celeris.Config, register func(s *celeris.Server)) string {
	t.Helper()
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		cfg.Engine, cfg.Addr = c.engine, addr
		cfg.ShutdownTimeout = 2 * time.Second
		s := celeris.New(cfg)
		register(s)
		return s
	}, nativetest.Options[*celeris.Server]{})
	if info := r.Server.EngineInfo(); info == nil || info.Type != c.engine {
		t.Fatalf("the server for %s runs %+v", c.name, info)
	}
	return r.Addr
}

// checkAccepted reads the keep-alive options of the server-side sockets of a few
// new connections to addr (more than one, so that more than one of a native
// engine's listen sockets is likely to have accepted).
func checkAccepted(t *testing.T, addr string, want sockopts.KeepAlive) {
	t.Helper()
	for range 8 {
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		sockoptstest.RoundTrip(t, c)
		for _, o := range []struct {
			name       string
			level, opt int
			want       int
		}{
			{"SO_KEEPALIVE", unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1},
			{"TCP_KEEPIDLE", unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, want.Idle},
			{"TCP_KEEPINTVL", unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, want.Interval},
			{"TCP_KEEPCNT", unix.IPPROTO_TCP, unix.TCP_KEEPCNT, want.Probes},
		} {
			if got := sockoptstest.Accepted(t, c, o.level, o.opt); got != o.want {
				t.Errorf("accepted socket: %s = %d, want %d", o.name, got, o.want)
			}
		}
		if t.Failed() {
			return
		}
	}
}

func ping(s *celeris.Server) {
	s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "pong") })
}

// TestAcceptedSocketsCarryKeepAlive is celeris#1786: on every engine an accepted
// socket carries Go's keep-alive. On std that is net/http's own doing, and the
// cell is the check that the native engines match it.
func TestAcceptedSocketsCarryKeepAlive(t *testing.T) {
	for _, c := range append(cells(t), cell{"std", celeris.Std}) {
		t.Run(c.name, func(t *testing.T) {
			addr := start(t, c, celeris.Config{}, ping)
			checkAccepted(t, addr, sockopts.KeepAlive{Idle: 15, Interval: 15, Probes: 9})
		})
	}
}

// TestAcceptedSocketsInheritFromTheListener gives the listen sockets values that
// are no system's default (TCP_KEEPCNT is 9 both in Go and in Linux), so each of
// the three numbers read on an accepted socket can only have come from them.
func TestAcceptedSocketsInheritFromTheListener(t *testing.T) {
	want := sockopts.KeepAlive{Idle: 41, Interval: 7, Probes: 4}
	for _, c := range cells(t) {
		t.Run(c.name, func(t *testing.T) {
			// Registered before the server, so it runs after the server has stopped.
			t.Cleanup(sockopts.SetListenKeepAliveForTest(want))
			addr := start(t, c, celeris.Config{}, ping)
			checkAccepted(t, addr, want)
		})
	}
}
