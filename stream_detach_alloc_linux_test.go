//go:build linux

package celeris

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// BenchmarkDetachAllocs measures what a connection that detaches and never
// asks about its unsent bytes costs on the native engines (every WebSocket and
// SSE connection is one): the allocations per connection, process-wide, for a
// request whose handler takes the StreamWriter, detaches, answers and ends.
// Run it on the base and on a tree with StreamWriter.Unsent and WaitDrain: the
// allocs/op must be equal, as the wait state is made by the first WaitDrain
// and by nothing before it.
//
//	go test -run '^$' -bench BenchmarkDetachAllocs -benchtime 3000x -count 5 .
func BenchmarkDetachAllocs(b *testing.B) {
	for _, e := range []EngineType{Epoll, IOUring} {
		b.Run(e.String(), func(b *testing.B) {
			addr := benchDetachServer(b, e)
			req := []byte("GET /d HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				nc, err := net.Dial("tcp", addr)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := nc.Write(req); err != nil {
					b.Fatal(err)
				}
				// The stream is detached, so the server keeps the connection: read
				// to the last chunk, then close.
				var buf [512]byte
				for tail := ""; !strings.HasSuffix(tail, "0\r\n\r\n"); {
					n, err := nc.Read(buf[:])
					if err != nil {
						b.Fatal(err)
					}
					tail = (tail + string(buf[:n]))
					if len(tail) > 16 {
						tail = tail[len(tail)-16:]
					}
				}
				_ = nc.Close()
			}
		})
	}
}

func benchDetachServer(b *testing.B, e EngineType) string {
	b.Helper()
	s := New(Config{Engine: e, Addr: "127.0.0.1:0", Workers: 2})
	s.GET("/d", func(c *Context) error {
		sw := c.StreamWriter()
		done := c.Detach()
		defer done()
		if err := sw.WriteHeader(200, [][2]string{{"connection", "close"}}); err != nil {
			return err
		}
		return sw.Close()
	})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	failed := make(chan error, 1)
	go func() {
		defer close(stopped)
		if err := s.StartWithContext(ctx); err != nil {
			failed <- err
		}
	}()
	b.Cleanup(func() {
		cancel()
		<-stopped
	})
	for range 1500 {
		select {
		case err := <-failed:
			b.Skipf("%v did not start: %v", e, err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), time.Second); err == nil {
				_ = c.Close()
				return a.String()
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	b.Fatalf("%v: no listener", e)
	return ""
}
