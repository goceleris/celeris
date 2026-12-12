//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/websocket"
)

// celeris#1695, HTTP/1.1 on the native engines, read off the wire: a final
// response whose handler says Connection: close ends the connection after the
// whole response, with one connection: close line, and no request behind it
// is served. Interim responses (the WebSocket 101) and keep-alive responses are
// unchanged. On an engine with the lingering close the end is a clean end of
// stream, never a reset.

// fileBodyH1c1695 is above the size from which epoll sends a file with
// sendfile(2), and above a socket's send buffer.
const fileBodyH1c1695 = 4 << 20

// routesH1c1695 registers the routes. async adds the ones that run off the
// event loop: with any of them the engines run the connection in async mode,
// where epoll sends a file through the write buffer and not with sendfile(2).
func routesH1c1695(t *testing.T, async bool) func(*celeris.Server) {
	path := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(path, bytes.Repeat([]byte("0123456789abcdef"), fileBodyH1c1695/16), 0o600); err != nil {
		t.Fatal(err)
	}
	return func(s *celeris.Server) {
		blob := func(c *celeris.Context) error {
			c.SetHeader("connection", "close, x-hop")
			c.SetHeader("x-kept", "yes")
			return c.Blob(200, "text/plain", []byte("hello"))
		}
		stream := func(c *celeris.Context) error {
			sw := c.StreamWriter()
			// The name and the token in other cases: nothing here lowercases them.
			if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}, {"Connection", "x-hop, CLOSE"}, {"x-kept", "yes"}}); err != nil {
				return err
			}
			if _, err := sw.Write([]byte("hello")); err != nil {
				return err
			}
			return sw.Close()
		}
		s.GET("/blob", blob)
		s.GET("/stream", stream)
		if async {
			s.GET("/blob-async", blob).Async()
			s.GET("/stream-async", stream).Async()
		}
		s.GET("/adapt", celeris.AdaptFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Connection", "close")
			_, _ = io.WriteString(w, "hello")
		}))
		s.GET("/empty", func(c *celeris.Context) error {
			c.SetHeader("connection", "close")
			return c.NoContent(204)
		})
		s.GET("/big", func(c *celeris.Context) error {
			c.SetHeader("connection", "close")
			return c.File(path)
		})
		s.GET("/stays-open", func(c *celeris.Context) error {
			c.SetHeader("connection", "keep-alive")
			return c.String(200, "hello")
		})
		s.GET("/ws", websocket.New(websocket.Config{Handler: func(ws *websocket.Conn) {
			for {
				mt, msg, err := ws.ReadMessage()
				if err != nil {
					return
				}
				if err := ws.WriteMessage(mt, msg); err != nil {
					return
				}
			}
		}}))
	}
}

func TestHandlerConnectionCloseEndsHTTP1H1c1695(t *testing.T) {
	for _, e := range lingerEngines1695 {
		t.Run(e.name, func(t *testing.T) {
			addr := startServer421(t, e.eng, routesH1c1695(t, true))
			for _, tc := range []struct {
				method, path string
				status, size int
			}{
				{"GET", "/blob", 200, 5},
				{"GET", "/blob-async", 200, 5},
				{"HEAD", "/blob", 200, 0},
				{"GET", "/stream", 200, 5},
				{"GET", "/stream-async", 200, 5},
				{"GET", "/adapt", 200, 5},
				{"GET", "/empty", 204, 0},
				{"GET", "/big", 200, fileBodyH1c1695},
				{"HEAD", "/big", 200, 0},
			} {
				// pipelined: the request behind it arrives in the same write
				// and must not be answered.
				for _, pipelined := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s%s/pipelined=%v", tc.method, tc.path, pipelined), func(t *testing.T) {
						checkClosesH1c1695(t, addr, tc.method, tc.path, tc.status, tc.size, pipelined, e.ready)
					})
				}
			}
			// No async route: epoll sends the file with sendfile(2), and the
			// close must wait for all of it.
			t.Run("sendfile", func(t *testing.T) {
				sync := startServer421(t, e.eng, routesH1c1695(t, false))
				for _, pipelined := range []bool{false, true} {
					checkClosesH1c1695(t, sync, "GET", "/big", 200, fileBodyH1c1695, pipelined, e.ready)
				}
			})
			t.Run("keep-alive-stays-open", func(t *testing.T) {
				conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
				br := bufio.NewReader(conn)
				for i := range 3 {
					if _, err := io.WriteString(conn, "GET /stays-open HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
						t.Fatalf("request %d: %v", i, err)
					}
					resp, raw, err := readResponseH1c1695(br, "GET")
					if err != nil || resp.status != 200 || resp.size != 5 {
						t.Fatalf("request %d: %v, head %q", i, err, raw)
					}
				}
			})
			t.Run("websocket-upgrade", func(t *testing.T) { checkWebSocketH1c1695(t, addr) })
		})
	}
}

// checkClosesH1c1695 sends one request whose handler says Connection: close
// and expects the whole response, one connection line, and the end of the
// connection. pipelined: a second request arrives in the same write and must
// not be answered. noReset: the engine lingers, so the end must be clean.
func checkClosesH1c1695(t *testing.T, addr, method, path string, status, size int, pipelined, noReset bool) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	req := method + " " + path + " HTTP/1.1\r\nHost: x\r\n\r\n"
	if pipelined {
		req += "GET /stays-open HTTP/1.1\r\nHost: x\r\n\r\n"
	}
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, raw, err := readResponseH1c1695(br, method)
	if err != nil {
		t.Fatalf("%v (head %q)", err, raw)
	}
	if resp.status != status || resp.size != size {
		t.Errorf("status %d, %d body bytes, want %d and %d (head %q)", resp.status, resp.size, status, size, raw)
	}
	if got := connectionLinesH1c1695(raw); len(got) != 1 || got[0] != "close" {
		t.Errorf("connection lines %q, want one \"close\" (head %q)", got, raw)
	}
	// The follow-up gets no answer, only the end of the stream.
	_, _ = io.WriteString(conn, "GET /stays-open HTTP/1.1\r\nHost: x\r\n\r\n")
	rest, err := io.ReadAll(br)
	if len(rest) != 0 {
		t.Errorf("after a close response the server sent %d more bytes: %q", len(rest), rest[:min(len(rest), 200)])
	}
	if err != nil && (noReset || !errors.Is(err, syscall.ECONNRESET)) {
		t.Errorf("the connection did not end cleanly: %v", err)
	}
}

type responseH1c1695 struct{ status, size int }

// readResponseH1c1695 reads one response and returns its head as it was sent.
func readResponseH1c1695(br *bufio.Reader, method string) (responseH1c1695, string, error) {
	head, err := readHeadH1c1695(br)
	if err != nil {
		return responseH1c1695{}, head, err
	}
	// The head again, with the rest of the connection behind it, for the framing.
	both := bufio.NewReader(io.MultiReader(strings.NewReader(head), br))
	resp, err := http.ReadResponse(both, &http.Request{Method: method})
	if err != nil {
		return responseH1c1695{}, head, err
	}
	n, err := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if err == nil && both.Buffered() > 0 {
		// Bytes of a later response taken into this reader would be lost to the
		// check that follows.
		left, _ := both.Peek(both.Buffered())
		err = fmt.Errorf("%d bytes behind the response: %q", len(left), left[:min(len(left), 200)])
	}
	return responseH1c1695{status: resp.StatusCode, size: int(n)}, head, err
}

func readHeadH1c1695(br *bufio.Reader) (string, error) {
	var head strings.Builder
	for {
		line, err := br.ReadString('\n')
		head.WriteString(line)
		if err != nil || line == "\r\n" {
			return head.String(), err
		}
	}
}

func connectionLinesH1c1695(head string) []string {
	var got []string
	for _, line := range strings.Split(head, "\r\n") {
		if name, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(name, "connection") {
			got = append(got, strings.TrimSpace(value))
		}
	}
	return got
}

// checkWebSocketH1c1695: the 101 of an upgrade keeps the handler's Connection
// (Upgrade), and the connection goes on as a WebSocket.
func checkWebSocketH1c1695(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	head, err := readHeadH1c1695(br)
	if err != nil {
		t.Fatalf("%v (head %q)", err, head)
	}
	if got := connectionLinesH1c1695(head); !strings.HasPrefix(head, "HTTP/1.1 101 ") || len(got) != 1 || !strings.EqualFold(got[0], "Upgrade") {
		t.Fatalf("101 head %q", head)
	}
	for i := range 3 {
		payload := fmt.Sprintf("echo-%d", i)
		// A masked text frame with a zero mask, so the payload goes as it is.
		frame := append([]byte{0x81, 0x80 | byte(len(payload)), 0, 0, 0, 0}, payload...)
		if _, err := conn.Write(frame); err != nil {
			t.Fatal(err)
		}
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			t.Fatal(err)
		}
		if binary.BigEndian.Uint16(hdr[:]) != 0x8100|uint16(len(payload)) {
			t.Fatalf("frame header %x", hdr)
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(br, got); err != nil || string(got) != payload {
			t.Fatalf("echo %q, %v", got, err)
		}
	}
}
