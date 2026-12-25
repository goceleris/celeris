//go:build linux

package celeris

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/adaptive"
)

// celeris#1801 across an adaptive switch: a detached connection stays on the
// engine that owns it. A Shutdown after the switch hands its budget to both
// engines, and each waits for its own connections. Needs io_uring (and is
// skipped without it; a skip is not a pass).
func TestShutdownAfterAdaptiveSwitchWaitsForDetached1801(t *testing.T) {
	wdSkipUnlessIOUring(t)
	for _, async := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "async"}[async], func(t *testing.T) {
			release := make(chan struct{})
			started := make(chan struct{}, 4)
			addr, s := wdStartNative(t, Adaptive, Config{AsyncHandlers: async}, func(s *Server) {
				// Async() in the async cell: with AsyncHandlers alone the first
				// request runs inline on the loop.
				x := s.GET("/x", func(c *Context) error {
					done := c.Detach()
					sw := c.StreamWriter()
					go func() {
						defer done()
						_, _ = sw.Write([]byte("one"))
						started <- struct{}{}
						<-release
						_, _ = sw.Write([]byte("two"))
					}()
					return nil
				})
				if async {
					x.Async()
				}
			})
			ae, ok := (*s.engineRef.Load()).(*adaptive.Engine)
			if !ok {
				t.Fatalf("the engine is %T, want *adaptive.Engine", *s.engineRef.Load())
			}
			request := func() net.Conn {
				conn, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				if _, err := io.WriteString(conn, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				select {
				case <-started:
				case <-time.After(10 * time.Second):
					t.Fatal("the handler did not start")
				}
				return conn
			}
			// One connection on each engine.
			first := request()
			before := ae.ActiveEngine().Type()
			ae.ForceSwitch()
			if ae.ActiveEngine().Type() == before {
				t.Skipf("the forced switch left %v active", before)
			}
			second := request()

			done := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				done <- s.Shutdown(ctx)
			}()
			select {
			case err := <-done:
				t.Fatalf("Shutdown returned before done: %v", err)
			case <-time.After(900 * time.Millisecond):
			}
			close(release)
			for i, conn := range []net.Conn{first, second} {
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				got, err := io.ReadAll(conn)
				if err != nil {
					t.Errorf("conn %d: %v; got %q", i, err, got)
				}
				if g := string(got); !strings.Contains(g, "one") || !strings.Contains(g, "two") || !strings.HasSuffix(g, "0\r\n\r\n") {
					t.Errorf("conn %d: incomplete response %q", i, g)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Shutdown: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Shutdown did not return")
			}
		})
	}
}
