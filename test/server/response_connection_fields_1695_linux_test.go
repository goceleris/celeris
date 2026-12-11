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

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/websocket"
)

// celeris#1695, on the native engines, read off the wire.
//
// HTTP/2: no response header block carries a connection-specific field
// (RFC 9113 section 8.2.2) or a field a connection value names, whoever set it.
// The response is read with a raw framer and an HPACK decoder: Go's client
// hides these fields.
//
// HTTP/1.1: a final response whose handler says Connection: close ends the
// connection after the whole response, and no request behind it is served.

// bigBody1695 is above the size from which epoll sends a file with sendfile(2),
// and above a socket's send buffer.
const bigBody1695 = 4 << 20

// forbidden1695 sets every field the HTTP/2 writer must leave out, the two it
// must keep, and one that a connection value names.
var forbidden1695 = [][2]string{
	{"connection", "close, x-hop"},
	{"keep-alive", "timeout=5"},
	{"proxy-connection", "keep-alive"},
	{"transfer-encoding", "chunked"},
	{"upgrade", "h2c"},
	{"te", "gzip"},
	{"x-hop", "1"},
	{"x-kept", "yes"},
}

// routes1695 registers the routes. async adds the ones that run off the event
// loop: with any of them the engines run the connection in async mode, where
// epoll sends a file through the write buffer and not with sendfile(2).
func routes1695(t *testing.T, async bool) func(*celeris.Server) {
	path := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(path, bytes.Repeat([]byte("0123456789abcdef"), bigBody1695/16), 0o600); err != nil {
		t.Fatal(err)
	}
	return func(s *celeris.Server) {
		set := func(c *celeris.Context) {
			for _, h := range forbidden1695 {
				c.SetHeader(h[0], h[1])
			}
		}
		blob := func(c *celeris.Context) error {
			set(c)
			return c.Blob(200, "text/plain", []byte("hello"))
		}
		stream := func(c *celeris.Context) error {
			sw := c.StreamWriter()
			// The names and the token in other cases: nothing here lowercases them.
			if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}, {"Connection", "x-hop, CLOSE"},
				{"Keep-Alive", "timeout=5"}, {"X-Hop", "1"}, {"x-kept", "yes"}}); err != nil {
				return err
			}
			if _, err := sw.Write([]byte("hello")); err != nil {
				return err
			}
			return sw.Close()
		}
		s.GET("/blob", blob)
		s.GET("/stream", stream)
		// A stream written by a goroutine after Detach. On HTTP/2 the stream
		// ends when the handler returns, so the handler waits for it.
		detached := func(c *celeris.Context) error {
			done := c.Detach()
			sw := c.StreamWriter()
			errc := make(chan error, 1)
			go func() {
				defer done()
				err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}, {"connection", "close"}, {"x-kept", "yes"}})
				if err == nil {
					_, err = sw.Write([]byte("hello"))
				}
				if err == nil {
					err = sw.Close()
				}
				errc <- err
			}()
			return <-errc
		}
		if async {
			s.GET("/blob-async", blob).Async()
			s.GET("/stream-async", stream).Async()
			s.GET("/detached", detached).Async()
		}
		s.GET("/adapt", celeris.AdaptFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Connection", "close")
			w.Header().Set("Keep-Alive", "timeout=5")
			w.Header().Set("X-Kept", "yes")
			_, _ = io.WriteString(w, "hello")
		}))
		s.GET("/empty", func(c *celeris.Context) error {
			set(c)
			return c.NoContent(204)
		})
		s.GET("/big", func(c *celeris.Context) error {
			c.SetHeader("connection", "close")
			c.SetHeader("x-kept", "yes")
			return c.File(path)
		})
		s.GET("/te-trailers", func(c *celeris.Context) error {
			c.SetHeader("te", "trailers")
			c.SetHeader("x-kept", "yes")
			return c.String(200, "hello")
		})
		s.GET("/stays-open", func(c *celeris.Context) error {
			c.SetHeader("connection", "keep-alive")
			c.SetHeader("x-kept", "yes")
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

// h2Response1695 is one HTTP/2 response as it was on the wire.
type h2Response1695 struct {
	fields []hpack.HeaderField // of every header block, in order
	body   []byte
}

// readH2Stream1695 reads frames until the stream ends.
func readH2Stream1695(fr *http2.Framer, id uint32) (h2Response1695, error) {
	var r h2Response1695
	dec := hpack.NewDecoder(4096, func(f hpack.HeaderField) { r.fields = append(r.fields, f) })
	ended := false
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			return r, err
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				if err := fr.WriteSettingsAck(); err != nil {
					return r, err
				}
			}
		case *http2.HeadersFrame:
			if f.StreamID != id {
				continue
			}
			if _, err := dec.Write(f.HeaderBlockFragment()); err != nil {
				return r, err
			}
			ended = ended || f.StreamEnded()
			if ended && f.HeadersEnded() {
				return r, nil
			}
		case *http2.ContinuationFrame:
			if f.StreamID != id {
				continue
			}
			if _, err := dec.Write(f.HeaderBlockFragment()); err != nil {
				return r, err
			}
			if ended && f.HeadersEnded() {
				return r, nil
			}
		case *http2.DataFrame:
			if f.StreamID != id {
				continue
			}
			r.body = append(r.body, f.Data()...)
			if n := uint32(len(f.Data())); n > 0 {
				if err := fr.WriteWindowUpdate(0, n); err != nil {
					return r, err
				}
				if !f.StreamEnded() {
					if err := fr.WriteWindowUpdate(id, n); err != nil {
						return r, err
					}
				}
			}
			if f.StreamEnded() {
				return r, nil
			}
		case *http2.RSTStreamFrame:
			return r, fmt.Errorf("stream %d reset: %v", f.StreamID, f.ErrCode)
		case *http2.GoAwayFrame:
			return r, fmt.Errorf("GOAWAY: %v", f.ErrCode)
		}
	}
}

// h2Get1695 sends one GET over HTTP/2 with prior knowledge, on its own
// connection.
func h2Get1695(addr, path string) (h2Response1695, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return h2Response1695{}, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
		return h2Response1695{}, err
	}
	fr := http2.NewFramer(conn, conn)
	if err := fr.WriteSettings(); err != nil {
		return h2Response1695{}, err
	}
	var block bytes.Buffer
	enc := hpack.NewEncoder(&block)
	for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", "x"}, {":path", path}} {
		if err := enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}); err != nil {
			return h2Response1695{}, err
		}
	}
	if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block.Bytes(), EndHeaders: true, EndStream: true}); err != nil {
		return h2Response1695{}, err
	}
	return readH2Stream1695(fr, 1)
}

// h2Upgrade1695 asks for path with the h2c upgrade and returns the 101 head and
// the response on stream 1.
func h2Upgrade1695(addr, path string) (string, h2Response1695, error) {
	var none h2Response1695
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return "", none, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAAP__\r\n\r\n", path); err != nil {
		return "", none, err
	}
	br := bufio.NewReader(conn)
	head, err := readHead1695(br)
	if err != nil {
		return head, none, err
	}
	if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
		return head, none, err
	}
	fr := http2.NewFramer(conn, br)
	if err := fr.WriteSettings(); err != nil {
		return head, none, err
	}
	r, err := readH2Stream1695(fr, 1)
	return head, r, err
}

func readHead1695(br *bufio.Reader) (string, error) {
	var head strings.Builder
	for {
		line, err := br.ReadString('\n')
		head.WriteString(line)
		if err != nil || line == "\r\n" {
			return head.String(), err
		}
	}
}

func checkH2Fields1695(t *testing.T, r h2Response1695, wantStatus string, wantKept bool) {
	t.Helper()
	got := map[string][]string{}
	for _, f := range r.fields {
		got[strings.ToLower(f.Name)] = append(got[strings.ToLower(f.Name)], f.Value)
	}
	if s := got[":status"]; len(s) != 1 || s[0] != wantStatus {
		t.Errorf(":status = %q, want %s (fields %v)", s, wantStatus, r.fields)
	}
	for _, name := range []string{"connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade", "x-hop"} {
		if v, ok := got[name]; ok {
			t.Errorf("the header block carries %s: %q", name, v)
		}
	}
	for _, v := range got["te"] {
		if v != "trailers" {
			t.Errorf("the header block carries te: %q", v)
		}
	}
	if wantKept && len(got["x-kept"]) != 1 {
		t.Errorf("x-kept is missing: the filter took more than it should (fields %v)", r.fields)
	}
}

func TestNoConnectionFieldOverHTTP2OnTheNativeEngines1695(t *testing.T) {
	for _, e := range engines761 {
		if e.name == "std" {
			continue
		}
		t.Run(e.name, func(t *testing.T) {
			addr := startServer421(t, e.eng, routes1695(t, true))
			for _, tc := range []struct {
				path, status, body string
			}{
				{"/blob", "200", "hello"},
				{"/blob-async", "200", "hello"},
				{"/stream", "200", "hello"},
				{"/stream-async", "200", "hello"},
				{"/detached", "200", "hello"},
				{"/adapt", "200", "hello"},
				{"/empty", "204", ""},
				{"/stays-open", "200", "hello"},
			} {
				t.Run("prior-knowledge"+tc.path, func(t *testing.T) {
					r, err := h2Get1695(addr, tc.path)
					if err != nil {
						t.Fatal(err)
					}
					checkH2Fields1695(t, r, tc.status, true)
					if string(r.body) != tc.body {
						t.Errorf("body %q, want %q", r.body, tc.body)
					}
				})
			}
			t.Run("prior-knowledge/big", func(t *testing.T) {
				r, err := h2Get1695(addr, "/big")
				if err != nil {
					t.Fatal(err)
				}
				checkH2Fields1695(t, r, "200", true)
				if len(r.body) != bigBody1695 {
					t.Errorf("body of %d bytes, want %d", len(r.body), bigBody1695)
				}
			})
			t.Run("prior-knowledge/te-trailers-is-kept", func(t *testing.T) {
				r, err := h2Get1695(addr, "/te-trailers")
				if err != nil {
					t.Fatal(err)
				}
				checkH2Fields1695(t, r, "200", true)
				var te []string
				for _, f := range r.fields {
					if f.Name == "te" {
						te = append(te, f.Value)
					}
				}
				if len(te) != 1 || te[0] != "trailers" {
					t.Errorf("te = %q, want \"trailers\"", te)
				}
			})
			for _, path := range []string{"/blob", "/stream", "/adapt"} {
				t.Run("h2c-upgrade"+path, func(t *testing.T) {
					head, r, err := h2Upgrade1695(addr, path)
					if err != nil {
						t.Fatalf("%v (head %q)", err, head)
					}
					low := strings.ToLower(head)
					if !strings.HasPrefix(head, "HTTP/1.1 101 ") || !strings.Contains(low, "\r\nconnection: upgrade\r\n") || !strings.Contains(low, "\r\nupgrade: h2c\r\n") {
						t.Errorf("the 101 head changed: %q", head)
					}
					checkH2Fields1695(t, r, "200", true)
					if string(r.body) != "hello" {
						t.Errorf("body %q, want \"hello\"", r.body)
					}
				})
			}
		})
	}
}

// expectClosed1695 reports whether the server has ended the connection: a
// follow-up request gets no answer, only the end of the stream.
func expectClosed1695(t *testing.T, conn net.Conn, br *bufio.Reader) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	// The write may succeed or fail: the peer may have closed already.
	_, _ = io.WriteString(conn, "GET /stays-open HTTP/1.1\r\nHost: x\r\n\r\n")
	rest, err := io.ReadAll(br)
	if len(rest) != 0 {
		t.Errorf("after a close response the server sent %d more bytes: %q", len(rest), rest[:min(len(rest), 200)])
	}
	if err != nil && !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("the connection was not closed: %v", err)
	}
}

func TestHandlerConnectionCloseEndsHTTP1OnTheNativeEngines1695(t *testing.T) {
	for _, e := range engines761 {
		if e.name == "std" {
			continue
		}
		t.Run(e.name, func(t *testing.T) {
			addr := startServer421(t, e.eng, routes1695(t, true))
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
				{"GET", "/big", 200, bigBody1695},
				{"HEAD", "/big", 200, 0},
			} {
				// pipelined: the request behind it arrives in the same write
				// and must not be answered.
				for _, pipelined := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s%s/pipelined=%v", tc.method, tc.path, pipelined), func(t *testing.T) {
						checkCloses1695(t, addr, tc.method, tc.path, tc.status, tc.size, pipelined)
					})
				}
			}
			// No async route: epoll sends the file with sendfile(2), and the
			// close must wait for all of it.
			t.Run("sendfile", func(t *testing.T) {
				sync := startServer421(t, e.eng, routes1695(t, false))
				for _, pipelined := range []bool{false, true} {
					checkCloses1695(t, sync, "GET", "/big", 200, bigBody1695, pipelined)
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
					resp, raw, err := readResponse1695(br, "GET")
					if err != nil || resp.status != 200 || resp.size != 5 {
						t.Fatalf("request %d: %v, head %q", i, err, raw)
					}
				}
			})
			t.Run("websocket-upgrade", func(t *testing.T) { checkWebSocket1695(t, addr) })
		})
	}
}

// checkCloses1695 sends one request whose handler says Connection: close and
// expects the whole response, one connection line, and the end of the
// connection. pipelined: a second request arrives in the same write and must
// not be answered.
func checkCloses1695(t *testing.T, addr, method, path string, status, size int, pipelined bool) {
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
	resp, raw, err := readResponse1695(br, method)
	if err != nil {
		t.Fatalf("%v (head %q)", err, raw)
	}
	if resp.status != status || resp.size != size {
		t.Errorf("status %d, %d body bytes, want %d and %d (head %q)", resp.status, resp.size, status, size, raw)
	}
	if got := connectionLines1695(raw); len(got) != 1 || got[0] != "close" {
		t.Errorf("connection lines %q, want one \"close\" (head %q)", got, raw)
	}
	expectClosed1695(t, conn, br)
}

type response1695 struct{ status, size int }

// readResponse1695 reads one response and returns its head as it was sent.
func readResponse1695(br *bufio.Reader, method string) (response1695, string, error) {
	head, err := readHead1695(br)
	if err != nil {
		return response1695{}, head, err
	}
	// The head again, with the rest of the connection behind it, for the framing.
	both := bufio.NewReader(io.MultiReader(strings.NewReader(head), br))
	resp, err := http.ReadResponse(both, &http.Request{Method: method})
	if err != nil {
		return response1695{}, head, err
	}
	n, err := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if err == nil && both.Buffered() > 0 {
		// Bytes of a later response taken into this reader would be lost to the
		// check that follows.
		left, _ := both.Peek(both.Buffered())
		err = fmt.Errorf("%d bytes behind the response: %q", len(left), left[:min(len(left), 200)])
	}
	return response1695{status: resp.StatusCode, size: int(n)}, head, err
}

func connectionLines1695(head string) []string {
	var got []string
	for _, line := range strings.Split(head, "\r\n") {
		if name, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(name, "connection") {
			got = append(got, strings.TrimSpace(value))
		}
	}
	return got
}

// checkWebSocket1695: the 101 of a WebSocket upgrade keeps its Connection:
// Upgrade, and the connection stays in use after it.
func checkWebSocket1695(t *testing.T, addr string) {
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
	head, err := readHead1695(br)
	if err != nil {
		t.Fatalf("%v (head %q)", err, head)
	}
	if got := connectionLines1695(head); !strings.HasPrefix(head, "HTTP/1.1 101 ") || len(got) != 1 || !strings.EqualFold(got[0], "Upgrade") {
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
