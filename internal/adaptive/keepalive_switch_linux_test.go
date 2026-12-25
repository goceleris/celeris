//go:build linux

package adaptive

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
	"github.com/goceleris/celeris/internal/sockopts/sockoptstest"
)

// TestKeepAliveSurvivesAnAdaptiveSwitch is celeris#1786 across switches. The
// standby's listen sockets are made at the first switch, and the start engine's
// are made again at the switch back (PrepareResume and the resume), so the
// test switches twice, from each start engine, and after each switch reads the
// keep-alive options on connections the promoted engine accepted and on the one
// opened before the first switch, which has changed engines.
func TestKeepAliveSurvivesAnAdaptiveSwitch(t *testing.T) {
	for _, start := range []struct {
		env         string
		home, other engine.EngineType
	}{
		{"epoll", engine.Epoll, engine.IOUring},
		{"iouring", engine.IOUring, engine.Epoll},
	} {
		t.Run(start.env, func(t *testing.T) {
			t.Setenv("CELERIS_ADAPTIVE_START", start.env)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("pick port: %v", err)
			}
			addr := ln.Addr().String()
			_ = ln.Close()
			e, err := New(resource.Config{
				Addr:      addr,
				Engine:    engine.Adaptive,
				Protocol:  engine.HTTP1,
				Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
				Resources: resource.Resources{Workers: 2},
			}, respHandler{}, nil)
			if err != nil {
				t.Fatalf("adaptive.New: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			ended := make(chan struct{})
			go func() { done <- e.Listen(ctx); close(ended) }()
			t.Cleanup(func() {
				cancel()
				select {
				case <-ended:
				case <-time.After(10 * time.Second):
					t.Error("adaptive engine did not stop within 10s")
				}
			})
			awaitBoundOrFail890(t, e, cancel, done, ended)
			if a := e.ActiveEngine().Type(); a != start.home {
				t.Fatalf("PREMISE: started on %v, want %v", a, start.home)
			}

			check := func(c net.Conn, what string) {
				t.Helper()
				sockoptstest.RoundTrip(t, c)
				for _, o := range []struct {
					name       string
					level, opt int
					want       int
				}{
					{"SO_KEEPALIVE", unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1},
					{"TCP_KEEPIDLE", unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 15},
					{"TCP_KEEPINTVL", unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, 15},
					{"TCP_KEEPCNT", unix.IPPROTO_TCP, unix.TCP_KEEPCNT, 9},
				} {
					if got := sockoptstest.Accepted(t, c, o.level, o.opt); got != o.want {
						t.Errorf("%s: %s = %d, want %d", what, o.name, got, o.want)
					}
				}
			}
			dial := func() net.Conn {
				t.Helper()
				c, err := net.DialTimeout("tcp", addr, 3*time.Second)
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				t.Cleanup(func() { _ = c.Close() })
				return c
			}

			pre := dial()
			check(pre, "before a switch, on "+start.home.String())

			for _, to := range []engine.EngineType{start.other, start.home} {
				e.ForceSwitch()
				deadline := time.Now().Add(10 * time.Second)
				for e.ActiveEngine().Type() != to && time.Now().Before(deadline) {
					time.Sleep(20 * time.Millisecond)
				}
				if a := e.ActiveEngine().Type(); a != to {
					t.Fatalf("PREMISE: no switch to %v (active %v)", to, a)
				}
				time.Sleep(300 * time.Millisecond) // the listener hand-over settles
				for range 4 {
					check(dial(), "accepted after the switch to "+to.String())
				}
				check(pre, "opened before the switches, now on "+to.String())
			}
		})
	}
}
