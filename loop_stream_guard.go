package celeris

import (
	"log/slog"
	"strings"
	"sync"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/testhooks"
)

func init() {
	ctxkit.RefuseLoopStream = func(c any, what string) error {
		return c.(*Context).refuseLoopStream(what)
	}
	testhooks.LoopStreamWarnEntries = loopStreamWarnEntries
}

// loopStreamWarnKey names a route of one logger: the Warn of refuseLoopStream
// is given once for each.
type loopStreamWarnKey struct {
	logger *slog.Logger
	route  string
}

// loopStreamWarned holds the keys already warned about. It grows by one entry
// for each route that has been refused, per logger, so it is bounded by the
// routes (their patterns) and the three sentinel chains. The key is never a
// request path and never anything a client chooses: on a sentinel chain
// (unmatched, method not allowed, options) even the method is the client's
// token, so the key is the sentinel alone.
var loopStreamWarned sync.Map

// loopStreamWarnEntries counts the keys held for logger (for the tests).
func loopStreamWarnEntries(logger *slog.Logger) int {
	n := 0
	loopStreamWarned.Range(func(k, _ any) bool {
		if k.(loopStreamWarnKey).logger == logger {
			n++
		}
		return true
	})
	return n
}

// refuseLoopStream is the guard of middleware that run a long-lived stream in
// the handler (what names it, as "SSE stream"). On HTTP/2 on the native engines
// no OnDetach hook hands the stream to a goroutine, so the handler runs until
// the stream ends, and when the processor runs it inline that is the event loop
// thread: every other connection of the loop waits for the stream's whole life,
// and nothing the stream writes leaves before it ends. Such a stream is refused
// here, before anything of it is written, with a 500 and one Warn for the route
// that says to mark it Async. It returns nil for everything else: HTTP/1 (the
// hook exists), the std engine (no loop), and an HTTP/2 stream the processor
// runs on the worker pool (a route marked Async, a route whose own handler is
// sse.New's, or a connection over its outbound budget), where the handler has a
// goroutine of its own.
//
// The test reads the stream's response writer, which the processor sets to the
// inline writer only for an inline handler: nothing is stored on the stream or
// done for a request that is not refused.
func (c *Context) refuseLoopStream(what string) error {
	if c.stream == nil || c.stream.OnDetach != nil {
		return nil
	}
	w, ok := c.stream.ResponseWriter.(stream.EventLoopRun)
	if !ok {
		return nil
	}
	// A matched route has a registered method and its pattern. On a sentinel
	// chain ("<unmatched>" and the like) the method is whatever token the client
	// sent, so it is neither in the key nor in the message.
	route := c.method + " " + c.fullPath
	if strings.HasPrefix(c.fullPath, "<") {
		route = c.fullPath
	}
	msg := what + " over HTTP/2 refused on route " + route +
		": it would hold an event loop for as long as it lasts; mark the route .Async()"
	logger := w.EventLoopLogger()
	if logger == nil {
		logger = slog.Default()
	}
	if _, seen := loopStreamWarned.LoadOrStore(loopStreamWarnKey{logger: logger, route: route}, struct{}{}); !seen {
		logger.Warn(msg, "route", route)
	}
	return NewHTTPError(500, msg)
}
