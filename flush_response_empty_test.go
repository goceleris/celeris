package celeris

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

var errKept = errors.New("kept")

// TestOnErrorAnswerAfterAFlushWithNothingBuffered pins the answer of a custom
// OnError handler behind a middleware that buffers, finds nothing to send and
// flushes (cache, etag, idempotency, singleflight): it reaches the wire.
func TestOnErrorAnswerAfterAFlushWithNothingBuffered(t *testing.T) {
	buffering := func(c *Context) error {
		c.BufferResponse()
		err := c.Next()
		if ferr := c.FlushResponse(); ferr != nil && err == nil {
			return ferr
		}
		return err
	}
	s := New(Config{Engine: Std})
	s.OnError(func(c *Context, err error) {
		if errors.Is(err, errKept) {
			if got := string(c.ResponseBody()); got != "problem" {
				t.Errorf("/kept: ResponseBody %q in OnError, want %q", got, "problem")
			}
			_ = c.FlushResponse()
			return
		}
		_ = c.String(418, "custom: %s", err.Error())
	})
	s.GET("/one", func(*Context) error { return errors.New("broke") }).Use(buffering)
	s.GET("/two", func(*Context) error { return errors.New("broke") }).Use(buffering, buffering)
	// A response the handler buffered and nothing flushed stays for the
	// OnError handler to send or read.
	s.GET("/kept", func(c *Context) error {
		if err := c.String(409, "problem"); err != nil {
			return err
		}
		return errKept
	}).Use(func(c *Context) error {
		c.BufferResponse()
		return c.Next()
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })

	client := &http.Client{Timeout: 5 * time.Second}
	for path, want := range map[string]struct {
		status int
		body   string
	}{"/one": {418, "custom: broke"}, "/two": {418, "custom: broke"}, "/kept": {409, "problem"}} {
		resp, err := client.Get("http://" + ln.Addr().String() + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != want.status || string(body) != want.body {
			t.Errorf("%s: status %d body %q err %v, want %d %q", path, resp.StatusCode, body, err, want.status, want.body)
		}
	}
}
