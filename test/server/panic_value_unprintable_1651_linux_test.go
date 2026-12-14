//go:build linux

package celeris_test

import (
	"testing"

	"github.com/goceleris/celeris"
)

// unprintable1651 is a panic value whose Error panics with the value itself.
// fmt recovers a panicking Error and prints "%!v(PANIC=Error method: ...)",
// except when printing that second panic value panics again: then fmt
// re-panics. handlePanic formatted the recovered value with fmt.Sprint, so the
// panic left its deferred recover and the runtime ended the process with
// "panic while printing panic value" (celeris#1651).
type unprintable1651 struct{}

func (u *unprintable1651) Error() string { panic(u) }

// TestHandlerPanicValueThatCannotPrint1651: a plain handler, no middleware,
// panics with a value that fmt cannot print. The client must get a 500 and
// the server must serve the next request on the same connection; a panic that
// leaves handlePanic would end the test binary instead. Each engine, sync and
// async handlers (io_uring where the kernel has it).
func TestHandlerPanicValueThatCannotPrint1651(t *testing.T) {
	for _, a := range mw742Arms(t) {
		t.Run(a.name, func(t *testing.T) {
			addr, stop := startKeptServer(t, func() *celeris.Server {
				srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
				srv.GET("/boom", func(*celeris.Context) error { panic(&unprintable1651{}) })
				srv.GET("/ok", func(c *celeris.Context) error { return c.String(200, "ok") })
				return srv
			})
			defer stop()
			conn, br := keptDial(t, addr)
			defer func() { _ = conn.Close() }()
			mw742RoundTrip(t, conn, br, "GET /boom HTTP/1.1\r\nHost: h\r\n\r\n", 500)
			mw742RoundTrip(t, conn, br, "GET /ok HTTP/1.1\r\nHost: h\r\n\r\n", 200)
			t.Logf("UNPRINTABLE1651 arm=%s survived: 500 then 200 on one connection", a.name)
		})
	}
}
