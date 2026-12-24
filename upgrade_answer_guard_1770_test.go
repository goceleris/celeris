package celeris

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/conn"
)

// celeris#1770 with celeris#1766: the empty answer that Close, done and the
// handler's return give a response that never began does not go onto a
// connection that UpgradeWebSocket took and Detach handed over. Without Detach no
// 101 can have been written, so the client still gets the ordinary answer.
// Engine-free: conn.ProcessH1, the native HTTP/1 adapter.
func TestNoAnswerOnAnUpgradedConnection1770(t *testing.T) {
	cases := []struct {
		name     string
		detach   bool
		takeLast bool // take the writer after Detach, not before the upgrade
		closeIt  bool
		flush    bool
		write    bool
		answered bool
	}{
		{name: "detached/close", detach: true, takeLast: true, closeIt: true},
		{name: "detached/done", detach: true, takeLast: true},
		{name: "detached/flush-done", detach: true, takeLast: true, flush: true},
		{name: "detached/write-done", detach: true, takeLast: true, write: true},
		{name: "taken-before-upgrade/done", detach: true},
		{name: "not-detached/close", closeIt: true, answered: true},
		{name: "not-detached/return", answered: true},
	}
	for _, tc := range cases {
		for _, method := range []string{"GET", "HEAD"} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				srv := New(Config{})
				upgraded := false
				h := func(c *Context) error {
					var sw *StreamWriter
					if !tc.takeLast {
						sw = c.StreamWriter()
					}
					upgraded = c.UpgradeWebSocket(func([]byte) {})
					var done func()
					if tc.detach {
						done = c.Detach()
					}
					if tc.takeLast {
						sw = c.StreamWriter()
					}
					if tc.flush {
						if err := sw.Flush(); err != nil {
							return err
						}
					}
					if tc.write {
						if _, err := sw.Write([]byte("x")); err != nil {
							return err
						}
					}
					if tc.closeIt {
						if err := sw.Close(); err != nil {
							return err
						}
					}
					if done != nil {
						done()
					}
					return nil
				}
				srv.GET("/u", h)
				srv.HEAD("/u", h)
				state := conn.NewH1State()
				var out []byte
				write := func(b []byte) { out = append(out, b...) }
				// As an engine's OnDetach does: the response adapter moves to the
				// detached side of its connection.
				state.OnDetach = func() { state.UpdateWriteFn(write) }
				// A detached connection may ask to be closed; only the bytes matter here.
				_ = conn.ProcessH1(context.Background(), []byte(method+" /u HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
				if !upgraded {
					t.Fatal("UpgradeWebSocket refused: the case shows nothing")
				}
				time.Sleep(20 * time.Millisecond) // the completion after done runs on its own goroutine
				if strings.HasSuffix(string(out), "\r\n0\r\n\r\n") {
					t.Errorf("a last chunk on the upgraded connection: %q", out)
				}
				if got := strings.Contains(string(out), "HTTP/1.1 "); got != tc.answered {
					t.Errorf("an HTTP answer on the connection: %v, want %v; bytes %q", got, tc.answered, out)
				}
			})
		}
	}
}
