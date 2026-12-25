package sse

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// The middleware calls Detach, so it calls done on every path (celeris#1787):
// also when OnDisconnect panics during the teardown, on the engines where the
// stream runs on the handler's goroutine and the panic is recovered. Without
// done the request's Context is never released.
func TestDoneCalledWhenOnDisconnectPanics1787(t *testing.T) {
	released := make(chan struct{}, 1)
	s := celeris.New(celeris.Config{Engine: celeris.Std, Addr: "127.0.0.1:0", Logger: slog.New(slog.DiscardHandler)})
	s.GET("/sse", func(c *celeris.Context) error {
		c.OnRelease(func() { released <- struct{}{} })
		return c.Next()
	}, New(Config{
		Handler:      func(*Client) {},
		OnDisconnect: func(*celeris.Context, *Client) { panic("in OnDisconnect") },
	}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- s.StartWithListenerAndContext(ctx, ln) }()
	defer func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("the server: %v", err)
		}
	}()

	resp, err := http.Get("http://" + ln.Addr().String() + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the Context was not released: done was not called")
	}
}
