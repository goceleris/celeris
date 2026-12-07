//go:build linux

package celeris_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// shutdownTimeoutCell is one engine and route kind of the ShutdownTimeout
// tests.
type shutdownTimeoutCell struct {
	name  string
	eng   celeris.EngineType
	async bool
}

var shutdownTimeoutCells = []shutdownTimeoutCell{
	{"std", celeris.Std, false},
	{"std-async", celeris.Std, true},
	{"epoll", celeris.Epoll, false},
	{"epoll-async", celeris.Epoll, true},
	{"io_uring", celeris.IOUring, false},
	{"io_uring-async", celeris.IOUring, true},
	{"adaptive", celeris.Adaptive, false},
	{"adaptive-async", celeris.Adaptive, true},
}

// TestShutdownTimeoutReturnsAtDeadlineRepro measures when StartWithContext
// returns after its context is cancelled while a handler sleeps 6 s and
// Config.ShutdownTimeout is 500 ms.
func TestShutdownTimeoutReturnsAtDeadlineRepro(t *testing.T) {
	for _, cell := range shutdownTimeoutCells {
		t.Run(cell.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			_ = ln.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := celeris.New(celeris.Config{Engine: cell.eng, Addr: addr, ShutdownTimeout: 500 * time.Millisecond})
			s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
			entered := make(chan struct{})
			var finished atomic.Bool
			h := s.GET("/hang", func(c *celeris.Context) error {
				close(entered)
				time.Sleep(6 * time.Second)
				finished.Store(true)
				return c.String(200, "late")
			})
			if cell.async {
				h.Async()
			}
			done := make(chan error, 1)
			go func() { done <- s.StartWithContext(ctx) }()
			if err := waitDrainOrderReady(addr, done); err != nil {
				t.Fatalf("start: %v", err)
			}
			go func() {
				c := &http.Client{Timeout: 20 * time.Second}
				if resp, err := c.Get("http://" + addr + "/hang"); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("handler never entered")
			}
			begin := time.Now()
			cancel()
			<-done
			took := time.Since(begin)
			t.Logf("%s: StartWithContext returned after %v (handler finished: %v)", cell.name, took.Round(10*time.Millisecond), finished.Load())
			if took > 2*time.Second {
				t.Errorf("%s: returned after %v, ShutdownTimeout is 500ms", cell.name, took)
			}
		})
	}
}
