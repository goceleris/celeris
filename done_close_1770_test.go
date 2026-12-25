package celeris

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/conn"
)

// celeris#1770, engine-free (conn.ProcessH1, the native HTTP/1 adapter): done
// ends a detached request's response (completeDetached), so a Close that comes
// after it, as `defer sw.Close(); defer done()` makes one, does nothing: only
// one of the two writes the end. The release is held in an OnRelease function,
// so that the Close comes after the completion and before the writer is
// refused. Meant for -race: the sleep, and nothing else, puts the Close after
// the completion, so a Close that read the response beside it is reported.
func TestCloseAfterDoneWritesNoSecondEnd1770(t *testing.T) {
	const end = "0\r\n\r\n"
	for _, kind := range []string{"bytes", "flush", "head-only"} {
		t.Run(kind, func(t *testing.T) {
			var mu sync.Mutex
			var out []byte
			write := func(b []byte) { mu.Lock(); defer mu.Unlock(); out = append(out, b...) }
			read := func() string { mu.Lock(); defer mu.Unlock(); return string(out) }
			release := make(chan struct{})
			closed := make(chan error, 1)
			srv := New(Config{})
			srv.GET("/d", func(c *Context) error {
				c.OnRelease(func() {
					select {
					case <-release:
					case <-time.After(5 * time.Second):
					}
				})
				done := c.Detach()
				sw := c.StreamWriter()
				switch kind {
				case "bytes":
					_, _ = sw.Write([]byte("hello"))
				case "flush":
					_ = sw.Flush()
				case "head-only":
					_ = sw.WriteHeader(200, nil)
				}
				go func() {
					done()
					time.Sleep(50 * time.Millisecond)
					closed <- sw.Close()
				}()
				return nil
			})
			state := conn.NewH1State()
			state.OnDetach = func() {
				state.UpdateWriteFn(write)
				state.Detached.Store(true)
			}
			_ = conn.ProcessH1(context.Background(), []byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
			defer close(release)
			select {
			case err := <-closed:
				if err != nil {
					t.Errorf("the Close after done = %v, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the Close after done did not return")
			}
			if got := read(); strings.Count(got, "\r\n"+end) != 1 || !strings.HasSuffix(got, end) {
				t.Errorf("want the response ended once; got %q", got)
			}
		})
	}
}
