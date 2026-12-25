//go:build linux

package idempotency_test

import (
	"bufio"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/idempotency"
	"github.com/goceleris/celeris/middleware/websocket"
)

type outcome struct {
	status int
	header http.Header // but Date
	body   string
	err    error
}

// outcomeSend sends one request on a connection of its own and reads the
// answer as it arrives, a 101 or a hijacking handler's bytes included.
func outcomeSend(addr, method, path, key, body string, upgrade bool) outcome {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return outcome{err: err}
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	req := method + " " + path + " HTTP/1.1\r\nHost: h\r\nX-Tag: tag-" + body + "\r\n"
	if key != "" {
		req += "Idempotency-Key: " + key + "\r\n"
	}
	if method == "POST" {
		req += "Content-Length: " + strconv.Itoa(len(body)) + "\r\n"
	}
	if upgrade {
		req += "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"+body); err != nil {
		return outcome{err: err}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return outcome{err: err}
	}
	got := outcome{status: resp.StatusCode, header: maps.Clone(resp.Header)}
	got.header.Del("Date")
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		got.body, got.err = string(b), err
	}
	return got
}

func sameHeader(a, b http.Header) bool { return maps.EqualFunc(a, b, slices.Equal[[]string]) }

// TestIdempotencyOutcomes is the closed list of what a first request's chain
// can leave behind, one row each. The retry with its key is one of: the first
// answer again (replay), OnConflict (409), or a second run of the handler.
func TestIdempotencyOutcomes(t *testing.T) {
	const (
		replay   = "replay"
		conflict = "conflict"
		again    = "run again"
	)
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
	// held answers with headers and a body that are views of the request.
	held := func(c *celeris.Context) error {
		c.SetHeader("x-echo", c.Header("x-tag"))
		c.AddHeader("set-cookie", "a=1")
		c.AddHeader("set-cookie", "b=2")
		return c.Blob(201, "application/x-t", c.Body())
	}
	flushed := func(c *celeris.Context) error {
		_ = held(c)
		return c.FlushResponse()
	}
	rows := []struct {
		name            string
		h               celeris.HandlerFunc
		status          int
		body            string
		retry           string
		hijack, upgrade bool
		pre             bool
	}{
		{name: "buffered", h: held, status: 201, body: "first", retry: replay},
		{name: "buffered-error", h: func(c *celeris.Context) error {
			_ = c.String(202, "partly")
			return celeris.NewHTTPError(404, "gone")
		}, status: 202, body: "partly", retry: again},
		{name: "flushed", h: flushed, status: 201, body: "first", retry: replay},
		{name: "flushed-nocontent", h: func(c *celeris.Context) error {
			c.SetHeader("x-echo", c.Header("x-tag"))
			_ = c.NoContent(204)
			return c.FlushResponse()
		}, status: 204, retry: replay},
		{name: "flushed-status-0", h: func(c *celeris.Context) error {
			_ = c.String(0, "zero")
			return c.FlushResponse()
		}, status: 500, body: "zero", retry: replay},
		{name: "flushed-error", h: func(c *celeris.Context) error {
			_ = flushed(c)
			return errors.New("after the answer")
		}, status: 201, body: "first", retry: again},
		{name: "flushed-body-replaced", h: func(c *celeris.Context) error {
			_ = flushed(c)
			c.SetResponseBody([]byte("never sent"))
			return nil
		}, status: 201, body: "first", retry: conflict},
		{name: "flushed-discarded", h: func(c *celeris.Context) error {
			_ = flushed(c)
			c.DiscardBufferedResponse()
			return nil
		}, status: 201, body: "first", retry: conflict},
		{name: "flushed-over-limit", h: func(c *celeris.Context) error {
			_ = c.Blob(200, "text/plain", []byte(strings.Repeat("b", 65)))
			return c.FlushResponse()
		}, status: 200, body: strings.Repeat("b", 65), retry: again},
		{name: "direct", h: func(c *celeris.Context) error {
			c.DiscardBufferedResponse()
			return c.String(202, "direct")
		}, status: 202, body: "direct", retry: conflict},
		{name: "nothing", h: func(*celeris.Context) error { return nil }, status: 200, retry: replay},
		{name: "error", h: func(*celeris.Context) error { return celeris.NewHTTPError(404, "gone") }, status: 404, body: "gone", retry: again},
		{name: "panic", h: func(*celeris.Context) error { panic("boom") }, status: 500, body: "Internal Server Error", retry: again},
		{name: "hijacked", h: hijack, status: 202, body: "raw", retry: conflict, hijack: true},
		{name: "buffered-hijacked", h: func(c *celeris.Context) error {
			_ = c.String(201, "never sent")
			return hijack(c)
		}, status: 202, body: "raw", retry: conflict, hijack: true},
		{name: "hijacked-error", h: func(c *celeris.Context) error {
			_ = hijack(c)
			return errors.New("after the takeover")
		}, status: 202, body: "raw", retry: conflict, hijack: true},
		{name: "hijacked-panic", h: func(c *celeris.Context) error {
			_ = hijack(c)
			panic("after the takeover")
		}, status: 202, body: "raw", retry: conflict, hijack: true},
		{name: "upgraded", h: ws, status: 101, retry: conflict, upgrade: true},
		{name: "buffered-upgraded", h: func(c *celeris.Context) error {
			_ = c.String(201, "never sent")
			return ws(c)
		}, status: 101, retry: conflict, upgrade: true},
		{name: "over-limit", h: func(c *celeris.Context) error { return c.Blob(200, "text/plain", []byte(strings.Repeat("b", 65))) }, status: 200, body: strings.Repeat("b", 65), retry: again},
		{name: "pre", h: func(c *celeris.Context) error { return c.String(201, "paid") }, status: 201, body: "paid", retry: conflict, pre: true},
	}
	for _, row := range rows {
		for _, a := range mw719Arms(t) {
			if row.hijack && strings.HasPrefix(a.name, "io_uring") {
				continue
			}
			t.Run(row.name+"/"+a.name, func(t *testing.T) {
				var runs atomic.Int32
				method := "POST"
				if row.upgrade {
					method = "GET"
				}
				// A response can arrive before its request's chain has
				// returned: the retry is sent only after the first one has.
				returned := make(chan struct{}, 8)
				finished := func(c *celeris.Context) error {
					defer func() { returned <- struct{}{} }()
					return c.Next()
				}
				addr, stop := mw719Start(t, func() *celeris.Server {
					srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
					mw := idempotency.New(idempotency.Config{Methods: []string{"GET", "POST"}, MaxBodyBytes: 64})
					if row.pre {
						srv.Pre(finished, mw)
					} else {
						srv.Use(finished, mw)
					}
					srv.Handle(method, "/x", func(c *celeris.Context) error { runs.Add(1); return row.h(c) })
					srv.POST("/other", held)
					return srv
				})
				defer stop()

				body := ""
				if method == "POST" {
					body = "first"
				}
				first := outcomeSend(addr, method, "/x", "key-1", body, row.upgrade)
				select {
				case <-returned:
				case <-time.After(10 * time.Second):
					t.Fatal("the first request's chain never returned")
				}
				if first.err != nil || first.status != row.status || first.body != row.body {
					t.Errorf("first request: %d %q err=%v, want %d %q", first.status, first.body, first.err, row.status, row.body)
				}
				// Another request, so that a buffer the first one used is
				// used again before the retry.
				if other := outcomeSend(addr, "POST", "/other", "key-2", "zzzzz", false); other.err != nil || other.body != "zzzzz" {
					t.Fatalf("other request: %d %q err=%v", other.status, other.body, other.err)
				}
				retry := outcomeSend(addr, method, "/x", "key-1", body, row.upgrade)
				if retry.err != nil {
					t.Fatalf("retry: %v", retry.err)
				}
				wantRuns := int32(1)
				switch row.retry {
				case replay:
					if retry.status != row.status || retry.body != row.body {
						t.Errorf("retry: %d %q, want the first answer, %d %q", retry.status, retry.body, row.status, row.body)
					}
					// An empty 200 nothing wrote carries different fields by
					// engine (celeris#1788).
					if row.name != "nothing" && !sameHeader(retry.header, first.header) {
						t.Errorf("retry headers %q, the first request's %q", retry.header, first.header)
					}
				case conflict:
					if retry.status != 409 || retry.body != "" {
						t.Errorf("retry: %d %q, want 409", retry.status, retry.body)
					}
				case again:
					wantRuns = 2
					if retry.status != row.status || retry.body != row.body {
						t.Errorf("retry: %d %q, want %d %q from a second run", retry.status, retry.body, row.status, row.body)
					}
				}
				if got := runs.Load(); got != wantRuns {
					t.Errorf("the handler ran %d times, want %d (%s)", got, wantRuns, row.retry)
				}
			})
		}
	}
}
