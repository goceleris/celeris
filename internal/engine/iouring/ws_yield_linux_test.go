//go:build linux

package iouring_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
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

// yieldCount counts the yields of the loops that listen on one address: the
// test's own server, whatever else the test binary has started.
type yieldCount struct {
	addr atomic.Pointer[string]
	n    atomic.Int64
}

// countWSYields installs the test hook for the rest of the test. The count
// starts when the server's address is given to own.
func countWSYields(t *testing.T) *yieldCount {
	t.Helper()
	c := &yieldCount{}
	iouring.SetTestHookWSYield(func(a net.Addr) {
		if p := c.addr.Load(); p != nil && a != nil && a.String() == *p {
			c.n.Add(1)
		}
	})
	t.Cleanup(func() { iouring.SetTestHookWSYield(nil) })
	return c
}

func (c *yieldCount) own(addr string) { c.addr.Store(&addr) }

func (c *yieldCount) Load() int64 { return c.n.Load() }

// await waits until the count has reached want, and fails with what it saw if
// it has not within 10 seconds. A frame's echo is written by the reader's own
// goroutine, so the client can have it before the worker has made the yield
// that ends the frame's batch: a count read at the moment the echo arrives can
// be one short, and the yield that is late lands in the window after it. A wait
// for the count, not a sleep, makes the window start where the yield is done.
func (c *yieldCount) await(t *testing.T, want int64, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.n.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: the count is %d after 10 s, want %d", what, c.n.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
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
func startWSYieldServer(t *testing.T, async bool, yc *yieldCount) string {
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
	yc.own(addr)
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
// yield; each WebSocket frame the worker hands to the reader, sent when the
// yield of the previous one is counted so that each is a batch of its own,
// causes exactly one yield; plain HTTP afterwards causes none; and every frame
// of a burst written at once is echoed (the worker makes progress). The config
// is the bench's (Protocol HTTP1, the WebSocket route sync): with and without
// AsyncHandlers, the route is not async, so the connection is served inline.
func TestWSYieldSmallFrames(t *testing.T) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async-handlers"
		}
		t.Run(name, func(t *testing.T) {
			yields := countWSYields(t)
			addr := startWSYieldServer(t, async, yields)

			plainGets(t, addr, 50)
			c, br := wsUpgrade(t, addr, "/ws")
			if got := yields.Load(); got != 0 {
				t.Fatalf("plain HTTP and the upgrade request caused %d yields, want 0", got)
			}

			const frames = 40
			for i := range frames {
				echoOnce(t, c, br, 1+i, 'b')
				yields.await(t, int64(i+1), fmt.Sprintf("after the echo of frame %d of %d", i+1, frames))
			}
			if got := yields.Load(); got != frames {
				t.Fatalf("%d frames delivered one by one caused %d yields, want exactly %d", frames, got, frames)
			}

			plainGets(t, addr, 50)
			if got := yields.Load(); got != frames {
				t.Fatalf("plain HTTP after WebSocket traffic: %d yields in all, want %d (the %d frames only)", got, frames, frames)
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
					t.Fatalf("burst echo %d of %d: %q, want %q", i, n, got, want)
				}
			}
		})
	}
}

// TestWSYieldLargeMessages: a message of many reads (60000 bytes, seven reads
// of the default 8 KiB buffer and a tail) does not yield for the reads of half
// a buffer or more, and the small frames after it yield again. Reads are the
// kernel's to cut, and a read under half a buffer does yield, so the counts
// have slack; the exact per-read rule is TestWrapWSDeliveryRule.
func TestWSYieldLargeMessages(t *testing.T) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async-handlers"
		}
		t.Run(name, func(t *testing.T) {
			yields := countWSYields(t)
			addr := startWSYieldServer(t, async, yields)
			c, br := wsUpgrade(t, addr, "/ws")
			const big = 20
			for range big {
				echoOnce(t, c, br, 60000, 'L')
			}
			// One yield may still be due for the last read of the last message.
			if got := yields.Load(); got > big/2+1 {
				t.Fatalf("%d messages of 60000 bytes caused %d yields, want none (at most %d for reads the kernel cut small)", big, got, big/2+1)
			}
			before := yields.Load()
			const small = 10
			for i := range small {
				echoOnce(t, c, br, 1+i, 's')
			}
			// The first small frame may be the tail's successor and not yield,
			// and a yield of the large phase may land in the count.
			yields.await(t, before+small-2, fmt.Sprintf("after %d small frames that followed %d large messages (count before them %d)", small, big, before))
			if got := yields.Load() - before; got > small+1 {
				t.Fatalf("%d small frames after the large messages caused %d yields, want %d", small, got, small)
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
	addr := startWSYieldServer(t, async, yields)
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
// connection to a dispatch goroutine, which delivers the frames, not the
// worker. The yield is the worker's, made after a batch in which the worker
// itself delivered a frame, so such a connection does not yield, and its frames
// are echoed all the same. The same server's sync route, on a connection of the
// same worker, still yields once per frame.
func TestWSYieldAsyncRoute(t *testing.T) {
	yields := countWSYields(t)
	addr := startWSYieldServer(t, true, yields)
	c, br := wsUpgrade(t, addr, "/ws-async")
	const frames = 30
	for i := range frames {
		echoOnce(t, c, br, 1+i, 'a')
	}
	if got := yields.Load(); got != 0 {
		t.Fatalf("%d frames on an async route caused %d yields, want 0", frames, got)
	}
	c2, br2 := wsUpgrade(t, addr, "/ws")
	const inline = 10
	for i := range inline {
		echoOnce(t, c2, br2, 1+i, 'i')
		yields.await(t, int64(i+1), fmt.Sprintf("after the echo of frame %d of %d on the inline route", i+1, inline))
	}
	if got := yields.Load(); got != inline {
		t.Fatalf("%d frames on the inline route caused %d yields, want exactly %d", inline, got, inline)
	}
}
