//go:build linux

package iouring_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/engine/iouring"
	"github.com/goceleris/celeris/middleware/sse"
	"github.com/goceleris/celeris/middleware/websocket"
)

// countWSYields counts the yields the workers make until the test ends.
func countWSYields(t *testing.T) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	iouring.SetTestHookWSYield(func() { n.Add(1) })
	t.Cleanup(func() { iouring.SetTestHookWSYield(nil) })
	return &n
}

// startWSYieldServer boots an io_uring server with a plain route, a WebSocket
// echo route (/ws) and an SSE route, and returns its address. async is
// Config.AsyncHandlers, and with it the server also has the same echo route
// marked async (/ws-async): a route marked async turns the server's async mode
// on whatever the config says, so the server without it is the one in the
// default sync mode, where nothing runs on a dispatch goroutine. /ws is not
// marked async, so its upgrade and every later read run inline on the worker
// thread in both. /ws-async promotes its connection to a dispatch goroutine,
// which then reads it.
func startWSYieldServer(t *testing.T, async bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback unavailable: %v", err)
	}
	addr := ln.Addr().String()
	srv := celeris.New(celeris.Config{Engine: celeris.IOUring, Protocol: celeris.HTTP1, AsyncHandlers: async})
	srv.GET("/plain", func(c *celeris.Context) error { return c.String(http.StatusOK, "ok") })
	echo := websocket.New(websocket.Config{
		CheckOrigin: func(c *celeris.Context) bool { return true },
		ReadLimit:   1 << 20,
		Handler: func(c *websocket.Conn) {
			for {
				mt, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				if err := c.WriteMessage(mt, msg); err != nil {
					return
				}
			}
		},
	})
	srv.GET("/ws", echo)
	if async {
		// A route marked async makes the server run in async mode whatever
		// AsyncHandlers says, so only the async server has it.
		srv.GET("/ws-async", echo).Async()
	}
	srv.GET("/events", sse.New(sse.Config{
		HeartbeatInterval: -1,
		Handler: func(client *sse.Client) {
			for i := range 3 {
				if err := client.Send(sse.Event{Event: "tick", Data: strings.Repeat("x", 1+i)}); err != nil {
					return
				}
			}
			<-client.Context().Done()
		},
	}))
	var startErr atomic.Pointer[error]
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if e := srv.StartWithListenerAndContext(ctx, ln); e != nil {
			startErr.Store(&e)
		}
	}()
	for deadline := time.Now().Add(30 * time.Second); srv.Addr() == nil; time.Sleep(10 * time.Millisecond) {
		select {
		case <-done:
		default:
			if time.Now().Before(deadline) {
				continue
			}
			t.Fatal("server neither published its address nor returned from Start within 30s")
		}
		break
	}
	if p := startErr.Load(); p != nil {
		cancel()
		t.Skipf("io_uring is not available here (needs the cluster): %v", *p)
	}
	if info := srv.EngineInfo(); info == nil || info.Type != celeris.IOUring {
		cancel()
		t.Skip("the engine that started is not io_uring (needs the cluster)")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Log("server goroutine did not exit within 5s")
		}
	})
	return addr
}

// wsUpgrade dials addr, upgrades path and returns the connection and its reader.
func wsUpgrade(t *testing.T, addr, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	req := "GET " + path + " HTTP/1.1\r\nHost: " + addr + "\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 101") {
		t.Fatalf("upgrade: %q, %v", line, err)
	}
	for {
		h, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(h) == "" {
			return c, br
		}
	}
}

// maskedTextFrame is one masked client text frame carrying payload (under 65536 bytes).
func maskedTextFrame(payload string) []byte {
	key := [4]byte{1, 2, 3, 4}
	f := []byte{0x81}
	switch n := len(payload); {
	case n < 126:
		f = append(f, 0x80|byte(n))
	default:
		f = append(f, 0x80|126, byte(n>>8), byte(n))
	}
	f = append(f, key[:]...)
	for i := 0; i < len(payload); i++ {
		f = append(f, payload[i]^key[i%4])
	}
	return f
}

// readEcho reads one unmasked server text frame and returns its payload.
func readEcho(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read frame header: %v", err)
	}
	n := int(hdr[1] & 0x7f)
	if n == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatal(err)
		}
		n = int(binary.BigEndian.Uint16(ext[:]))
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(br, body); err != nil {
		t.Fatalf("read frame body: %v", err)
	}
	return string(body)
}

// echoOnce sends one frame of size bytes and checks the echo.
func echoOnce(t *testing.T, c net.Conn, br *bufio.Reader, size int, fill byte) {
	t.Helper()
	msg := strings.Repeat(string(fill), size)
	if _, err := c.Write(maskedTextFrame(msg)); err != nil {
		t.Fatal(err)
	}
	if got := readEcho(t, br); got != msg {
		t.Fatalf("echo of %d bytes: got %d bytes, want the same %d", size, len(got), size)
	}
}

// plainGets makes n keep-alive GETs of /plain on one connection.
func plainGets(t *testing.T, addr string, n int) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	br := bufio.NewReader(c)
	for range n {
		if _, err := io.WriteString(c, "GET /plain HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /plain: %d", resp.StatusCode)
		}
	}
}

// TestWSYieldSmallFrames: plain HTTP and the upgrade request itself cause no
// yield; each WebSocket frame the worker hands to the reader, sent after the
// previous echo came back so that each is a batch of its own, causes exactly
// one; plain HTTP afterwards still none; and every frame of a burst written at
// once is echoed (the worker makes progress). The config is the bench's
// (Protocol HTTP1, the WebSocket route sync, with and without AsyncHandlers):
// the route is not async, so the connection is served inline either way.
func TestWSYieldSmallFrames(t *testing.T) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async-handlers"
		}
		t.Run(name, func(t *testing.T) {
			yields := countWSYields(t)
			addr := startWSYieldServer(t, async)

			plainGets(t, addr, 50)
			c, br := wsUpgrade(t, addr, "/ws")
			if got := yields.Load(); got != 0 {
				t.Fatalf("plain HTTP and the upgrade request caused %d yields, want 0", got)
			}

			const frames = 40
			for i := range frames {
				echoOnce(t, c, br, 1+i, 'b')
			}
			// One yield per batch, and a frame sent after the previous echo is a
			// batch of its own, except when the echo and the next frame are
			// quick enough to fall into the batch that was still being closed
			// out: then two frames share one yield. Never more yields than
			// frames, and nearly one each.
			if got := yields.Load(); got > frames || got < frames-3 {
				t.Fatalf("%d frames delivered one by one caused %d yields, want %d (at least %d)", frames, got, frames, frames-3)
			}

			mid := yields.Load()
			plainGets(t, addr, 50)
			if d := yields.Load() - mid; d != 0 {
				t.Fatalf("plain HTTP after WebSocket traffic caused %d yields, want 0", d)
			}

			var burst []byte
			const n = 200
			for i := range n {
				burst = append(burst, maskedTextFrame(strings.Repeat("c", 1+i%100))...)
			}
			if _, err := c.Write(burst); err != nil {
				t.Fatal(err)
			}
			for i := range n {
				if got, want := readEcho(t, br), strings.Repeat("c", 1+i%100); got != want {
					t.Fatalf("burst echo %d: %q, want %q", i, got, want)
				}
			}
		})
	}
}

// TestWSYieldLargeMessages: a message of many reads (60000 bytes, eight reads
// of the default 8 KiB buffer) does not yield for them, and the small frames
// after it yield again. Reads are the kernel's to cut, so the counts have
// slack; the exact per-read rule is TestWrapWSDeliveryRule.
func TestWSYieldLargeMessages(t *testing.T) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async-handlers"
		}
		t.Run(name, func(t *testing.T) {
			yields := countWSYields(t)
			addr := startWSYieldServer(t, async)
			c, br := wsUpgrade(t, addr, "/ws")
			const big = 20
			for range big {
				echoOnce(t, c, br, 60000, 'L')
			}
			if got := yields.Load(); got > big/2 {
				t.Fatalf("%d messages of 60000 bytes caused %d yields, want none (at most %d for a read the kernel cut small)", big, got, big/2)
			}
			before := yields.Load()
			const small = 10
			for i := range small {
				echoOnce(t, c, br, 1+i, 's')
			}
			if got := yields.Load() - before; got < small-2 || got > small {
				t.Fatalf("%d small frames after the large messages caused %d yields, want %d (the first may be skipped)", small, got, small)
			}
		})
	}
}

// TestWSYieldNotForSSE: a Server-Sent Events stream has no WebSocket reader to
// hand off to and never yields.
func TestWSYieldNotForSSE(t *testing.T) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async-handlers"
		}
		t.Run(name, func(t *testing.T) { sseNoYield(t, async) })
	}
}

func sseNoYield(t *testing.T, async bool) {
	t.Helper()
	yields := countWSYields(t)
	addr := startWSYieldServer(t, async)
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.WriteString(c, "GET /events HTTP/1.1\r\nHost: x\r\nAccept: text/event-stream\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	var buf strings.Builder
	for !strings.Contains(buf.String(), "event: tick\ndata: xxx\n\n") {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("SSE stream: %v (read %q)", err, buf.String())
		}
		buf.WriteString(line)
	}
	if got := yields.Load(); got != 0 {
		t.Fatalf("an SSE stream caused %d yields, want 0", got)
	}
}

// TestWSYieldAsyncRoute: a WebSocket route marked async promotes its
// connection to a dispatch goroutine, which delivers the frames, not the worker.
// The yield is the worker's, made after a batch in which the worker itself
// delivered a frame, so such a connection does not yield, and its frames are
// echoed all the same. The same server's sync route, on a connection of the
// same worker, still yields.
func TestWSYieldAsyncRoute(t *testing.T) {
	yields := countWSYields(t)
	addr := startWSYieldServer(t, true)
	c, br := wsUpgrade(t, addr, "/ws-async")
	for i := range 30 {
		echoOnce(t, c, br, 1+i, 'a')
	}
	if got := yields.Load(); got != 0 {
		t.Fatalf("30 frames on an async route caused %d yields, want 0", got)
	}
	c2, br2 := wsUpgrade(t, addr, "/ws")
	for i := range 10 {
		echoOnce(t, c2, br2, 1+i, 'i')
	}
	if got := yields.Load(); got > 10 || got < 7 {
		t.Fatalf("10 frames on the inline route caused %d yields, want 10 (at least 7: two frames may share a batch)", got)
	}
}
