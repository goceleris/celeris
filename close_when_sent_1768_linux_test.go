//go:build linux

package celeris

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"
)

// celeris#1768, the engines' half: a detached connection marked
// stream.CloseWhenSent is closed once what is queued for it has been sent, under
// the closing drain's bound, and not after the one second an expired idle
// deadline gives. The handler here writes its whole response, marks and calls
// done, so nothing else ends the connection.
//
// An engine that does not start here is skipped, and a skip is not a pass.
func TestCloseWhenSentSendsEveryByte1768(t *testing.T) {
	const body = 6 << 20
	for _, e := range []struct {
		name string
		eng  EngineType
	}{{"epoll", Epoll}, {"iouring", IOUring}, {"adaptive", Adaptive}} {
		for _, async := range []bool{false, true} {
			for _, v := range []struct {
				name               string
				writeTimeout       time.Duration
				pipeline, shutdown bool
			}{{name: "late"}, {name: "late-no-write-timeout", writeTimeout: -1}, {name: "pipelined", pipeline: true}, {name: "shutdown", shutdown: true}} {
				name := e.name + map[bool]string{false: "-sync/", true: "-async/"}[async] + v.name
				t.Run(name, func(t *testing.T) {
					marked := make(chan struct{}, 1)
					s := New(Config{Engine: e.eng, AsyncHandlers: async, Workers: 2, Protocol: HTTP1, Addr: "127.0.0.1:0",
						WriteTimeout: v.writeTimeout, SocketSendBuf: 32 << 10, ShutdownTimeout: 20 * time.Second})
					s.GET("/x", func(c *Context) error {
						done := c.Detach()
						sw, st := c.StreamWriter(), c.stream
						go func() {
							_ = sw.WriteHeader(200, nil)
							piece := bytes.Repeat([]byte("x"), 64<<10)
							for range body / len(piece) {
								if _, err := sw.Write(piece); err != nil {
									break
								}
							}
							_ = sw.Close()
							st.CloseWhenSent()
							done()
							marked <- struct{}{}
						}()
						return nil
					})
					ctx, cancel := context.WithCancel(context.Background())
					sdone := make(chan error, 1)
					go func() { sdone <- s.StartWithContext(ctx) }()
					defer cancel()
					for i := 0; s.Addr() == nil; i++ {
						select {
						case err := <-sdone:
							t.Skipf("engine %s did not start here: %v", e.name, err)
						default:
						}
						if i > 600 {
							t.Fatal("no listener")
						}
						time.Sleep(5 * time.Millisecond)
					}
					d := net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
						return rc.Control(func(fd uintptr) {
							_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 32<<10)
						})
					}}
					conn, err := d.Dial("tcp", s.Addr().String())
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = conn.Close() }()
					req := "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"
					if _, err := io.WriteString(conn, req); err != nil {
						t.Fatal(err)
					}
					select {
					case <-marked:
					case <-time.After(20 * time.Second):
						t.Fatal("the handler did not finish")
					}
					// Longer than a sweep period and than the expired mark's second.
					time.Sleep(2500 * time.Millisecond)
					var first []byte
					if v.pipeline {
						first = make([]byte, 4096)
						_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
						if _, err := io.ReadFull(conn, first); err != nil {
							t.Fatal(err)
						}
						if _, err := io.WriteString(conn, req); err != nil {
							t.Fatal(err)
						}
						time.Sleep(500 * time.Millisecond)
					}
					stopped := make(chan struct{})
					if v.shutdown {
						go func() {
							defer close(stopped)
							sctx, scancel := context.WithTimeout(context.Background(), 20*time.Second)
							defer scancel()
							_ = s.Shutdown(sctx)
						}()
						time.Sleep(200 * time.Millisecond)
					}
					_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
					raw, err := io.ReadAll(conn)
					raw = append(first, raw...)
					if err != nil {
						t.Fatalf("not closed cleanly: %v after %d bytes", err, len(raw))
					}
					r, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw)), nil)
					if err != nil {
						t.Fatal(err)
					}
					got, err := io.ReadAll(r.Body)
					if err != nil || len(got) != body {
						t.Errorf("body %d bytes of %d (%v)", len(got), body, err)
					}
					if n := strings.Count(string(raw[:min(len(raw), 4096)]), "HTTP/1.1 "); n != 1 {
						t.Errorf("%d status lines", n)
					}
					if v.shutdown {
						select {
						case <-stopped:
						case <-time.After(30 * time.Second):
							t.Fatal("Shutdown did not return")
						}
					}
				})
			}
		}
	}
}
