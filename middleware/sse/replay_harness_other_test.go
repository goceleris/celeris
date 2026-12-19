//go:build !linux

package sse_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// replayCell is one engine and transport of the replay matrix; off Linux only
// the std engine exists.
type replayCell struct {
	name   string
	engine celeris.EngineType
	async  bool
	h2c    bool
}

func replayCells(t *testing.T) []replayCell {
	t.Helper()
	return []replayCell{
		{"std/h1", celeris.Std, true, false},
		{"std/h2c", celeris.Std, true, true},
	}
}

func startReplayServer(t *testing.T, c replayCell, h celeris.HandlerFunc) (string, func()) {
	t.Helper()
	s := celeris.New(celeris.Config{Engine: c.engine, AsyncHandlers: c.async, ShutdownTimeout: 2 * time.Second})
	r := s.GET("/events", h)
	if c.h2c {
		r.Async()
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	deadline := time.Now().Add(10 * time.Second)
	var addr string
	for addr == "" {
		select {
		case err := <-done:
			t.Fatalf("server start: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("server not ready within 10 s")
		}
		if a := s.Addr(); a != nil {
			if conn, err := net.DialTimeout("tcp", a.String(), 100*time.Millisecond); err == nil {
				_ = conn.Close()
				addr = a.String()
			}
		}
		if addr == "" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	return addr, func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Log("server goroutine did not exit within 10 s")
		}
	}
}
