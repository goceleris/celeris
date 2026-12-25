package celeris

import (
	"context"
	"strings"
	"testing"

	"github.com/goceleris/celeris/internal/conn"
)

// A panic in the Server.Pre chain leaves no Context marked as being in it: the
// mark is cleared where the panic is recovered, and the connection's next
// request runs on the same Context.
func TestPanicInPreLeavesNoMark(t *testing.T) {
	var first, second *Context
	srv := New(Config{})
	srv.Pre(func(c *Context) error {
		if !c.preRouting {
			t.Error("the Pre chain runs unmarked")
		}
		if c.Path() == "/panic" {
			first = c
			panic("in Pre")
		}
		return c.Next()
	})
	srv.GET("/ok", func(c *Context) error {
		second = c
		return c.String(200, "marked=%t", c.preRouting)
	})
	state := conn.NewH1State()
	var out []byte
	write := func(b []byte) { out = append(out, b...) }
	send := func(path string) {
		_ = conn.ProcessH1(context.Background(), []byte("GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
	}
	send("/panic")
	if first == nil || first.preRouting {
		t.Fatalf("after a panic in Pre the Context is missing or still marked (seen: %v)", first != nil)
	}
	out = out[:0]
	send("/ok")
	if second != first {
		t.Fatalf("the next request ran on another Context (%p, %p): the check above says nothing about reuse", first, second)
	}
	if !strings.HasSuffix(string(out), "marked=false") {
		t.Fatalf("the handler after a panic in Pre answered %q", out)
	}
}
