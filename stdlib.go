package celeris

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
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
					if !s.GetHeadersSent() {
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
			if !c.detached && !s.GetHeadersSent() {
				// ToHandler has no Server, so no custom error handler: the
				// error is answered as the default error handling answers it,
				// headers set before the error included.
				writeErrorResponse(c, s, err)
			}
		}
	})
}

// toStdlibResponseWriter adapts http.ResponseWriter to stream.ResponseWriter
// for use in ToHandler. It stays 32 bytes: whether the response has started is
// the stream's headers-sent flag, and the guard of its streaming calls is
// allocated only when one is made.
type toStdlibResponseWriter struct {
	w http.ResponseWriter
	s *stream.Stream // for StreamDetached
	g atomic.Pointer[toStdlibGuard]
}

// toStdlibGuard orders the StreamWriter calls of a ToHandler request with each
// other and with the end of the request, as the std engine's guarded writer
// does (internal/engine/std detachedWriter, celeris#1571). net/http's
// ResponseWriter allows neither two calls at once nor any call once ServeHTTP
// has returned: a StreamWriter that a goroutine kept without Detach, or a call
// after done, would otherwise write into a response net/http has finished.
// mu is held across each call into net/http; over refuses every later call
// with stream.ErrStreamEnded (celeris#1615).
type toStdlibGuard struct {
	mu   sync.Mutex
	over bool
}

// toStdlibEnded is the guard of a request that ended before any StreamWriter
// call: shared, immutable, and over.
var toStdlibEnded = &toStdlibGuard{over: true}

// pastWriteDeadline cuts a write a goroutine is parked in (rw.end).
var pastWriteDeadline = time.Unix(1, 0)

// guard returns the request's guard, making it on the first streaming call.
func (rw *toStdlibResponseWriter) guard() *toStdlibGuard {
	if g := rw.g.Load(); g != nil {
		return g
	}
	g := &toStdlibGuard{}
	if rw.g.CompareAndSwap(nil, g) {
		return g
	}
	return rw.g.Load()
}

// end refuses every later StreamWriter call. It runs when the handler has
// returned without detaching (as the std engine's handlerReturned), or when a
// detached handler's done has been called, and again before ServeHTTP
// returns. A call in progress then holds mu: with cut it is cut at once, as on
// std, by a write deadline in the past (a call inside net/http at that moment
// is misuse by definition, and ServeHTTP must not wait for a client that reads
// nothing); end then waits for that call to come out of net/http and refuses
// what follows. A writer that cannot take a deadline (http.ErrNotSupported) is
// waited for. A request that made no streaming call gets the shared ended
// guard and allocates nothing.
func (rw *toStdlibResponseWriter) end(cut bool) {
	g := rw.g.Load()
	if g == nil {
		if rw.g.CompareAndSwap(nil, toStdlibEnded) {
			return
		}
		g = rw.g.Load()
	}
	if g == toStdlibEnded {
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
	ctx := rw.s.Context()
	rw.s.OnWSDetachClose = func(fn func()) { context.AfterFunc(ctx, fn) }
}

func (rw *toStdlibResponseWriter) WriteResponse(s *stream.Stream, status int, headers [][2]string, body []byte) error {
	// Ordered with the streaming calls of the request, if it made any. A
	// request that made none (the usual one) takes no lock.
	if g := rw.g.Load(); g != nil && g != toStdlibEnded {
		g.mu.Lock()
		defer g.mu.Unlock()
	}
	h := rw.w.Header()
	for _, hdr := range headers {
		h.Add(hdr[0], hdr[1])
	}
	if len(body) > 0 && h.Get("Content-Length") == "" {
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	rw.w.WriteHeader(status)
	s.SetHeadersSent()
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
func (rw *toStdlibResponseWriter) WriteHeader(s *stream.Stream, status int, headers [][2]string) error {
	g := rw.guard()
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
	s.SetHeadersSent()
	return nil
}

func (rw *toStdlibResponseWriter) Write(s *stream.Stream, data []byte) error {
	g := rw.guard()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return stream.ErrStreamEnded
	}
	// A body written without WriteHeader has started the response (200).
	s.SetHeadersSent()
	_, err := rw.w.Write(data)
	return err
}

func (rw *toStdlibResponseWriter) Flush(_ *stream.Stream) error {
	g := rw.guard()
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
