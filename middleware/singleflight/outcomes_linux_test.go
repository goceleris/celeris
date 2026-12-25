//go:build linux

package singleflight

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
	"github.com/goceleris/celeris/middleware/websocket"
)

// outcomeAnswer sends one GET on a connection of its own and reads the answer
// as it arrives, a 101 or the bytes a hijacking handler wrote included.
func outcomeAnswer(addr string, upgrade bool) sfAnswer {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return sfAnswer{err: err}
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	req := "GET /x HTTP/1.1\r\nHost: sf\r\n"
	if upgrade {
		req += "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"); err != nil {
		return sfAnswer{err: err}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return sfAnswer{err: err}
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return sfAnswer{status: resp.StatusCode}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return sfAnswer{status: resp.StatusCode, body: string(b), err: err}
}

// hijackAndAnswer answers on the hijacked connection.
func hijackAndAnswer(c *celeris.Context) error {
	conn, err := c.Hijack()
	if err != nil {
		return err
	}
	_, _ = io.WriteString(conn, "HTTP/1.1 202 Accepted\r\nContent-Length: 3\r\nConnection: close\r\n\r\nraw")
	return conn.Close()
}

// TestSingleflightOutcomes is the closed list of what a leader's chain can
// leave behind, one row each: a waiter answers what the leader's client got,
// by copying it (runs 1) or by running its own chain (runs 2).
func TestSingleflightOutcomes(t *testing.T) {
	ws := websocket.New(websocket.Config{Handler: func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}})
	big := strings.Repeat("b", 1<<20+1)
	rows := []struct {
		name   string
		h      celeris.HandlerFunc
		status int
		body   string
		runs   int32
		// What a waiter that ran its own chain got, where that differs: its
		// run is not buffered, so what the handler writes first is sent.
		ownStatus int
		ownBody   string
		// raw rows are HTTP/1.1 only; hijack is not offered by io_uring.
		raw, hijack, upgrade, pre bool
	}{
		{name: "buffered", h: func(c *celeris.Context) error { return c.String(201, "made") }, status: 201, body: "made", runs: 1},
		{name: "buffered-error", h: func(c *celeris.Context) error {
			_ = c.String(202, "partly")
			return celeris.NewHTTPError(404, "gone")
		}, status: 202, body: "partly", runs: 1},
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
		{name: "error", h: func(*celeris.Context) error { return celeris.NewHTTPError(404, "gone") }, status: 404, body: "gone", runs: 1},
		{name: "panic", h: func(*celeris.Context) error { panic("boom") }, status: 500, body: "Internal Server Error", runs: 1},
		{name: "hijacked", h: hijackAndAnswer, status: 202, body: "raw", runs: 2, raw: true, hijack: true},
		{name: "buffered-hijacked", h: func(c *celeris.Context) error {
			_ = c.String(201, "never sent")
			return hijackAndAnswer(c)
		}, status: 202, body: "raw", runs: 2, ownStatus: 201, ownBody: "never sent", raw: true, hijack: true},
		{name: "upgraded", h: ws, status: 101, runs: 2, raw: true, upgrade: true},
		{name: "buffered-upgraded", h: func(c *celeris.Context) error {
			_ = c.String(201, "never sent")
			return ws(c)
		}, status: 101, runs: 2, ownStatus: 201, ownBody: "never sent", raw: true, upgrade: true},
		{name: "over-limit", h: func(c *celeris.Context) error { return c.Blob(200, "text/plain", []byte(big)) }, status: 200, body: big, runs: 1},
		{name: "pre", h: func(c *celeris.Context) error { return c.String(201, "handled") }, status: 201, body: "handled", runs: 2, pre: true},
	}
	for _, row := range rows {
		for _, a := range sfArms(t) {
			for _, proto := range []string{"h1", "h2c"} {
				if row.raw && proto != "h1" || row.hijack && strings.HasPrefix(a.name, "io_uring") {
					continue
				}
				t.Run(row.name+"/"+a.name+"/"+proto, func(t *testing.T) {
					joined := make(chan struct{}, 1)
					prev := testHookWaiterJoined
					testHookWaiterJoined = func() { joined <- struct{}{} }
					t.Cleanup(func() { testHookWaiterJoined = prev })
					leaderIn := make(chan struct{}, 1)
					gate, release := sfGate()
					var runs, held atomic.Int32
					hold := func() {
						if held.Add(1) == 1 {
							leaderIn <- struct{}{}
							<-gate
						}
					}

					addr, stop := sfStartServer(t, func() *celeris.Server {
						srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
						if row.pre {
							srv.Pre(New(), func(*celeris.Context) error { hold(); return nil })
						}
						route := srv.GET("/x", func(c *celeris.Context) error {
							runs.Add(1)
							if !row.pre {
								hold()
							}
							return row.h(c)
						}).Async()
						if !row.pre {
							route.Use(New())
						}
						return srv
					})
					defer stop()
					defer release()

					var leader, waiter func() sfAnswer
					if row.raw || proto == "h1" {
						leader = func() sfAnswer { return outcomeAnswer(addr, row.upgrade) }
						waiter = leader
					} else {
						l, w := sfClient(t, addr, proto), sfClient(t, addr, proto)
						leader = func() sfAnswer { return l("/x") }
						waiter = func() sfAnswer { return w("/x") }
					}
					lead := make(chan sfAnswer, 1)
					wait := make(chan sfAnswer, 1)
					go func() { lead <- leader() }()
					sfReceive(t, leaderIn, "the leader never ran")
					go func() { wait <- waiter() }()
					sfReceive(t, joined, "the waiter never joined")
					release()

					answered := func(who string, ch chan sfAnswer, status int, body string) {
						got := sfReceive(t, ch, "no answer for the "+who)
						if got.err != nil || got.status != status || got.body != body {
							t.Errorf("%s: %d %.40q (%d bytes) err=%v, want %d %.40q", who, got.status, got.body, len(got.body), got.err, status, body)
						}
					}
					answered("leader", lead, row.status, row.body)
					if row.ownStatus != 0 {
						answered("waiter", wait, row.ownStatus, row.ownBody)
					} else {
						answered("waiter", wait, row.status, row.body)
					}
					if got := runs.Load(); got != row.runs {
						t.Errorf("the handler ran %d times for the two requests, want %d", got, row.runs)
					}
				})
			}
		}
	}
}
