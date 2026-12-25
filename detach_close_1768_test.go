package celeris

import (
	"context"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/conn"
)

// celeris#1768, engine-free (conn.ProcessH1, the native HTTP/1 adapter): what a
// finished detached request leaves for the engine, and what it puts on the wire.
// The mark is the idle deadline: math.MinInt64 to close once what is queued has
// been sent (a cut response too), 0 for a connection left alone.
func TestDetachedRequestMarksItsClose1768(t *testing.T) {
	const closeWhenSent, alone = math.MinInt64, int64(0)
	cases := []struct {
		name string
		take bool
		h    func(c *Context, sw *StreamWriter)
		want int64
		// head is what the response ends with, or all of it when exact.
		closeHeads int
	}{
		{"nothing", false, func(*Context, *StreamWriter) {}, closeWhenSent, 1},
		{"stream", true, func(_ *Context, sw *StreamWriter) { _, _ = sw.Write([]byte("x")) }, closeWhenSent, 1},
		{"interim-then-head", true, func(_ *Context, sw *StreamWriter) {
			_ = sw.WriteHeader(103, [][2]string{{"link", "</a.css>"}})
			_ = sw.WriteHeader(200, nil)
		}, closeWhenSent, 1},
		{"cut", true, func(_ *Context, sw *StreamWriter) {
			_ = sw.WriteHeader(200, [][2]string{{"content-length", "10"}})
			_, _ = sw.Write([]byte("hello"))
		}, closeWhenSent, 1},
		// The close after done replaces a deadline the request set, the expired
		// one too (its grace is 1 s; the close after done is not).
		{"expired-by-the-caller", true, func(c *Context, sw *StreamWriter) {
			_, _ = sw.Write([]byte("x"))
			c.SetWSIdleDeadline(1)
		}, closeWhenSent, 1},
		// A whole response whose head is written once Shutdown has begun (the
		// engine's flag, set below before the goroutine writes). It is here,
		// not against a listening server: a Shutdown with nothing else in
		// flight closes a detached connection before its goroutine writes.
		{"head-after-shutdown-began", true, func(_ *Context, sw *StreamWriter) {
			_ = sw.WriteHeader(200, nil)
			_, _ = sw.Write([]byte("x"))
			_ = sw.Close()
		}, closeWhenSent, 1},
		{"upgraded", false, func(*Context, *StreamWriter) {}, alone, 0},
		{"raw", false, func(c *Context, _ *StreamWriter) { c.WSRawWriteFn()([]byte("RAW")) }, alone, 0},
		{"raw-then-writer", true, func(c *Context, sw *StreamWriter) {
			c.WSRawWriteFn()([]byte("RAW"))
			_, _ = sw.Write([]byte("x"))
		}, alone, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var out []byte
			write := func(b []byte) { mu.Lock(); defer mu.Unlock(); out = append(out, b...) }
			read := func() string { mu.Lock(); defer mu.Unlock(); return string(out) }
			state := conn.NewH1State()
			state.RawWriteFn = write
			shutdown := new(atomic.Bool)
			state.Shutdown = shutdown
			state.OnDetach = func() {
				state.UpdateWriteFn(write)
				state.Detached.Store(true)
			}
			returned := make(chan struct{})
			srv := New(Config{})
			srv.GET("/d", func(c *Context) error {
				if tc.name == "upgraded" && !c.UpgradeWebSocket(func([]byte) {}) {
					t.Error("no upgrade")
				}
				done := c.Detach()
				// The handler takes the StreamWriter, as sse.New does: a take on
				// the goroutine stores c.written while Next may still read it.
				var sw *StreamWriter
				if tc.take {
					sw = c.StreamWriter()
				}
				go func() {
					defer close(returned)
					defer done()
					if tc.name == "head-after-shutdown-began" {
						shutdown.Store(true)
					}
					tc.h(c, sw)
				}()
				return nil
			})
			_ = conn.ProcessH1(context.Background(), []byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
			<-returned
			for deadline := time.Now().Add(2 * time.Second); tc.want != alone && state.IdleDeadlineNs.Load() != tc.want && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)
			if got := state.IdleDeadlineNs.Load(); got != tc.want {
				t.Errorf("idle deadline %d, want %d; wire %q", got, tc.want, read())
			}
			got := read()
			if n := strings.Count(got, "connection: close\r\n"); n != tc.closeHeads {
				t.Errorf("%d heads say connection: close, want %d: %q", n, tc.closeHeads, got)
			}
			if head, _, ok := strings.Cut(got, "\r\n\r\n"); ok && strings.HasPrefix(got, "HTTP/1.1 1") &&
				strings.Contains(head, "connection: close") {
				t.Errorf("an interim head says close: %q", got)
			}
			if tc.want == alone && strings.Contains(got, "HTTP/") {
				t.Errorf("an HTTP head on a connection of the request's own: %q", got)
			}

			// What the peer sends next: once the close is marked it is dropped,
			// and before that the connection is closed on it, as before.
			err := conn.ProcessH1(context.Background(), []byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
			switch {
			case tc.name == "upgraded": // delivered to the callback
				if err != nil {
					t.Errorf("bytes for an upgraded connection: %v", err)
				}
			case tc.want == closeWhenSent:
				if err != nil || read() != got {
					t.Errorf("bytes behind a finished request: %v, wire grew to %q", err, read())
				}
			default:
				if err == nil {
					t.Error("bytes on a detached connection that is not closing were accepted")
				}
			}
		})
	}
}
