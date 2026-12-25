//go:build linux

package cache_test

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/cache"
	"github.com/goceleris/celeris/middleware/websocket"
)

type outcome struct {
	status int
	body   string
	err    error
}

// outcomeGet sends one GET on a connection of its own and reads the answer as
// it arrives, a 101 or a hijacking handler's bytes included.
func outcomeGet(addr string, upgrade bool) outcome {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return outcome{err: err}
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	req := "GET /x HTTP/1.1\r\nHost: h\r\n"
	if upgrade {
		req += "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"); err != nil {
		return outcome{err: err}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return outcome{err: err}
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return outcome{status: resp.StatusCode}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return outcome{resp.StatusCode, string(b), err}
}

// TestCacheOutcomes is the closed list of what a miss's chain can leave
// behind, one row each, with a StatusFilter that admits everything: the second
// request is a hit (the handler ran once) or a second run, and it is answered
// as the first was.
func TestCacheOutcomes(t *testing.T) {
	ws := websocket.New(websocket.Config{Handler: func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}})
	hijack := func(c *celeris.Context) error {
		conn, err := c.Hijack()
		if err != nil {
			return err
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 202 Accepted\r\nContent-Length: 3\r\nConnection: close\r\n\r\nraw")
		return conn.Close()
	}
	rows := []struct {
		name            string
		h               celeris.HandlerFunc
		status          int
		body            string
		runs            int32
		hijack, upgrade bool
		pre             bool
	}{
		{name: "buffered", h: func(c *celeris.Context) error { return c.String(201, "made") }, status: 201, body: "made", runs: 1},
		{name: "buffered-error", h: func(c *celeris.Context) error {
			_ = c.String(202, "partly")
			return celeris.NewHTTPError(404, "gone")
		}, status: 202, body: "partly", runs: 2},
		{name: "flushed", h: func(c *celeris.Context) error {
			_ = c.String(201, "made")
			return c.FlushResponse()
		}, status: 201, body: "made", runs: 2},
		{name: "flushed-error", h: func(c *celeris.Context) error {
			_ = c.String(201, "made")
			_ = c.FlushResponse()
			return errors.New("after the answer")
		}, status: 201, body: "made", runs: 2},
		{name: "direct", h: func(c *celeris.Context) error {
			c.DiscardBufferedResponse()
			return c.String(202, "direct")
		}, status: 202, body: "direct", runs: 2},
		{name: "nothing", h: func(*celeris.Context) error { return nil }, status: 200, runs: 1},
		{name: "error", h: func(*celeris.Context) error { return celeris.NewHTTPError(404, "gone") }, status: 404, body: "gone", runs: 2},
		{name: "panic", h: func(*celeris.Context) error { panic("boom") }, status: 500, body: "Internal Server Error", runs: 2},
		{name: "hijacked", h: hijack, status: 202, body: "raw", runs: 2, hijack: true},
		{name: "buffered-hijacked", h: func(c *celeris.Context) error {
			_ = c.String(201, "never sent")
			return hijack(c)
		}, status: 202, body: "raw", runs: 2, hijack: true},
		{name: "upgraded", h: ws, status: 101, runs: 2, upgrade: true},
		{name: "buffered-upgraded", h: func(c *celeris.Context) error {
			_ = c.String(201, "never sent")
			return ws(c)
		}, status: 101, runs: 2, upgrade: true},
		{name: "over-limit", h: func(c *celeris.Context) error { return c.Blob(200, "text/plain", []byte(strings.Repeat("b", 65))) }, status: 200, body: strings.Repeat("b", 65), runs: 2},
		{name: "pre", h: func(c *celeris.Context) error { return c.String(201, "made") }, status: 201, body: "made", runs: 2, pre: true},
	}
	for _, row := range rows {
		for _, a := range mw719Arms(t) {
			if row.hijack && strings.HasPrefix(a.name, "io_uring") {
				continue
			}
			t.Run(row.name+"/"+a.name, func(t *testing.T) {
				var runs atomic.Int32
				// A response can arrive before its request's chain has
				// returned: the next request is sent only after it has, or it
				// joins the first one as a waiter (celeris#1851).
				returned := make(chan struct{}, 2)
				finished := func(c *celeris.Context) error {
					defer func() { returned <- struct{}{} }()
					return c.Next()
				}
				addr, stop := mw719Start(t, func() *celeris.Server {
					srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
					mw := cache.New(cache.Config{StatusFilter: storeAll, MaxBodyBytes: 64})
					if row.pre {
						srv.Pre(finished, mw)
					} else {
						srv.Use(finished, mw)
					}
					srv.GET("/x", func(c *celeris.Context) error { runs.Add(1); return row.h(c) })
					return srv
				})
				defer stop()
				for i := range 2 {
					got := outcomeGet(addr, row.upgrade)
					select {
					case <-returned:
					case <-time.After(10 * time.Second):
						t.Fatalf("request %d's chain never returned", i+1)
					}
					if got.err != nil || got.status != row.status || got.body != row.body {
						t.Errorf("request %d: %d %q err=%v, want %d %q", i+1, got.status, got.body, got.err, row.status, row.body)
					}
				}
				if got := runs.Load(); got != row.runs {
					t.Errorf("the handler ran %d times for the two requests, want %d", got, row.runs)
				}
			})
		}
	}
}
