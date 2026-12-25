package celeris

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#1770, engine-free (conn.ProcessH1, the native HTTP/1 adapter): a
// detached request's response that began and was not closed is completed once the
// handler has returned and done was called, and one that is cut is not ended: the
// connection is closed once its queued bytes have been sent (the idle deadline
// the engines sweep holds the close-when-sent mark).
func TestDoneCompletesABegunResponse1770(t *testing.T) {
	const whole, cut = "whole", "cut"
	cases := []struct {
		kind, want, tail string
	}{
		{"bytes", whole, "\r\n\r\n5\r\nhello\r\n0\r\n\r\n"},
		{"implicit", whole, "\r\n\r\n5\r\nhello\r\n0\r\n\r\n"},
		{"flush", whole, "\r\n\r\n0\r\n\r\n"},
		{"empty-write", whole, "\r\n\r\n0\r\n\r\n"},
		{"head-only", whole, "\r\n\r\n0\r\n\r\n"},
		{"interim", whole, "content-length: 0\r\nconnection: close\r\n\r\n"},
		{"closed", whole, "\r\n\r\n5\r\nhello\r\n0\r\n\r\n"},
		{"short", cut, "\r\n\r\n5\r\nhello\r\n"},
		{"handler-error", cut, "\r\n\r\n5\r\nhello\r\n"},
		{"handler-panic", cut, "\r\n\r\n5\r\nhello\r\n"},
		{"goroutine-panic", cut, "\r\n\r\n5\r\nhello\r\n"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			srv := New(Config{})
			srv.GET("/d", func(c *Context) error {
				done := c.Detach()
				run := func() {
					defer done()
					sw := c.StreamWriter()
					switch tc.kind {
					case "implicit":
						_, _ = sw.Write([]byte("hello"))
						return
					case "flush":
						_ = sw.Flush()
						return
					case "empty-write":
						_, _ = sw.Write(nil)
						return
					case "head-only":
						_ = sw.WriteHeader(200, nil)
						return
					case "interim":
						_ = sw.WriteHeader(103, [][2]string{{"link", "</a.css>"}})
						return
					case "short":
						_ = sw.WriteHeader(200, [][2]string{{"content-length", "10"}})
					default:
						_ = sw.WriteHeader(200, nil)
					}
					_, _ = sw.Write([]byte("hello"))
					switch tc.kind {
					case "closed":
						_ = sw.Close()
					case "handler-panic", "goroutine-panic":
						panic("boom1770")
					}
				}
				switch tc.kind {
				case "handler-error":
					run() // done runs before the router sees the error
					return errors.New("late1770")
				case "goroutine-panic":
					finished := make(chan struct{})
					go func() {
						defer close(finished)
						defer func() { _ = recover() }()
						run()
					}()
					<-finished
					return nil
				}
				run()
				return nil
			})
			var mu sync.Mutex
			var out []byte
			write := func(b []byte) { mu.Lock(); defer mu.Unlock(); out = append(out, b...) }
			read := func() string { mu.Lock(); defer mu.Unlock(); return string(out) }
			state := conn.NewH1State()
			state.OnDetach = func() {
				state.UpdateWriteFn(write)
				state.Detached.Store(true)
			}
			_ = conn.ProcessH1(context.Background(), []byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
			// The completion runs on the goroutine that waits for done.
			ended := func() bool {
				s := read()
				return state.IdleDeadlineNs.Load() != 0 || strings.HasSuffix(s, "0\r\n\r\n") || strings.HasSuffix(s, "close\r\n\r\n")
			}
			for deadline := time.Now().Add(2 * time.Second); !ended() && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			}
			time.Sleep(20 * time.Millisecond)
			deadline := state.IdleDeadlineNs.Load()
			got, marked := read(), deadline == stream.IdleDeadlineCloseWhenSent
			// Whole or cut, a finished detached request is closed once what is
			// queued has been sent (celeris#1768); an expired deadline would
			// drop queued bytes after a second.
			if !marked {
				t.Errorf("idle deadline %d, want the close-when-sent mark", deadline)
			}
			outcome := "waiting"
			switch {
			case strings.HasSuffix(got, "0\r\n\r\n") || strings.HasSuffix(got, "close\r\n\r\n"):
				outcome = whole
			case marked:
				outcome = cut
			}
			t.Logf("DONERIG %s: %s %q", tc.kind, outcome, got)
			if outcome != tc.want || !strings.HasSuffix(got, tc.tail) {
				t.Errorf("outcome %s, want %s with the bytes ending %q; got %q", outcome, tc.want, tc.tail, got)
			}
		})
	}
}
