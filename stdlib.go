package celeris

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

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
// An error the handler returns before it has written a response is answered as
// the celeris server's default error handling answers it: an [HTTPError] with
// its code and message, a binding or decode error with 400, [ErrEmptyBody] with
// 400, anything else with 500, with the response headers the handler set before
// returning it. There is no Server here, so no custom error handler
// ([Server.OnError]) runs. A panic is answered 500 as before.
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
// A StreamWriter call made once the request is over (the handler returned
// without Detach, or done was called) returns [ErrStreamEnded] and sends
// nothing, as on the std engine: net/http's ResponseWriter must not be used
// after ServeHTTP returns. The calls are serialized, and one in progress when
// the request ends is cut by a write deadline in the past. If the
// http.ResponseWriter in front of ToHandler cannot take a deadline (a wrapper
// that does not unwrap to the server's own), such a call is waited for: with no
// WriteTimeout and a client that stays connected and reads nothing, ServeHTTP
// then does not return. Streaming after the request is over is misuse; keep
// WriteTimeout set, or let such wrappers unwrap.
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

		rw := &toStdlibResponseWriter{w: w, s: s}
		s.ResponseWriter = rw

		c := acquireContext(s)
		c.startTime = time.Now()
		defer func() {
			if rv := recover(); rv != nil {
				// A detached Context's response is its goroutine's.
				if !c.detached {
					// The handler is over: a writer it left to a goroutine
					// is refused before the 500 is written (rw.end).
					rw.end(true)
					if !rw.started() {
						c.statusCode = 500
						w.WriteHeader(500)
						_, _ = w.Write([]byte("Internal Server Error"))
					}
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
				<-c.detachDone
			}
			// Before ServeHTTP returns, every later StreamWriter call is
			// refused, and one in progress is cut (rw.end): net/http's
			// writer must not be used once ServeHTTP has returned.
			rw.end(true)
			releaseContext(c)
		}()

		c.handlers = []HandlerFunc{h}
		err := c.Next()
		if !c.detached {
			// As on the std engine: once the handler has returned, a
			// StreamWriter it left to a goroutine (no Detach) is refused,
			// before the error answer below is written.
			rw.end(true)
		}
		if err != nil {
			// A detached Context's response is its goroutine's: it may be
			// writing it now.
			if !c.detached && !rw.started() {
				// ToHandler has no Server, so no custom error handler: the
				// error is answered as the default error handling answers it,
				// headers set before the error included.
				writeErrorResponse(c, s, err)
			}
		}
	})
}

// toStdlibResponseWriter adapts http.ResponseWriter to stream.ResponseWriter
// for use in ToHandler. It is 32 bytes, and a plain request (one that never
// takes a StreamWriter and never detaches) touches no atomic and no lock in it:
// g is nil, or toStdlibStarted once the response is written, set with plain
// stores on ServeHTTP's own goroutine.
type toStdlibResponseWriter struct {
	w http.ResponseWriter
	s *stream.Stream // for StreamDetached
	// g is set where the writer can first escape the handler: when the
	// handler takes a StreamWriter (StreamTaken) or detaches
	// (StreamDetached), both on the handler's goroutine, which is ServeHTTP's.
	// Only then can a call come from another goroutine, so only then is there
	// something for the end of the request to refuse (celeris#1615).
	g *toStdlibGuard
}

// toStdlibGuard orders the StreamWriter calls of a ToHandler request with each
// other and with the end of the request, as the std engine's guarded writer
// does (internal/engine/std detachedWriter, celeris#1571). net/http's
// ResponseWriter allows neither two calls at once nor any call once ServeHTTP
// has returned: a StreamWriter that a goroutine kept without Detach, or a call
// after done, would otherwise write into a response net/http has finished.
// mu is held across each call into net/http; over refuses every later call
// with stream.ErrStreamEnded; started (under mu) is whether the response has
// begun.
type toStdlibGuard struct {
	mu      sync.Mutex
	over    bool
	started bool
}

// toStdlibStarted is g for a request that wrote its response and has no
// guard: a shared sentinel, never locked, never changed.
var toStdlibStarted = &toStdlibGuard{started: true}

// pastWriteDeadline cuts a write a goroutine is parked in (rw.end).
var pastWriteDeadline = time.Unix(1, 0)

// guarded returns the request's guard, or nil when the writer never escaped.
func (rw *toStdlibResponseWriter) guarded() *toStdlibGuard {
	if g := rw.g; g != nil && g != toStdlibStarted {
		return g
	}
	return nil
}

// escape gives the writer its guard, at the point where it can first be
// handed to another goroutine (StreamTaken, StreamDetached). Idempotent.
func (rw *toStdlibResponseWriter) escape() {
	if rw.guarded() == nil {
		rw.g = &toStdlibGuard{started: rw.g == toStdlibStarted}
	}
}

// StreamTaken (stream.TakeNotifier) runs when the handler takes its
// StreamWriter, on the handler's goroutine: from here a goroutine may hold the
// writer, so it is guarded.
func (rw *toStdlibResponseWriter) StreamTaken() { rw.escape() }

// started reports whether the response has begun. Called on ServeHTTP's
// goroutine; for a guarded writer, after end, so the goroutine's calls are
// ordered before it by the guard's mutex.
func (rw *toStdlibResponseWriter) started() bool {
	g := rw.g
	if g == nil {
		return false
	}
	if g == toStdlibStarted {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.started
}

// end refuses every later StreamWriter call. It runs when the handler has
// returned without Detach (as the std engine's handlerReturned), or when a
// detached handler's done has been called, and again before ServeHTTP
// returns. A writer that never escaped has nothing to refuse, and end returns
// at once. A call in progress then holds mu: with cut it is cut at once, as on
// std, by a write deadline in the past (a call inside net/http at that moment
// is misuse by definition, and ServeHTTP must not wait for a client that reads
// nothing); end then waits for that call to come out of net/http and refuses
// what follows. A writer that cannot take a deadline (http.ErrNotSupported) is
// waited for.
func (rw *toStdlibResponseWriter) end(cut bool) {
	g := rw.guarded()
	if g == nil {
		return
	}
	if cut && !g.mu.TryLock() {
		_ = http.NewResponseController(rw.w).SetWriteDeadline(pastWriteDeadline)
		g.mu.Lock()
	} else if !cut {
		g.mu.Lock()
	}
	g.over = true
	g.mu.Unlock()
}

// StreamDetached (stream.DetachNotifier) runs when the handler detaches. As on
// the std engine, a function given to [Context.SetWSDetachClose] from then on
// runs when the request's context ends (the client went away), so a detached
// goroutine that watches for it can stop and call done (celeris#1615). The
// stream's context is bound to the request's and ends with it; ServeHTTP's
// release ends it too, after done. Set here, not for every request: the hook
// is a closure, an allocation only a detached request pays.
func (rw *toStdlibResponseWriter) StreamDetached() {
	rw.escape()
	ctx := rw.s.Context()
	rw.s.OnWSDetachClose = func(fn func()) { context.AfterFunc(ctx, fn) }
}

func (rw *toStdlibResponseWriter) WriteResponse(_ *stream.Stream, status int, headers [][2]string, body []byte) error {
	// Ordered with the streaming calls of the request, if its writer escaped.
	// A plain request (the usual one) takes no lock and marks the response
	// started with a plain store.
	if g := rw.guarded(); g != nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.started = true
	} else {
		rw.g = toStdlibStarted
	}
	h := rw.w.Header()
	for _, hdr := range headers {
		h.Add(hdr[0], hdr[1])
	}
	if len(body) > 0 && h.Get("Content-Length") == "" {
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	rw.w.WriteHeader(status)
	if len(body) > 0 {
		_, _ = rw.w.Write(body)
	}
	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// WriteHeader, Write, Flush and Close make the writer a stream.Streamer, so
// [Context.StreamWriter] works under ToHandler, a detached goroutine's
// included (celeris#1615). Each holds the guard across its call into net/http
// and returns stream.ErrStreamEnded once the request is over (see end): a
// StreamWriter kept past the handler without Detach, or used after done,
// behaves as on the std engine. Close flushes; net/http ends the response when
// ServeHTTP returns.
func (rw *toStdlibResponseWriter) WriteHeader(_ *stream.Stream, status int, headers [][2]string) error {
	g := rw.streamGuard()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return stream.ErrStreamEnded
	}
	h := rw.w.Header()
	for _, hdr := range headers {
		h.Add(hdr[0], hdr[1])
	}
	rw.w.WriteHeader(status)
	g.started = true
	return nil
}

func (rw *toStdlibResponseWriter) Write(_ *stream.Stream, data []byte) error {
	g := rw.streamGuard()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return stream.ErrStreamEnded
	}
	// A body written without WriteHeader has started the response (200).
	g.started = true
	_, err := rw.w.Write(data)
	return err
}

func (rw *toStdlibResponseWriter) Flush(_ *stream.Stream) error {
	g := rw.streamGuard()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return stream.ErrStreamEnded
	}
	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
		return nil
	}
	// A wrapping writer that offers only Unwrap.
	_ = http.NewResponseController(rw.w).Flush()
	return nil
}

func (rw *toStdlibResponseWriter) Close(s *stream.Stream) error { return rw.Flush(s) }

// toStdlibUnguarded refuses the streaming calls of a writer that never went
// through StreamTaken or StreamDetached (a Context that is not this request's
// any more): shared, never changed.
var toStdlibUnguarded = &toStdlibGuard{over: true}

// streamGuard is the guard a streaming call takes. Context.StreamWriter gives
// every writer it hands out its guard first (StreamTaken, or StreamDetached
// for a detached Context), so a call without one is refused.
func (rw *toStdlibResponseWriter) streamGuard() *toStdlibGuard {
	if g := rw.guarded(); g != nil {
		return g
	}
	return toStdlibUnguarded
}

var _ stream.TakeNotifier = (*toStdlibResponseWriter)(nil)
