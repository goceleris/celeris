package wsstale1775test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1775: a keep-alive connection on which request 1 calls
// c.UpgradeWebSocket(deliveryFn) and returns WITHOUT Detach (an ordinary 200
// answer, no 101). Request 2 on the SAME connection is an SSE handler that
// Detaches and streams. The client then sends bytes after the SSE head and one
// event. The engine delivered them to deliveryFn of request 1 (the callback was
// left on the connection's H1State); the connection must instead be closed by
// the "detached without a WebSocket sink" branch of ProcessH1, with nothing
// written and deliveryFn never called: the outcome of the control, which runs
// request 2 alone on a fresh connection.
//
// Native engines (epoll, io_uring, adaptive), each with and without
// AsyncHandlers; std has no engine WebSocket. Linux only; an engine that does
// not start on the runner skips the cell.

type cell1775 struct {
	name   string
	engine celeris.EngineType
}

type staleRec1775 struct {
	mu      sync.Mutex
	got     []byte
	calls   int
	release chan struct{}
	once    sync.Once
}

func (r *staleRec1775) deliver(b []byte) {
	r.mu.Lock()
	r.got = append(r.got, b...)
	r.calls++
	r.mu.Unlock()
}

func (r *staleRec1775) snapshot() ([]byte, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.got...), r.calls
}

func (r *staleRec1775) done() { r.once.Do(func() { close(r.release) }) }

func startStale1775(t *testing.T, cell cell1775, async bool, rec *staleRec1775) string {
	t.Helper()
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		s := celeris.New(celeris.Config{
			Engine:          cell.engine,
			Addr:            addr,
			AsyncHandlers:   async,
			WriteTimeout:    10 * time.Second,
			ShutdownTimeout: 2 * time.Second,
		})
		// Request 1: UpgradeWebSocket, then an ordinary answer, no Detach.
		s.GET("/up-nodetach", func(c *celeris.Context) error {
			if !c.UpgradeWebSocket(rec.deliver) {
				return c.String(501, "no engine WebSocket")
			}
			return c.String(200, "first")
		})
		// Request 2: an SSE-style handler: Detach, a streamed head and one
		// event, then wait (until the cell releases it, at most 3 s), Close.
		s.GET("/sse", func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if sw == nil {
				return c.String(500, "no stream writer")
			}
			done := c.Detach()
			go func() {
				defer done()
				if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/event-stream"}}); err != nil {
					return
				}
				_, _ = sw.Write([]byte("data: hi\n\n"))
				_ = sw.Flush()
				select {
				case <-rec.release:
				case <-time.After(3 * time.Second):
				}
				_ = sw.Close()
			}()
			return nil
		})
		return s
	}, nativetest.Options[*celeris.Server]{
		// An engine this host cannot run (io_uring without the kernel feature):
		// the cell skips with the error.
		Skip: func(err error) bool { return true },
	})
	if info := r.Server.EngineInfo(); info == nil || info.Type != cell.engine {
		t.Fatalf("the server for %s runs %+v", cell.name, info)
	}
	return r.Addr
}

type h1c1775 struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
}

func dial1775(t *testing.T, addr string) *h1c1775 {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &h1c1775{t: t, conn: conn, br: bufio.NewReader(conn)}
}

func (c *h1c1775) send(path string) {
	c.t.Helper()
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c.conn, "GET %s HTTP/1.1\r\nHost: wsstale1775\r\n\r\n", path); err != nil {
		c.t.Fatalf("send %s: %v", path, err)
	}
}

// readHead reads a response head and returns the status line, the raw head and
// the content-length (-1 when there is none).
func (c *h1c1775) readHead() (status int, head string, clen int) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	var sb strings.Builder
	clen = -1
	for first := true; ; first = false {
		l, err := c.br.ReadString('\n')
		sb.WriteString(l)
		if err != nil {
			c.t.Fatalf("reading a response head: %v (got %q)", err, sb.String())
		}
		if first {
			f := strings.SplitN(l, " ", 3)
			if len(f) < 2 || !strings.HasPrefix(f[0], "HTTP/1.") {
				c.t.Fatalf("not a status line: %q", l)
			}
			status, _ = strconv.Atoi(f[1])
			continue
		}
		if l == "\r\n" {
			return status, sb.String(), clen
		}
		if k, v, ok := strings.Cut(l, ":"); ok && strings.EqualFold(k, "content-length") {
			clen, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
}

// staleRun1775 drives request 2 (after request 1 when first is true) and
// asserts the control's outcome.
func staleRun1775(t *testing.T, addr string, first bool, rec *staleRec1775) {
	t.Helper()
	defer rec.done()
	c := dial1775(t, addr)
	if first {
		c.send("/up-nodetach")
		status, head, clen := c.readHead()
		if status != 200 || strings.HasPrefix(head, "HTTP/1.1 101") || clen < 0 {
			t.Fatalf("request 1 was not an ordinary 200 answer: status %d head %q", status, head)
		}
		body := make([]byte, clen)
		if _, err := io.ReadFull(c.br, body); err != nil || string(body) != "first" {
			t.Fatalf("request 1 body %q err %v, want \"first\"", body, err)
		}
	}
	c.send("/sse")
	if status, head, _ := c.readHead(); status != 200 {
		t.Fatalf("the SSE head was not seen: status %d head %q", status, head)
	}
	// Wait for the event so that the stream is under way, then send the bytes.
	var seen []byte
	_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for !bytes.Contains(seen, []byte("data: hi")) {
		buf := make([]byte, 256)
		n, err := c.br.Read(buf)
		seen = append(seen, buf[:n]...)
		if err != nil {
			t.Fatalf("the SSE event was not seen: %v (got %q)", err, seen)
		}
	}
	const post = "POSTDETACH-BYTES\r\n\r\n"
	_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.conn.Write([]byte(post)); err != nil {
		t.Fatalf("sending the bytes: %v", err)
	}
	// The server closes the connection and writes nothing more (the stream
	// itself is silent until the release: the read ends at the close).
	var after []byte
	var rerr error
	_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		buf := make([]byte, 512)
		n, err := c.br.Read(buf)
		after = append(after, buf[:n]...)
		if err != nil {
			rerr = err
			break
		}
	}
	got, calls := rec.snapshot()
	if calls != 0 || len(got) != 0 {
		t.Errorf("the stale deliveryFn of request 1 was called %d time(s), received %q; want 0 calls", calls, got)
	}
	switch {
	case errors.Is(rerr, io.EOF):
	case errors.Is(rerr, syscall.ECONNRESET):
		t.Logf("the server's close reached the client as a reset (unread bytes on its side), not an EOF: %v", rerr)
	default:
		t.Errorf("the connection after the bytes: %v (want the server to close it: EOF)", rerr)
	}
	if len(after) != 0 {
		t.Errorf("the server wrote %q after the bytes, want nothing", after)
	}
}

func TestStaleWSCallback1775(t *testing.T) {
	for _, cell := range cells1775(t) {
		for _, async := range []bool{false, true} {
			name := cell.name
			if async {
				name += "-async"
			}
			t.Run(name, func(t *testing.T) {
				t.Run("stale-callback", func(t *testing.T) {
					rec := &staleRec1775{release: make(chan struct{})}
					addr := startStale1775(t, cell, async, rec)
					staleRun1775(t, addr, true, rec)
				})
				t.Run("control-no-request-1", func(t *testing.T) {
					rec := &staleRec1775{release: make(chan struct{})}
					addr := startStale1775(t, cell, async, rec)
					staleRun1775(t, addr, false, rec)
				})
			})
		}
	}
}
