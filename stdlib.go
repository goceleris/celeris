package celeris

import (
	"context"
	"io"
	"net/http"
	"strconv"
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
// that is never called keeps ServeHTTP from returning (celeris#1615).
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
				if !c.detached && !rw.flushed {
					c.statusCode = 500
					w.WriteHeader(500)
					_, _ = w.Write([]byte("Internal Server Error"))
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
			releaseContext(c)
		}()

		c.handlers = []HandlerFunc{h}
		if err := c.Next(); err != nil {
			// A detached Context's response is its goroutine's: it may be
			// writing it now.
			if !c.detached && !rw.flushed {
				// ToHandler has no Server, so no custom error handler: the
				// error is answered as the default error handling answers it,
				// headers set before the error included.
				writeErrorResponse(c, s, err)
			}
		}
	})
}

// toStdlibResponseWriter adapts http.ResponseWriter to stream.ResponseWriter
// for use in ToHandler.
type toStdlibResponseWriter struct {
	w       http.ResponseWriter
	s       *stream.Stream // for StreamDetached
	flushed bool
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

func (rw *toStdlibResponseWriter) WriteResponse(_ *stream.Stream, status int, headers [][2]string, body []byte) error {
	h := rw.w.Header()
	for _, hdr := range headers {
		h.Add(hdr[0], hdr[1])
	}
	if len(body) > 0 && h.Get("Content-Length") == "" {
		h.Set("Content-Length", strconv.Itoa(len(body)))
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

// WriteHeader, Write, Flush and Close make the writer a stream.Streamer, so
// [Context.StreamWriter] works under ToHandler, a detached goroutine's
// included (celeris#1615). Close flushes; net/http ends the response when
// ServeHTTP returns.
func (rw *toStdlibResponseWriter) WriteHeader(_ *stream.Stream, status int, headers [][2]string) error {
	h := rw.w.Header()
	for _, hdr := range headers {
		h.Add(hdr[0], hdr[1])
	}
	rw.w.WriteHeader(status)
	rw.flushed = true
	return nil
}

func (rw *toStdlibResponseWriter) Write(_ *stream.Stream, data []byte) error {
	_, err := rw.w.Write(data)
	return err
}

func (rw *toStdlibResponseWriter) Flush(_ *stream.Stream) error {
	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func (rw *toStdlibResponseWriter) Close(s *stream.Stream) error { return rw.Flush(s) }
