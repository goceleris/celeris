//go:build linux

package celeris

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/adaptive"
)

// celeris#1768 across an adaptive switch: a detached connection stays on the
// engine that owns it, and that engine still closes it once done has been called,
// whether the switch came before done or after it. Needs io_uring (and is
// skipped without it; a skip is not a pass).
func TestDetachedCloseAcrossAdaptiveSwitch1768(t *testing.T) {
	wdSkipUnlessIOUring(t)
	for _, async := range []bool{false, true} {
		t.Run(map[bool]string{false: "sync", true: "async"}[async], func(t *testing.T) {
			release := make(chan struct{})
			started := make(chan struct{}, 4)
			addr, s := wdStartNative(t, Adaptive, Config{AsyncHandlers: async}, func(s *Server) {
				s.GET("/x", func(c *Context) error {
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
			})
			ae, ok := (*s.engineRef.Load()).(*adaptive.Engine)
			if !ok {
				t.Fatalf("the engine is %T, want *adaptive.Engine", *s.engineRef.Load())
			}
			for round := range 2 {
				conn, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				before := ae.ActiveEngine().Type()
				if _, err := io.WriteString(conn, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				select {
				case <-started:
				case <-time.After(10 * time.Second):
					t.Fatal("the handler did not start")
				}
				ae.ForceSwitch()
				if ae.ActiveEngine().Type() == before {
					t.Skipf("round %d: the forced switch left %v active", round, before)
				}
				time.Sleep(300 * time.Millisecond)
				release <- struct{}{}
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				got, err := io.ReadAll(conn)
				if err != nil {
					t.Fatalf("round %d (owned by %v): not closed cleanly after done: %v; got %q", round, before, err, got)
				}
				if g := string(got); !strings.Contains(g, "one") || !strings.Contains(g, "two") || !strings.HasSuffix(g, "0\r\n\r\n") {
					t.Fatalf("round %d: incomplete response %q", round, g)
				}
			}
		})
	}
}
