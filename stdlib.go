package celeris

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/engine/std"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// maxToHandlerBodySize bounds the request body ToHandler buffers. It is not
// Config.MaxRequestBodySize: ToHandler runs under a net/http server, which has
// no celeris Config to read it from, and the cap has no setting of its own, so
// it stays at 100 MB when that default drops to 4 MiB (v1.6.0).
const maxToHandlerBodySize = maxBodySize

// ToHandler wraps a celeris HandlerFunc as an http.Handler for use with
// net/http routers, middleware, or test infrastructure. The returned handler
// converts the *http.Request into a stream.Stream, invokes the celeris
// handler, and writes the response back via http.ResponseWriter.
//
// The handler's [Context.Context] ends with the request's context
// (r.Context()), on HTTP/1 and HTTP/2: a client that goes away, a stream the
// client resets, or an http.TimeoutHandler above ToHandler cancels it.
//
// An error the handler returns before it has written a response, closed its
// StreamWriter or detached is answered as the celeris server's default error
// handling answers it: an [HTTPError] with its code and message, a binding or
// decode error with 400, [ErrEmptyBody] with 400, anything else with 500, with
// the response headers the handler set before returning it. There is no Server
// here, so no custom error handler ([Server.OnError]) runs. Without Detach, a
// panic before the response has begun is answered 500, and so is an error or
// a panic after only an interim (1xx) head. If the handler of a detached
// Context failed before a final response was sent, the client gets the
// error's status, or 500, with the default error body. After a Close, or
// when that handler succeeded, the client gets an empty 200 if no final
// response was sent.
// An error or a panic aborts a streamed response that has begun and was not
// closed. The written bytes are sent, then ToHandler panics with
// [http.ErrAbortHandler], as [net/http/httputil.ReverseProxy] does. A handler
// above that recovers must panic with that value again, or the client can take
// the response for complete. Without a net/http server around it, ToHandler
// aborts nothing.
//
// A handler that returns nil and has sent nothing is answered with an empty
// 200. It carries the headers the handler set (on a detached Context, those
// set before Detach), except Content-Length, which only a HEAD keeps.
//
// A handler that calls [Context.Detach] is served as the celeris server serves
// it: the returned handler's ServeHTTP does not return until done is called,
// and the Context is released (its OnRelease functions run, and it goes back
// to the pool) only then. Its goroutine writes the response through
// [Context.StreamWriter], which ToHandler supports, while net/http still holds
// the request. A request whose context ends while ServeHTTP waits ends the
// wait the way it does on the router: [Context.Context] is cancelled with it,
// and a function given to [Context.SetWSDetachClose] runs, so a goroutine that
// watches either calls done; ServeHTTP returns once done is called. A done
// that is never called keeps ServeHTTP from returning (celeris#1615):
// http.Server.Close ends the wait that way (it cancels the request's context),
// Shutdown does not (it waits for active requests). The http.Server's
// WriteTimeout still applies to a detached response here (the std engine
// lifts it for a detached stream; under ToHandler the server is yours).
//
// A StreamWriter call made once the request is over (the handler has returned,
// and done was called if it detached) returns [ErrStreamEnded] and sends
// nothing, as on the std engine: net/http's ResponseWriter must not be used
// after ServeHTTP returns. The calls are serialized, and one in progress when
// the request ends is cut by a write deadline in the past. If the
// http.ResponseWriter in front of ToHandler cannot take a deadline (a wrapper
// that does not unwrap to the server's own), such a call is waited for: with
// no WriteTimeout and a client that stays connected and reads nothing,
// ServeHTTP then does not return. Streaming after the request is over is
// misuse; keep WriteTimeout set, or let such wrappers unwrap.
//
// Over HTTP/2 the response leaves out the handler's connection-specific fields
// (RFC 9113 section 8.2.2) and the fields a Connection value names; over HTTP/1
// every field is sent.
//
// This is the reverse of [Adapt] / [AdaptFunc] which wrap net/http handlers
// for use inside celeris.
func ToHandler(h HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := stream.NewStream(1)
		defer s.Release()
		// c.Context() ends with r.Context(): the client leaving, a stream
		// the client reset, an http.TimeoutHandler above this handler, or a
		// Server.Close that closes the connection (celeris#949). The binding
		// is made when the handler first asks for c.Context(), and Release
		// ends it (celeris#889).
		s.BindParentContext(r.Context())

		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}

		hdrs := make([][2]string, 0, len(r.Header)+4)
		hdrs = append(hdrs,
			[2]string{":method", r.Method},
			[2]string{":path", r.RequestURI},
			[2]string{":scheme", scheme},
			[2]string{":authority", r.Host},
		)
		hdrs = std.AppendRequestHeaders(hdrs, r.Header)
		s.Headers = hdrs

		if r.Body != nil && r.Body != http.NoBody {
			// A declared Content-Length over the cap is refused before a byte
			// is read, as the std bridge does for MaxRequestBodySize (the
			// client may never send it). On HTTP/1 the unread body makes the
			// answer say Connection: close, or net/http reads up to 256 KiB
			// of it first; not on HTTP/2, where it would end the connection.
			if r.ContentLength > int64(maxToHandlerBodySize) {
				if r.ProtoMajor == 1 {
					w.Header().Set("Connection", "close")
				}
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, int64(maxToHandlerBodySize)+1))
			_ = r.Body.Close()
			if err != nil {
				http.Error(w, "failed to read body", http.StatusBadRequest)
				return
			}
			if len(body) > maxToHandlerBodySize {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			if len(body) > 0 {
				s.SetRawBody(body)
			}
		}

		s.RemoteAddr = r.RemoteAddr
		s.SetProtoMajor(uint8(r.ProtoMajor))
		s.EndStream = true
		s.SetState(stream.StateHalfClosedRemote)

		rw := &toStdlibResponseWriter{w: w}
		s.ResponseWriter = rw

		c := acquireContext(s)
		c.startTime = time.Now()
		defer func() {
			if rv := recover(); rv != nil {
				rw.failed = true
				// A detached Context's response is its goroutine's: the
				// failure is answered below, if nothing was sent.
				if !c.detached {
					// The handler is over: a writer it left to a goroutine
					// is refused before the 500 is written (toStdlibGuarded.end).
					if g, ok := rw.w.(*toStdlibGuarded); ok { // a plain request: one type test, no call
						g.end(true)
					}
					if !rw.flushed && !chainClosed(c.streamWriter) {
						c.statusCode = 500
						w.WriteHeader(500)
						_, _ = w.Write([]byte("Internal Server Error"))
						rw.flushed = true
					}
				} else {
					c.detachFailed(500, "Internal Server Error")
				}
			}
			// A detached Context is its goroutine's until done is called, as
			// on the router (recoverAndRelease): the release runs its
			// OnRelease functions (middleware/jwt's token and claims and
			// middleware/session's session go back to their pools) and puts
			// the Context back into the pool, so it waits for done, and so
			// does ServeHTTP, because the goroutine writes through w
			// (celeris#1615).
			if c.detached {
				// The handler has returned: from here a done, called already
				// or later, refuses the writers, as on the router
				// (celeris#1770).
				c.handlerReturned()
				<-c.detachDone
				if snap := c.detachSnap; snap != nil && snap.fail != nil {
					rw.answerDetachedFailure(c, snap.fail)
				}
			}
			// Before ServeHTTP returns, every later StreamWriter call is
			// refused, and one in progress is cut (toStdlibGuarded.end): net/http's
			// writer must not be used once ServeHTTP has returned.
			if g, ok := rw.w.(*toStdlibGuarded); ok { // a plain request: one type test, no call
				g.end(true)
				// Only interim (1xx) heads went out: a handler that failed,
				// detached or not, is answered 500, and otherwise the final 200
				// net/http sends at the return carries the headers (celeris#1788).
				if c.finalHeadOwed() {
					if rw.failed {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = w.Write([]byte("Internal Server Error"))
					} else {
						rw.answerNothingSent(c)
					}
				}
				// A handler that failed with its response under way: the
				// request is aborted, as httputil.ReverseProxy aborts one, and
				// only under a server, so that a ResponseRecorder never sees a
				// panic (celeris#1787).
				// (The request's context is read off the stream, which holds
				// it, so that this closure captures no more than it did.)
				if rw.failed && g.open && c.stream.ParentContext().Value(http.ServerContextKey) != nil {
					releaseContext(c)
					g.abort()
				}
			}
			if !rw.flushed {
				rw.answerNothingSent(c)
			}
			releaseContext(c)
		}()

		c.handlers = []HandlerFunc{h}
		err := c.Next()
		if !c.detached {
			// As on the std engine: once the handler has returned, a
			// StreamWriter it left to a goroutine (no Detach) is refused,
			// before the error answer below is written.
			if g, ok := rw.w.(*toStdlibGuarded); ok { // a plain request: one type test, no call
				g.end(true)
			}
		}
		if err != nil {
			rw.failed = true
			// A detached Context's response is its goroutine's: it may be
			// writing it now, so the failure is only recorded, and answered
			// after done if nothing was sent. One a Close ended is whole, and
			// no error is written over it.
			if c.detached {
				c.detachFailed(errorAnswer(err))
			} else if !rw.flushed && !chainClosed(c.streamWriter) {
				// ToHandler has no Server, so no custom error handler: the
				// error is answered as the default error handling answers it,
				// headers set before the error included.
				writeErrorResponse(c, s, err)
			}
		}
	})
}

// toStdlibResponseWriter adapts http.ResponseWriter to stream.ResponseWriter
// for use in ToHandler. It is 24 bytes, as it was before it could stream, and a
// plain request (one that never takes a StreamWriter and never detaches) runs
// its WriteResponse with plain stores, no lock, no defer and no atomic, and its
// end of request is one inlined type test and one test of flushed.
type toStdlibResponseWriter struct {
	// w is net/http's writer, or, once the writer can escape the handler,
	// that writer wrapped in its guard (escape).
	w       http.ResponseWriter
	flushed bool // the response has begun; under the guard once there is one
	failed  bool // the handler returned an error or panicked; ServeHTTP's goroutine only
}

// toStdlibGuarded is the writer of a ToHandler request whose StreamWriter can
// be held by another goroutine. It orders the calls into net/http with each
// other and with the end of the request, as the std engine's guarded writer
// does (internal/engine/std detachedWriter, celeris#1571): net/http's
// ResponseWriter allows neither two calls at once nor any call once ServeHTTP
// has returned. mu is held across each call; over refuses every later
// StreamWriter call with stream.ErrStreamEnded (celeris#1615).
type toStdlibGuarded struct {
	http.ResponseWriter
	mu   sync.Mutex
	over bool
	// open: a StreamWriter began the response (a final head, or body bytes)
	// and no Close ended it (celeris#1787). Under mu.
	open bool
	// closed: a Close came with nothing sent. Under mu.
	closed bool
}

// Unwrap lets http.NewResponseController reach net/http's writer.
func (g *toStdlibGuarded) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// pastWriteDeadline cuts a write a goroutine is parked in (toStdlibGuarded.end).
var pastWriteDeadline = time.Unix(1, 0)

// escape wraps the writer in its guard where it can first be handed to another
// goroutine: when the handler takes its StreamWriter (StreamTaken) or detaches
// (StreamDetachedOn), both on the handler's goroutine, which is ServeHTTP's.
// Idempotent.
func (rw *toStdlibResponseWriter) escape() {
	if _, ok := rw.w.(*toStdlibGuarded); !ok {
		rw.w = &toStdlibGuarded{ResponseWriter: rw.w}
	}
}

// StreamTaken (stream.TakeNotifier) runs when the handler takes its
// StreamWriter, on the handler's goroutine: from here a goroutine may hold the
// writer, so it is guarded.
func (rw *toStdlibResponseWriter) StreamTaken() { rw.escape() }

// toStdlibGuarded.end refuses every later StreamWriter call. ToHandler calls
// it when the handler has returned without Detach (as the std engine's
// handlerReturned), or when a detached handler's done has been called, and
// again before ServeHTTP returns, each time behind a type test of rw.w written
// in ToHandler itself: a writer that never escaped has nothing to refuse, so a
// plain request pays that test and makes no call. rw.flushed is read there
// after the call, which orders a guarded writer's calls before the read.
//
// end sets over. A call in progress then holds mu: with cut it is cut at once,
// as on std, by a write deadline in the past (a call inside net/http at that
// moment is misuse by definition, and ServeHTTP must not wait for a client that
// reads nothing); end then waits for that call to come out of net/http and
// refuses what follows. A writer that cannot take a deadline
// (http.ErrNotSupported) is waited for.
func (g *toStdlibGuarded) end(cut bool) {
	if cut && !g.mu.TryLock() {
		_ = http.NewResponseController(g.ResponseWriter).SetWriteDeadline(pastWriteDeadline)
		g.mu.Lock()
	} else if !cut {
		g.mu.Lock()
	}
	g.over = true
	g.mu.Unlock()
}

// StreamDetachedOn (stream.DetachOnNotifier) runs when the handler detaches.
// The writer is guarded, and, as on the std engine, a function given to
// [Context.SetWSDetachClose] from then on runs when the request's context ends
// (the client went away), so a detached goroutine that watches for it can stop
// and call done (celeris#1615). The stream's context is bound to the request's
// and ends with it; ServeHTTP's release ends it too, after done. Set here, not
// for every request: the hook is a closure, an allocation only a detached
// request pays.
func (rw *toStdlibResponseWriter) StreamDetachedOn(s *stream.Stream) {
	rw.escape()
	ctx := s.Context()
	s.OnWSDetachClose = func(fn func()) { context.AfterFunc(ctx, fn) }
}

func (rw *toStdlibResponseWriter) WriteResponse(s *stream.Stream, status int, headers [][2]string, body []byte) error {
	if g, ok := rw.w.(*toStdlibGuarded); ok {
		// Ordered with the streaming calls of the request (not refused by
		// over: this is the handler's answer, or ToHandler's own).
		return rw.writeResponseGuarded(g, s, status, headers, body)
	}
	h := rw.w.Header()
	if s.ProtoMajor() == 2 {
		std.AddH2ResponseFields(h, headers)
	} else {
		for _, hdr := range headers {
			h.Add(hdr[0], hdr[1])
		}
	}
	if len(headers) > 2 && (len(h["Content-Type"]) > 1 || len(h["Content-Length"]) > 1) {
		std.SetOneOfEach(h, s, headers)
	}
	if len(body) > 0 && h.Get("Content-Length") == "" {
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	// net/http panics on a status outside 100 to 999. A 200 needs no test.
	if status != http.StatusOK {
		status = ctxkit.WireStatus(status)
	}
	rw.w.WriteHeader(status)
	rw.flushed = true
	if len(body) > 0 {
		_, _ = rw.w.Write(body)
	}
	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func (rw *toStdlibResponseWriter) writeResponseGuarded(g *toStdlibGuarded, s *stream.Stream, status int, headers [][2]string, body []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	w := g.ResponseWriter
	h := w.Header()
	if s.ProtoMajor() == 2 {
		std.AddH2ResponseFields(h, headers)
	} else {
		for _, hdr := range headers {
			h.Add(hdr[0], hdr[1])
		}
	}
	if len(headers) > 2 && (len(h["Content-Type"]) > 1 || len(h["Content-Length"]) > 1) {
		std.SetOneOfEach(h, s, headers)
	}
	if len(body) > 0 && h.Get("Content-Length") == "" {
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	if status != http.StatusOK {
		status = ctxkit.WireStatus(status)
	}
	w.WriteHeader(status)
	rw.flushed = true
	if len(body) > 0 {
		_, _ = w.Write(body)
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// WriteHeader, Write, Flush and Close make the writer a stream.Streamer, so
// [Context.StreamWriter] works under ToHandler, a detached goroutine's
// included (celeris#1615). Each holds the guard across its call into net/http
// and returns stream.ErrStreamEnded once the request is over (see end): a
// StreamWriter kept past the handler without Detach, or used after done,
// behaves as on the std engine. Context.StreamWriter guards every writer it
// hands out first (StreamTaken, or StreamDetachedOn for a detached Context),
// so a call on an unguarded writer is refused. net/http ends the response when
// ServeHTTP returns.
func (rw *toStdlibResponseWriter) WriteHeader(s *stream.Stream, status int, headers [][2]string) error {
	g, ok := rw.w.(*toStdlibGuarded)
	if !ok {
		return stream.ErrStreamEnded
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return stream.ErrStreamEnded
	}
	headers = std.StreamHeadFields(status, headers)
	h := g.Header()
	if s.ProtoMajor() == 2 {
		std.AddH2ResponseFields(h, headers)
	} else {
		for _, hdr := range headers {
			h.Add(hdr[0], hdr[1])
		}
	}
	if status != http.StatusOK {
		status = ctxkit.WireStatus(status)
	}
	g.WriteHeader(status)
	rw.flushed = true
	g.open = g.open || status >= 200
	return nil
}

func (rw *toStdlibResponseWriter) Write(_ *stream.Stream, data []byte) error {
	g, ok := rw.w.(*toStdlibGuarded)
	if !ok {
		return stream.ErrStreamEnded
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return stream.ErrStreamEnded
	}
	// A body written without WriteHeader has started the response (200).
	rw.flushed = true
	g.open = true
	_, err := g.Write(data)
	return err
}

func (rw *toStdlibResponseWriter) Flush(_ *stream.Stream) error {
	g, ok := rw.w.(*toStdlibGuarded)
	if !ok {
		return stream.ErrStreamEnded
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return stream.ErrStreamEnded
	}
	g.flush()
	return nil
}

func (g *toStdlibGuarded) flush() {
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
		return
	}
	// A wrapping writer that offers only Unwrap.
	_ = http.NewResponseController(g.ResponseWriter).Flush()
}

// Close flushes what was sent. With nothing sent it sends no head of its own,
// so that the empty 200 carries the Context's headers (answerNothingSent,
// celeris#1788).
func (rw *toStdlibResponseWriter) Close(_ *stream.Stream) error {
	g, ok := rw.w.(*toStdlibGuarded)
	if !ok {
		return stream.ErrStreamEnded
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return stream.ErrStreamEnded
	}
	g.open = false
	if rw.flushed {
		g.flush()
	} else {
		g.closed = true
	}
	return nil
}

// answerDetachedFailure answers a detached request whose handler failed and
// which has sent nothing, once done was called: the default error answer, as
// without Detach. A request a Close ended keeps the empty 200, and one with only
// interim heads is left to the caller's 500. It refuses the later StreamWriter
// calls before it writes. A call still running after done is writing: the
// response is left to it, and cut by ToHandler's end.
//
//go:noinline
func (rw *toStdlibResponseWriter) answerDetachedFailure(c *Context, f *detachFailure) {
	g, ok := rw.w.(*toStdlibGuarded)
	if !ok || c.hijacked || c.upgraded {
		return
	}
	if !g.mu.TryLock() {
		return
	}
	owed := !rw.flushed && !g.closed && !c.finalHeadOwed()
	g.over = g.over || owed
	g.mu.Unlock()
	if owed {
		_ = rw.writeResponseGuarded(g, c.stream, f.code, c.detachedErrorHeaders(), []byte(f.msg))
	}
}

// answerNothingSent puts the headers of a handler that sent nothing into
// net/http's header map (celeris#1788). No status is written: net/http sends
// the empty 200 when ServeHTTP returns, and a handler above ToHandler can still
// answer. Called once every StreamWriter call is refused.
//
//go:noinline
func (rw *toStdlibResponseWriter) answerNothingSent(c *Context) {
	if c.hijacked || c.upgraded {
		return
	}
	s := c.stream
	w := rw.w
	if g, ok := w.(*toStdlibGuarded); ok {
		w = g.ResponseWriter
	}
	head := headRequest(s)
	hdrs := emptyAnswerHeadersOf(c.headHeaders(), head)
	if !head {
		// net/http says "content-length: 0" itself, and a handler above may
		// still write a body.
		hdrs = slices.DeleteFunc(hdrs, func(h [2]string) bool { return h[0] == "content-length" })
	}
	if s.ProtoMajor() == 2 {
		std.AddH2ResponseFields(w.Header(), hdrs)
		return
	}
	for _, hdr := range hdrs {
		w.Header().Add(hdr[0], hdr[1])
	}
}

// abort ends a request whose handler failed after its response began and did
// not Close, so that the body is not taken for a whole one: what was written is
// flushed, then net/http closes an HTTP/1.1 connection without the last chunk
// and resets an HTTP/2 stream (celeris#1787).
//
//go:noinline
func (g *toStdlibGuarded) abort() {
	g.flush()
	panic(http.ErrAbortHandler)
}

var (
	_ stream.TakeNotifier     = (*toStdlibResponseWriter)(nil)
	_ stream.DetachOnNotifier = (*toStdlibResponseWriter)(nil)
)
