//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
	"github.com/goceleris/celeris/middleware/websocket"
)

// The io_uring conn revert (celeris#364, PR #380) is a conn's return to inline
// dispatch, at its dispatch goroutine's park, once the route that promoted it
// has de-promoted. The epoll port of it left io_uring's behaviour as it was;
// these are the two cases of io_uring's that were
// examined and found harmless, kept as regression tests of that behaviour:
//
//   - a detached conn (a WebSocket upgraded on a promoted conn): the revert
//     has no Detached condition, so a detached conn can go back to the
//     worker's inline path, whose ProcessH1 hands its frames to the same
//     WSDataDelivery the goroutine did. Frames come back byte-exact, in
//     order, split anywhere, ping, pong, close.
//   - a chunked body at a chunk edge: canRevertToInline asks
//     HasPendingData, which is true at every edge of a chunked body because
//     the request head stays in the parser's buffer until the request is
//     served (celeris#1029). A body that arrives in pieces, with the route
//     expiring before it or between its chunks, is read whole, once, and the
//     conn serves the requests after it.
//
// The router's own clock is stepped (StepAdaptiveClock), the TTL is never
// slept. These tests assert what a client sees and the one counter the engine
// publishes (AsyncPromotedConns), so they hold whether or not the revert runs
// in a given configuration (it does not with a provided-buffer ring, which is
// opt-in); the assertions that the revert was reached at all, with a Detached
// state or a chunked body in progress, need counters in the io_uring worker
// and live in a separate branch.

// startIOUringRevert starts an io_uring server with AsyncHandlers on and the
// routes of the test, and skips (or fails under CELERIS_REQUIRE_IOURING_WORKERS)
// when the kernel will not run it.
func startIOUringRevert(t *testing.T, routes func(*celeris.Server)) (*celeris.Server, string) {
	t.Helper()
	s := celeris.New(celeris.Config{Engine: celeris.IOUring, AsyncHandlers: true, Workers: 2})
	routes(s)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.StartWithListener(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Errorf("Start did not return within 15s of Shutdown")
		}
	})
	for dl := time.Now().Add(15 * time.Second); ; {
		select {
		case err := <-done:
			done <- err
			if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
				t.Fatalf("io_uring engine did not start: %v (CELERIS_REQUIRE_IOURING_WORKERS=1 forbids skipping)", err)
			}
			t.Skipf("io_uring engine did not start: %v", err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), 200*time.Millisecond); err == nil {
				_ = c.Close()
				return s, a.String()
			}
		}
		if time.Now().After(dl) {
			t.Fatal("io_uring server not ready within 15s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func ioRevertSlow(c *celeris.Context) error {
	time.Sleep(3 * time.Millisecond) // over the 2 ms bar: promotes the route at once
	return c.String(http.StatusOK, "slow")
}

func ioRevertDial(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, bufio.NewReader(c)
}

func ioRevertGet(t *testing.T, c net.Conn, br *bufio.Reader, path string) string {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: a\r\n\r\n", path); err != nil {
		t.Fatalf("write GET %s: %v", path, err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read GET %s: %v", path, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: status %d", path, resp.StatusCode)
	}
	return string(b)
}

// ioRevertPromote runs /slow twice on c: the first (inline) run promotes the
// route, the second hands the conn to its dispatch goroutine.
func ioRevertPromote(t *testing.T, s *celeris.Server, c net.Conn, br *bufio.Reader) {
	t.Helper()
	before := s.EngineInfo().Metrics.AsyncPromotedConns
	ioRevertGet(t, c, br, "/slow")
	ioRevertGet(t, c, br, "/slow")
	if got := s.EngineInfo().Metrics.AsyncPromotedConns - before; got < 1 {
		t.Fatalf("premise: the conn was not promoted (AsyncPromotedConns rose by %d)", got)
	}
}

func ioRevertRand(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func ioWSFrame(op byte, payload []byte) []byte {
	var b bytes.Buffer
	b.WriteByte(0x80 | op)
	n := len(payload)
	switch {
	case n <= 125:
		b.WriteByte(0x80 | byte(n))
	case n <= 65535:
		b.WriteByte(0x80 | 126)
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(n))
		b.Write(l[:])
	default:
		b.WriteByte(0x80 | 127)
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(n))
		b.Write(l[:])
	}
	mask := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	b.Write(mask[:])
	m := make([]byte, n)
	for i := range payload {
		m[i] = payload[i] ^ mask[i%4]
	}
	b.Write(m)
	return b.Bytes()
}

func ioWSRead(br *bufio.Reader) (op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(br, h[:]); err != nil {
		return
	}
	op = h[0] & 0x0f
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		var l [2]byte
		if _, err = io.ReadFull(br, l[:]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(l[:]))
	case 127:
		var l [8]byte
		if _, err = io.ReadFull(br, l[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(l[:])
	}
	payload = make([]byte, n)
	_, err = io.ReadFull(br, payload)
	return
}

func ioWSUpgrade(t *testing.T, c net.Conn, br *bufio.Reader) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, "GET /ws HTTP/1.1\r\nHost: a\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	line, err := br.ReadString('\n')
	if err != nil || len(line) < 12 || line[9:12] != "101" {
		t.Fatalf("upgrade: %q %v", line, err)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if l == "\r\n" {
			return
		}
	}
}

func ioTrunc(b []byte) []byte {
	if len(b) > 24 {
		return b[:24]
	}
	return b
}

// TestIOUringDetachedConnAfterRouteExpiry: a WebSocket upgraded on a conn that
// an adaptive route promoted, with the route's promotion expiring before the
// upgrade or after it, then frames in both directions.
func TestIOUringDetachedConnAfterRouteExpiry(t *testing.T) {
	for _, variant := range []string{"expire-before-upgrade", "expire-after-upgrade"} {
		t.Run(variant, func(t *testing.T) {
			step := celeris.StepAdaptiveClock(t)
			s, addr := startIOUringRevert(t, func(s *celeris.Server) {
				s.GET("/slow", ioRevertSlow)
				s.GET("/ws", websocket.New(websocket.Config{Handler: func(c *websocket.Conn) {
					for {
						mt, msg, err := c.ReadMessage()
						if err != nil {
							return
						}
						if err := c.WriteMessage(mt, msg); err != nil {
							return
						}
					}
				}}))
			})
			c, br := ioRevertDial(t, addr)
			ioRevertPromote(t, s, c, br)
			if variant == "expire-before-upgrade" {
				step(6 * time.Second)
				ioWSUpgrade(t, c, br)
			} else {
				ioWSUpgrade(t, c, br)
				time.Sleep(100 * time.Millisecond) // the goroutine is parked, the route promoted
				step(6 * time.Second)
			}
			_ = c.SetDeadline(time.Now().Add(60 * time.Second))

			// One frame at a time, across the 7-bit, 16-bit and 64-bit length forms.
			sizes := []int{0, 1, 5, 125, 126, 127, 1000, 65535, 65536, 70000}
			for round := 0; round < 3; round++ {
				for i, n := range sizes {
					p := ioRevertRand(n)
					if _, err := c.Write(ioWSFrame(2, p)); err != nil {
						t.Fatalf("write size %d: %v", n, err)
					}
					op, got, err := ioWSRead(br)
					if err != nil || op != 2 || !bytes.Equal(got, p) {
						t.Fatalf("round %d frame %d (size %d): op=%d len=%d err=%v (echo not byte-exact)", round, i, n, op, len(got), err)
					}
				}
			}
			// Bursts: many frames in one write, the echoes come back in order.
			for burst := 0; burst < 20; burst++ {
				var wire bytes.Buffer
				var want [][]byte
				for i := 0; i < 16; i++ {
					p := append([]byte(fmt.Sprintf("b%02d-f%02d-", burst, i)), ioRevertRand(1+int(ioRevertRand(1)[0]))...)
					want = append(want, p)
					wire.Write(ioWSFrame(2, p))
				}
				if _, err := c.Write(wire.Bytes()); err != nil {
					t.Fatal(err)
				}
				for i, p := range want {
					op, got, err := ioWSRead(br)
					if err != nil || op != 2 || !bytes.Equal(got, p) {
						t.Fatalf("burst %d frame %d: op=%d err=%v got %q want %q (order or bytes)", burst, i, op, err, ioTrunc(got), ioTrunc(p))
					}
				}
			}
			// A frame split across writes, at the header and mid-payload.
			p := ioRevertRand(500)
			w := ioWSFrame(2, p)
			for _, cut := range []int{1, 3, 7, 100, 400} {
				_, _ = c.Write(w[:cut])
				time.Sleep(20 * time.Millisecond)
				_, _ = c.Write(w[cut:])
				op, got, err := ioWSRead(br)
				if err != nil || op != 2 || !bytes.Equal(got, p) {
					t.Fatalf("split at %d: op=%d err=%v", cut, op, err)
				}
			}
			// Ping, pong, then an orderly close.
			_, _ = c.Write(ioWSFrame(9, []byte("hi")))
			if op, got, err := ioWSRead(br); err != nil || op != 10 || string(got) != "hi" {
				t.Fatalf("pong: op=%d %q %v", op, got, err)
			}
			_, _ = c.Write(ioWSFrame(8, []byte{0x03, 0xe8}))
			if op, _, err := ioWSRead(br); err != nil || op != 8 {
				t.Fatalf("close frame: op=%d err=%v", op, err)
			}
		})
	}
}

func ioChunk(p []byte) []byte {
	return append(append([]byte(fmt.Sprintf("%x\r\n", len(p))), p...), '\r', '\n')
}

const ioChunkedHead = "POST /up HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\nContent-Type: application/octet-stream\r\n\r\n"

// TestIOUringChunkedBodyAcrossRouteExpiry: a chunked upload that arrives in
// pieces on a promoted conn whose route has expired, or expires between two
// of its chunks. Each piece is its own read, ending at a chunk edge or inside
// a chunk's framing. The body is read whole, byte for byte, by one handler
// call and answered once, and the conn then serves a GET and a second chunked
// upload.
func TestIOUringChunkedBodyAcrossRouteExpiry(t *testing.T) {
	pieces := [][]byte{ioRevertRand(10), ioRevertRand(300), ioRevertRand(7), ioRevertRand(1000), ioRevertRand(1), ioRevertRand(20000)}
	var full []byte
	for _, p := range pieces {
		full = append(full, p...)
	}
	sum := func(b []byte) string { return fmt.Sprintf("len=%d sha=%x", len(b), sha256.Sum256(b)) }

	var edges [][]byte // every chunk edge a segment boundary
	edges = append(edges, []byte(ioChunkedHead))
	for _, p := range pieces {
		edges = append(edges, ioChunk(p))
	}
	edges = append(edges, []byte("0\r\n"), []byte("\r\n"))
	var inside [][]byte // splits inside the size line, mid-data and before the chunk CRLF
	inside = append(inside, []byte(ioChunkedHead))
	for _, p := range pieces[:3] {
		ch := ioChunk(p)
		sz := bytes.IndexByte(ch, '\n') + 1
		inside = append(inside, ch[:1], ch[1:sz], ch[sz:sz+len(p)], ch[sz+len(p):sz+len(p)+1], ch[sz+len(p)+1:])
	}
	inside = append(inside, []byte("0"), []byte("\r\n\r"), []byte("\n"))
	short := append(append(append([]byte{}, pieces[0]...), pieces[1]...), pieces[2]...)

	plans := []struct {
		name     string
		segs     [][]byte
		expireAt int // step the clock after this many segments (0: before the first)
		want     string
	}{
		{"every-chunk-edge-expired-before", edges, 0, sum(full)},
		{"every-chunk-edge-expired-between-chunks", edges, 3, sum(full)},
		{"mid-structure-splits-expired-before", inside, 0, sum(short)},
		{"head-then-all-in-one", [][]byte{edges[0], bytes.Join(edges[1:], nil)}, 0, sum(full)},
		{"all-but-terminator", [][]byte{bytes.Join(edges[:len(edges)-2], nil), []byte("0\r\n\r\n")}, 0, sum(full)},
	}
	for _, pl := range plans {
		t.Run(pl.name, func(t *testing.T) {
			step := celeris.StepAdaptiveClock(t)
			var calls atomic.Int64
			s, addr := startIOUringRevert(t, func(s *celeris.Server) {
				s.GET("/slow", ioRevertSlow)
				s.GET("/ping", func(c *celeris.Context) error { return c.String(http.StatusOK, "ok") })
				s.POST("/up", func(c *celeris.Context) error {
					calls.Add(1)
					return c.String(http.StatusOK, "%s", sum(c.Body()))
				})
			})
			c, br := ioRevertDial(t, addr)
			ioRevertPromote(t, s, c, br)
			promoted0 := s.EngineInfo().Metrics.AsyncPromotedConns
			if pl.expireAt == 0 {
				step(6 * time.Second)
			}
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			for i, seg := range pl.segs {
				if _, err := c.Write(seg); err != nil {
					t.Fatalf("segment %d: %v", i, err)
				}
				time.Sleep(40 * time.Millisecond) // one read per segment
				if pl.expireAt > 0 && i+1 == pl.expireAt {
					step(6 * time.Second)
				}
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read response: %v (handler calls %d)", err, calls.Load())
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 200 || string(body) != pl.want {
				t.Fatalf("status %d body %q, want 200 %q (handler calls %d)", resp.StatusCode, body, pl.want, calls.Load())
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("handler ran %d times, want 1", n)
			}
			// Exactly one response: nothing more arrives.
			_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			if extra, err := br.Peek(1); err == nil {
				t.Fatalf("a second response byte arrived: %q", extra)
			}
			// The conn is sound afterwards: a GET, then a second chunked upload.
			if got := ioRevertGet(t, c, br, "/ping"); got != "ok" {
				t.Fatalf("GET /ping after the upload: %q", got)
			}
			second := append([]byte(ioChunkedHead), append(ioChunk(pieces[1]), []byte("0\r\n\r\n")...)...)
			if _, err := c.Write(second); err != nil {
				t.Fatal(err)
			}
			resp, err = http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("second upload: %v", err)
			}
			body, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if string(body) != sum(pieces[1]) {
				t.Fatalf("second upload body %q, want %q", body, sum(pieces[1]))
			}
			// The conn did go back to inline after the upload, which is what
			// made the cases above worth running: a conn that is still promoted
			// cannot promote again, so the count rises above what it was once
			// the conn was promoted only if it reverted. (Against that figure,
			// not one taken here: a run a loaded host stretched past 2 ms can
			// promote the route again, and the reverted conn with it, before
			// this point.) Not asserted with multishot recv (opt-in), where the
			// revert does not exist.
			ioRevertGet(t, c, br, "/slow") // inline, over 2 ms: promotes the route again
			ioRevertGet(t, c, br, "/slow") // the conn follows
			if after := s.EngineInfo().Metrics.AsyncPromotedConns; after <= promoted0 && os.Getenv("CELERIS_IOURING_MULTISHOT_RECV") != "1" {
				t.Fatalf("AsyncPromotedConns stayed at %d: the conn never reverted to inline, so the chunk edges were never read inline", after)
			}
		})
	}
}

// TestIOUringDetachedConnPushedToAndClosed: the WebSocket handler also writes
// from its own goroutine every 0.5 ms, racing the echoes, after the route has
// expired. 300 tagged frames echo byte-exact and in order (the pushes are
// skipped), and then the conn ends in each way a conn ends: a close frame, a
// reset, a FIN, the server's Shutdown. The handler must return each time, and
// Shutdown must return with the conn open.
func TestIOUringDetachedConnPushedToAndClosed(t *testing.T) {
	for _, closeKind := range []string{"close-frame", "peer-rst", "peer-fin", "server-shutdown"} {
		t.Run(closeKind, func(t *testing.T) {
			step := celeris.StepAdaptiveClock(t)
			var handlerDone atomic.Int64
			s, addr := startIOUringRevert(t, func(s *celeris.Server) {
				s.GET("/slow", ioRevertSlow)
				s.GET("/ws", websocket.New(websocket.Config{Handler: func(c *websocket.Conn) {
					defer handlerDone.Add(1)
					stop := make(chan struct{})
					var wg sync.WaitGroup
					wg.Add(1)
					go func() { // server-initiated writes racing the echoes
						defer wg.Done()
						for i := 0; ; i++ {
							select {
							case <-stop:
								return
							case <-time.After(500 * time.Microsecond):
							}
							if err := c.WriteMessage(websocket.OpText, []byte(fmt.Sprintf("push-%d", i))); err != nil {
								return
							}
						}
					}()
					defer func() { close(stop); wg.Wait() }()
					for {
						mt, msg, err := c.ReadMessage()
						if err != nil {
							return
						}
						if err := c.WriteMessage(mt, msg); err != nil {
							return
						}
					}
				}}))
			})
			c, br := ioRevertDial(t, addr)
			ioRevertPromote(t, s, c, br)
			ioWSUpgrade(t, c, br)
			time.Sleep(50 * time.Millisecond)
			step(6 * time.Second)
			_ = c.SetDeadline(time.Now().Add(30 * time.Second))
			for i := 0; i < 300; i++ {
				want := append([]byte(fmt.Sprintf("e%04d-", i)), ioRevertRand(int(ioRevertRand(1)[0])*8)...)
				if _, err := c.Write(ioWSFrame(2, want)); err != nil {
					t.Fatal(err)
				}
				for {
					op, got, err := ioWSRead(br)
					if err != nil {
						t.Fatalf("read (echo %d): %v", i, err)
					}
					if op == 1 && bytes.HasPrefix(got, []byte("push-")) {
						continue
					}
					if op != 2 || !bytes.Equal(got, want) {
						t.Fatalf("echo %d: op=%d got %q... want %q...", i, op, ioTrunc(got), ioTrunc(want))
					}
					break
				}
			}
			switch closeKind {
			case "close-frame":
				_, _ = c.Write(ioWSFrame(8, []byte{0x03, 0xe8}))
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				for {
					op, _, err := ioWSRead(br)
					if err != nil {
						t.Fatalf("no close frame back: %v", err)
					}
					if op == 8 {
						break
					}
				}
			case "peer-rst":
				_ = c.(*net.TCPConn).SetLinger(0)
				_ = c.Close()
			case "peer-fin":
				_ = c.Close()
			case "server-shutdown":
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := s.Shutdown(ctx); err != nil {
					t.Fatalf("Shutdown with an open WS conn: %v", err)
				}
			}
			dl := time.Now().Add(5 * time.Second)
			for handlerDone.Load() == 0 && time.Now().Before(dl) {
				time.Sleep(10 * time.Millisecond)
			}
			if handlerDone.Load() != 1 {
				t.Fatalf("the WS handler did not return after %s (done=%d)", closeKind, handlerDone.Load())
			}
		})
	}
}

// TestIOUringSSEAfterRouteExpiry: a server-sent-events stream on a promoted
// conn, the route expiring before the request or while the stream runs. 60
// events arrive in order, and the handler ends when the peer goes away.
func TestIOUringSSEAfterRouteExpiry(t *testing.T) {
	for _, variant := range []string{"expire-before", "expire-after"} {
		t.Run(variant, func(t *testing.T) {
			step := celeris.StepAdaptiveClock(t)
			var ended atomic.Int64
			s, addr := startIOUringRevert(t, func(s *celeris.Server) {
				s.GET("/slow", ioRevertSlow)
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(cl *sse.Client) {
					defer ended.Add(1)
					for i := 0; ; i++ {
						select {
						case <-cl.Context().Done():
							return
						case <-time.After(5 * time.Millisecond):
						}
						if err := cl.SendData(fmt.Sprintf("ev-%d", i)); err != nil {
							return
						}
					}
				}}))
			})
			c, br := ioRevertDial(t, addr)
			ioRevertPromote(t, s, c, br)
			if variant == "expire-before" {
				step(6 * time.Second)
			}
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			_, _ = io.WriteString(c, "GET /events HTTP/1.1\r\nHost: a\r\nAccept: text/event-stream\r\n\r\n")
			line, err := br.ReadString('\n')
			if err != nil || !strings.Contains(line, "200") {
				t.Fatalf("status line %q %v", line, err)
			}
			for {
				l, err := br.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				if l == "\r\n" {
					break
				}
			}
			readEv := func(i int) {
				t.Helper()
				for {
					l, err := br.ReadString('\n')
					if err != nil {
						t.Fatalf("event %d: %v", i, err)
					}
					// chunk-size lines and blank separators are skipped; data lines are checked.
					if l = strings.TrimSpace(l); strings.HasPrefix(l, "data: ") {
						if l != fmt.Sprintf("data: ev-%d", i) {
							t.Fatalf("event %d: got %q (lost or reordered)", i, l)
						}
						return
					}
				}
			}
			for i := 0; i < 20; i++ {
				readEv(i)
			}
			if variant == "expire-after" {
				step(6 * time.Second)
			}
			for i := 20; i < 60; i++ {
				readEv(i)
			}
			_ = c.Close() // the peer goes away
			dl := time.Now().Add(5 * time.Second)
			for ended.Load() == 0 && time.Now().Before(dl) {
				time.Sleep(10 * time.Millisecond)
			}
			if ended.Load() != 1 {
				t.Fatalf("SSE handler did not end after the peer closed (ended=%d)", ended.Load())
			}
		})
	}
}
