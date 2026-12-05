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
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/iouring"
	"github.com/goceleris/celeris/middleware/websocket"
)

// startWSYieldServer boots an io_uring server with a plain route and a websocket
// echo route and returns its address. Both routes are sync, so the upgrade and
// every later read run inline on the loop thread. The loops read
// CELERIS_WS_YIELD when they are made, so the caller sets it first.
func startWSYieldServer(t *testing.T, async bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback unavailable: %v", err)
	}
	addr := ln.Addr().String()
	srv := celeris.New(celeris.Config{Engine: celeris.IOUring, Protocol: celeris.HTTP1, AsyncHandlers: async})
	srv.GET("/plain", func(c *celeris.Context) error { return c.String(http.StatusOK, "ok") })
	srv.GET("/ws", websocket.New(websocket.Config{
		CheckOrigin: func(c *celeris.Context) bool { return true },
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

// wsUpgrade dials addr, upgrades /ws and returns the connection and its reader.
func wsUpgrade(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	req := "GET /ws HTTP/1.1\r\nHost: " + addr + "\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" +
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

// maskedTextFrame is one masked client text frame carrying payload (< 126 bytes).
func maskedTextFrame(payload string) []byte {
	key := [4]byte{1, 2, 3, 4}
	f := []byte{0x81, 0x80 | byte(len(payload)), key[0], key[1], key[2], key[3]}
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

// TestWSYieldOffNeverYields: with CELERIS_WS_YIELD unset or 0 the loops never
// call Gosched for a batch, whatever it carries, and the echo works.
func TestWSYieldOffNeverYields(t *testing.T) {
	for _, v := range []string{"", "0"} {
		t.Run("env="+v, func(t *testing.T) {
			t.Setenv(engine.WSYieldEnv, v)
			addr := startWSYieldServer(t, false)
			before := iouring.WSYields()
			plainGets(t, addr, 20)
			c, br := wsUpgrade(t, addr)
			for i := range 20 {
				msg := strings.Repeat("a", 1+i)
				if _, err := c.Write(maskedTextFrame(msg)); err != nil {
					t.Fatal(err)
				}
				if got := readEcho(t, br); got != msg {
					t.Fatalf("echo %d: %q, want %q", i, got, msg)
				}
			}
			if got := iouring.WSYields() - before; got != 0 {
				t.Fatalf("switch off: %d yields, want 0", got)
			}
		})
	}
}

// TestWSYieldOnYieldsOnlyForDeliveredFrames: with CELERIS_WS_YIELD=1 plain HTTP
// and the upgrade request itself cause no yield; each websocket frame the loop
// hands to the reader, sent after the previous echo came back so that each is
// a batch of its own, causes exactly one; and the echo comes back for every
// frame, also for a burst of 200 frames in one write: the loop makes progress.
// The config is the bench's (Protocol HTTP1, the websocket route sync, with and
// without AsyncHandlers): the route is not async, so the conn is served inline
// either way.
func TestWSYieldOnYieldsOnlyForDeliveredFrames(t *testing.T) {
	for _, async := range []bool{false, true} {
		name := "sync"
		if async {
			name = "async"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(engine.WSYieldEnv, "1")
			addr := startWSYieldServer(t, async)

			before := iouring.WSYields()
			plainGets(t, addr, 50)
			c, br := wsUpgrade(t, addr)
			if got := iouring.WSYields() - before; got != 0 {
				t.Fatalf("plain HTTP and the upgrade request caused %d yields, want 0", got)
			}

			const frames = 40
			for i := range frames {
				msg := strings.Repeat("b", 1+i)
				if _, err := c.Write(maskedTextFrame(msg)); err != nil {
					t.Fatal(err)
				}
				if got := readEcho(t, br); got != msg {
					t.Fatalf("echo %d: %q, want %q", i, got, msg)
				}
			}
			got := iouring.WSYields() - before
			if got != frames {
				t.Fatalf("%d frames delivered one by one caused %d yields, want exactly %d", frames, got, frames)
			}

			// Plain HTTP on a fresh conn after the websocket traffic: still none.
			mid := iouring.WSYields()
			plainGets(t, addr, 50)
			if d := iouring.WSYields() - mid; d != 0 {
				t.Fatalf("plain HTTP after websocket traffic caused %d yields, want 0", d)
			}

			// A burst in one write: every frame is echoed (progress with the
			// switch on), however few batches carried it.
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
