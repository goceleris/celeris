//go:build linux

package celeris_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/recovery"
)

// celeris#1768: taking the StreamWriter on the goroutine of a detached request
// is documented use, and it happens while the handler goroutine is still on its
// way out through the middleware chain, which reads the Context after each Next
// (and a logging middleware reads IsWritten and BytesWritten). Run with -race.
// On the goroutine, after the take, the Context answers as it always has:
// IsWritten, BytesWritten, and ErrResponseWritten from a response method.
func TestDetachedTakeRacesNothing1768(t *testing.T) {
	for _, e := range []struct {
		name string
		eng  celeris.EngineType
	}{{"epoll", celeris.Epoll}, {"iouring", celeris.IOUring}, {"adaptive", celeris.Adaptive}} {
		for _, async := range []bool{false, true} {
			t.Run(e.name+map[bool]string{false: "-sync", true: "-async"}[async], func(t *testing.T) {
				type seen struct {
					written bool
					bytes   int
					blob    error
				}
				answers := make(chan seen, 64)
				s := celeris.New(celeris.Config{Engine: e.eng, AsyncHandlers: async, Workers: 2, Protocol: celeris.HTTP1,
					Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second})
				s.Use(recovery.New())
				// Two middlewares that the handler returns through, the first
				// as a logger reads the response, the second only passing on.
				s.Use(func(c *celeris.Context) error {
					err := c.Next()
					_, _ = c.IsWritten(), c.BytesWritten()
					return err
				})
				s.Use(func(c *celeris.Context) error { return c.Next() })
				route := func(path string, end func() error) {
					s.GET(path, func(c *celeris.Context) error {
						done := c.Detach()
						go func() {
							defer done()
							sw := c.StreamWriter()
							_, _ = sw.Write([]byte("hi"))
							answers <- seen{c.IsWritten(), c.BytesWritten(), c.Blob(200, "text/plain", []byte("x"))}
							_ = sw.Close()
						}()
						return end()
					})
				}
				route("/returns", func() error { return nil })
				route("/fails", func() error { return errors.New("after detach 1768") })
				route("/panics", func() error { panic("after detach 1768") })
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
				for range 5 {
					for _, path := range []string{"/returns", "/fails", "/panics"} {
						conn, err := net.Dial("tcp", s.Addr().String())
						if err != nil {
							t.Fatal(err)
						}
						_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
						if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
							t.Fatal(err)
						}
						// A response of a request that failed may be cut.
						if r, err := http.ReadResponse(bufio.NewReader(conn), nil); err == nil {
							_, _ = io.ReadAll(r.Body)
						}
						_ = conn.Close()
						select {
						case got := <-answers:
							if !got.written || got.bytes != 2 || !errors.Is(got.blob, celeris.ErrResponseWritten) {
								t.Errorf("%s: after the take IsWritten=%v BytesWritten=%d Blob=%v, want true, 2, ErrResponseWritten",
									path, got.written, got.bytes, got.blob)
							}
						case <-time.After(10 * time.Second):
							t.Fatalf("%s: the goroutine did not answer", path)
						}
					}
				}
			})
		}
	}
}
