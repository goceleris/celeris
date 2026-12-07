//go:build linux

package adaptive

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/resource"
)

// connLimiterOf reads the limiter a sub-engine was built with.
func connLimiterOf(t *testing.T, e engine.Engine) *limit.Limiter {
	t.Helper()
	p, ok := e.(interface{ ConnLimiter() *limit.Limiter })
	if !ok {
		t.Fatalf("%T has no ConnLimiter", e)
	}
	return p.ConnLimiter()
}

type mcClient struct {
	net.Conn
	br *bufio.Reader
}

func (c *mcClient) send() { _, _ = io.WriteString(c, "GET /ping HTTP/1.1\r\nHost: x\r\n\r\n") }

func (c *mcClient) answered(d time.Duration) (bool, error) {
	_ = c.SetReadDeadline(time.Now().Add(d))
	if _, err := c.br.Peek(1); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return false, nil
		}
		return false, err
	}
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return true, nil
}

// TestMaxConnsAcrossAForcedSwitch: one limiter serves both sub-engines, so a
// switch neither resets nor doubles the count. With a limit of 3, two
// connections open (served, then moved to the other engine by the switch), a
// third served by the new engine and a fourth that waits, the count is 3 and
// the fourth is served when one closes; when everything has closed the count is
// 0: a connection that crosses keeps its slot, and releases it once. A switch
// at the limit is deferred. Both directions.
func TestMaxConnsAcrossAForcedSwitch(t *testing.T) {
	for _, start := range []struct {
		env      string
		from, to engine.EngineType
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
				Addr:               addr,
				Engine:             engine.Adaptive,
				Protocol:           engine.HTTP1,
				DisableDeferAccept: true,
				Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
				Resources:          resource.Resources{Workers: 2, MaxConns: 3},
			}, respHandler{}, nil)
			if err != nil {
				t.Fatalf("adaptive.New: %v", err)
			}
			lim := e.ConnLimiter()
			if lim == nil || lim.Max() != 3 {
				t.Fatalf("limiter = %v, want one of 3", lim)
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
			if a := e.ActiveEngine().Type(); a != start.from {
				skipOrFailUpswitch662(t, "started on %v, not %v: io_uring is unavailable here", a, start.from)
			}
			if connLimiterOf(t, e.ActiveEngine()) != lim {
				t.Fatal("the starting sub-engine has its own limiter")
			}

			dial := func() *mcClient {
				c, err := net.DialTimeout("tcp", addr, 3*time.Second)
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				t.Cleanup(func() { _ = c.Close() })
				return &mcClient{Conn: c, br: bufio.NewReader(c)}
			}
			var open []*mcClient
			for range 2 {
				c := dial()
				c.send()
				if ok, err := c.answered(10 * time.Second); !ok {
					t.Fatalf("a connection below the limit was not served: %v", err)
				}
				open = append(open, c)
			}

			e.ForceSwitch()
			deadline := time.Now().Add(10 * time.Second)
			for e.ActiveEngine().Type() != start.to && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if a := e.ActiveEngine().Type(); a != start.to {
				skipOrFailUpswitch662(t, "no switch to %v (active %v): io_uring is unavailable here", start.to, a)
			}
			if connLimiterOf(t, e.ActiveEngine()) != lim {
				t.Fatal("the standby, now active, has a limiter of its own: a switch resets the count")
			}
			time.Sleep(500 * time.Millisecond) // the listener hand-over and the transplants settle
			if n := lim.Count(); n != 2 {
				t.Fatalf("limiter count after the switch = %d, want 2: the connections that crossed keep their slots", n)
			}

			// The third slot is the new engine's, and the fourth connection
			// waits there: a limit that the switch doubled would serve it.
			third := dial()
			third.send()
			if ok, err := third.answered(10 * time.Second); !ok {
				t.Fatalf("the third connection was not served after the switch: %v", err)
			}
			open = append(open, third)
			fourth := dial()
			fourth.send()
			if ok, err := fourth.answered(500 * time.Millisecond); ok || err != nil {
				t.Fatalf("after the switch a fourth connection at a limit of 3: served=%v err=%v", ok, err)
			}
			// At the limit a switch is deferred: the waiting connection would be
			// reset by the pause of the engine it leaves.
			e.ForceSwitch()
			time.Sleep(300 * time.Millisecond)
			if a := e.ActiveEngine().Type(); a != start.to {
				t.Fatalf("a switch at the limit went ahead (active %v)", a)
			}
			if ok, err := fourth.answered(300 * time.Millisecond); ok || err != nil {
				t.Fatalf("the waiting connection after the deferred switch: served=%v err=%v", ok, err)
			}
			// The open connections are served on whichever engine holds them.
			for i, c := range open {
				c.send()
				if ok, err := c.answered(10 * time.Second); !ok {
					t.Fatalf("open connection %d after the switch: %v", i, err)
				}
			}
			_ = open[0].Close()
			if ok, err := fourth.answered(10 * time.Second); !ok {
				t.Fatalf("the fourth connection was not served after a close: %v", err)
			}
			for _, c := range open[1:] {
				_ = c.Close()
			}
			_ = fourth.Close()
			for dl := time.Now().Add(10 * time.Second); lim.Count() != 0 && time.Now().Before(dl); {
				time.Sleep(20 * time.Millisecond)
			}
			if n := lim.Count(); n != 0 {
				t.Fatalf("limiter count %d after every connection closed: a connection that crossed was released other than once", n)
			}
		})
	}
}

// TestMaxConnsUnsetBuildsNoLimiter: the trap. resource.Resources.Resolve()
// returns 65536 for MaxConns when the user set none, and an engine that read it
// would limit every server. With no MaxConns set there is no limiter on the
// adaptive engine, and with one set both sub-engines hold the same one.
func TestMaxConnsUnsetBuildsNoLimiter(t *testing.T) {
	if got := (resource.Resources{}).Resolve().MaxConns; got != 65536 {
		t.Fatalf("PREMISE: Resolve().MaxConns = %d for an unset MaxConns; the trap this test guards moved", got)
	}
	cfg := func(n int) resource.Config {
		return resource.Config{
			Addr:      "127.0.0.1:0",
			Engine:    engine.Adaptive,
			Protocol:  engine.HTTP1,
			Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
			Resources: resource.Resources{Workers: 2, MaxConns: n},
		}
	}
	e, err := New(cfg(0), respHandler{}, nil)
	if err != nil {
		t.Fatalf("adaptive.New: %v", err)
	}
	if l := e.ConnLimiter(); l != nil {
		t.Fatalf("an unset MaxConns built a limiter of %d", l.Max())
	}
	if l := connLimiterOf(t, e.ActiveEngine()); l != nil {
		t.Fatalf("the starting sub-engine of an unset MaxConns has a limiter of %d", l.Max())
	}
	e2, err := New(cfg(9), respHandler{}, nil)
	if err != nil {
		t.Fatalf("adaptive.New: %v", err)
	}
	if l := e2.ConnLimiter(); l == nil || l.Max() != 9 {
		t.Fatalf("MaxConns 9: limiter = %v", l)
	}
	if connLimiterOf(t, e2.ActiveEngine()) != e2.ConnLimiter() {
		t.Fatal("the starting sub-engine does not share the engine's limiter")
	}
}
