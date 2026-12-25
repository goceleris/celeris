//go:build linux

package celeris

import (
	"context"
	"io"
	"net"
	"net/http"
	"runtime"
	"testing"
	"time"
)

// TestStatusOutsideThreeDigits pins that no engine puts a status outside 100 to
// 999 on the wire: it goes out as 500, framed, and the connection serves the
// next request.
func TestStatusOutsideThreeDigits(t *testing.T) {
	handlers := []struct {
		name string
		h    HandlerFunc
		body string
	}{
		{"nocontent-0", func(c *Context) error { return c.NoContent(0) }, ""},
		{"nocontent-1000", func(c *Context) error { return c.NoContent(1000) }, ""},
		{"string-0", func(c *Context) error { return c.String(0, "body") }, "body"},
		{"stream-0", func(c *Context) error {
			sw := c.StreamWriter()
			if sw == nil {
				return c.String(200, "no stream writer")
			}
			if err := sw.WriteHeader(0, nil); err != nil {
				return err
			}
			if _, err := sw.Write([]byte("body")); err != nil {
				return err
			}
			return sw.Close()
		}, "body"},
	}
	for _, engine := range []struct {
		name string
		e    EngineType
	}{{"epoll", Epoll}, {"io_uring", IOUring}, {"adaptive", Adaptive}, {"std", Std}} {
		for _, proto := range []string{"h1", "h2c"} {
			t.Run(engine.name+"/"+proto, func(t *testing.T) {
				s := New(Config{Engine: engine.e})
				for _, h := range handlers {
					s.GET("/"+h.name, h.h).Async()
				}
				s.GET("/next", func(c *Context) error { return c.String(200, "next") })
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				addr := ln.Addr().String()
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
				defer func() { cancel(); <-done }()
				for deadline := time.Now().Add(10 * time.Second); s.Addr() == nil && time.Now().Before(deadline); {
					runtime.Gosched()
					time.Sleep(time.Millisecond)
				}
				time.Sleep(50 * time.Millisecond)

				protocols := new(http.Protocols)
				if proto == "h2c" {
					protocols.SetUnencryptedHTTP2(true)
				} else {
					protocols.SetHTTP1(true)
				}
				tr := &http.Transport{Protocols: protocols, MaxConnsPerHost: 1}
				defer tr.CloseIdleConnections()
				client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
				get := func(path string) (int, string, error) {
					resp, err := client.Get("http://" + addr + path)
					if err != nil {
						return 0, "", err
					}
					defer func() { _ = resp.Body.Close() }()
					b, err := io.ReadAll(resp.Body)
					return resp.StatusCode, string(b), err
				}
				for _, h := range handlers {
					status, body, err := get("/" + h.name)
					if err != nil || status != 500 || body != h.body {
						t.Errorf("%s: status %d body %q err %v, want 500 %q", h.name, status, body, err, h.body)
					}
					if status, body, err := get("/next"); err != nil || status != 200 || body != "next" {
						t.Errorf("after %s: status %d body %q err %v, want 200 next", h.name, status, body, err)
					}
				}
			})
		}
	}
}
