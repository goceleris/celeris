//go:build linux

package sse_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1768: a finished SSE stream's last bytes reach a client that takes 3 s
// to read them, on both native engines, and the finished connection is still
// closed. The stream's end is done's (the server closes once the queued bytes
// have gone), not an expired idle deadline with its 1 s of grace.
//
// An engine that does not start here is skipped, and a skip is not a pass.
func TestSlowReaderGetsTheWholeFinishedStream1768(t *testing.T) {
	const events, size = 64, 64 << 10
	for _, e := range []struct {
		name string
		eng  celeris.EngineType
	}{{"epoll", celeris.Epoll}, {"iouring", celeris.IOUring}, {"adaptive", celeris.Adaptive}} {
		for _, async := range []bool{false, true} {
			name := e.name + map[bool]string{false: "-sync", true: "-async"}[async]
			t.Run(name, func(t *testing.T) {
				gone, ended := make(chan struct{}, 4), make(chan struct{}, 4)
				s := celeris.New(celeris.Config{Engine: e.eng, AsyncHandlers: async, Workers: 2, Protocol: celeris.HTTP1,
					Addr: "127.0.0.1:0", SocketSendBuf: 32 << 10, ShutdownTimeout: 2 * time.Second,
					OnDisconnect: func(string) { gone <- struct{}{} }})
				s.GET("/e", sse.New(sse.Config{
					HeartbeatInterval: -1,
					Handler: func(c *sse.Client) {
						data := strings.Repeat("x", size)
						for range events {
							if err := c.Send(sse.Event{Data: data}); err != nil {
								t.Errorf("send: %v", err)
								return
							}
						}
					},
					OnDisconnect: func(*celeris.Context, *sse.Client) { ended <- struct{}{} },
				}))
				ctx, cancel := context.WithCancel(context.Background())
				sdone := make(chan error, 1)
				go func() { sdone <- s.StartWithContext(ctx) }()
				var addr string
				for range 600 {
					select {
					case err := <-sdone:
						cancel()
						t.Skipf("engine %s did not start here: %v", name, err)
					default:
					}
					if a := s.Addr(); a != nil {
						addr = a.String()
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				defer func() { cancel(); <-sdone }()
				d := net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
					return rc.Control(func(fd uintptr) {
						_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 32<<10)
					})
				}}
				conn, err := d.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				if _, err := io.WriteString(conn, "GET /e HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				select {
				case <-ended:
				case <-time.After(20 * time.Second):
					t.Fatal("the stream did not end")
				}
				time.Sleep(3 * time.Second)
				_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
				raw, err := io.ReadAll(conn)
				if err != nil {
					t.Fatalf("not closed cleanly: %v after %d bytes", err, len(raw))
				}
				if n := bytes.Count(raw, []byte("data: ")); n != events {
					t.Errorf("%d events of %d arrived (%d bytes)", n, events, len(raw))
				}
				if !bytes.HasSuffix(raw, []byte("\r\n0\r\n\r\n")) {
					t.Errorf("the stream has no last chunk (%d bytes)", len(raw))
				}
				select {
				case <-gone:
				case <-time.After(8 * time.Second):
					t.Error("the finished connection was not closed by the server")
				}
			})
		}
	}
}
