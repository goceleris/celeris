package recovery_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/recovery"
)

func startAfterNextServer(t *testing.T, setup func(s *celeris.Server)) string {
	t.Helper()
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	setup(s)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop within 10s")
		}
	})
	return "http://" + ln.Addr().String()
}

// TestRecoveryPanicAfterResponseLeft: a handler that writes its response at
// once and then panics has already answered: the client keeps that response,
// complete and not followed by a second one, the panic is reported to the
// error path as ErrPanicResponseCommitted, and the server goes on serving. A
// handler that panics before writing is answered with a 500.
func TestRecoveryPanicAfterResponseLeft(t *testing.T) {
	var committed atomic.Int32
	base := startAfterNextServer(t, func(s *celeris.Server) {
		// An outer layer that sees what recovery returns.
		s.Use(func(c *celeris.Context) error {
			err := c.Next()
			if errors.Is(err, recovery.ErrPanicResponseCommitted) {
				committed.Add(1)
				return nil
			}
			return err
		})
		s.Use(recovery.New(recovery.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}))
		s.GET("/after", func(c *celeris.Context) error {
			if err := c.String(200, "ok"); err != nil {
				return err
			}
			panic("after the response")
		})
		s.GET("/before", func(c *celeris.Context) error { panic("before the response") })
		s.GET("/fine", func(c *celeris.Context) error { return c.String(200, "fine") })
	})
	get := func(path string) (int, string) {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b)
	}
	if code, body := get("/after"); code != 200 || body != "ok" {
		t.Errorf("panic after the response left: client got %d %q, want 200 \"ok\"", code, body)
	}
	// The client has the response before the outer layer sees what recovery
	// returned: wait for it, with a deadline.
	for deadline := time.Now().Add(5 * time.Second); committed.Load() < 1 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if n := committed.Load(); n != 1 {
		t.Errorf("ErrPanicResponseCommitted reached the outer layer %d times, want 1", n)
	}
	if code, _ := get("/before"); code != 500 {
		t.Errorf("panic before any response: status %d, want 500", code)
	}
	if code, body := get("/fine"); code != 200 || body != "fine" {
		t.Errorf("after the panics: %d %q", code, body)
	}
}
