package celeris

import (
	"errors"
	"strconv"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/portcheck"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ErrNoCookie is returned by Context.Cookie when the named cookie is not present.
var ErrNoCookie = errors.New("celeris: named cookie not present")

// ErrResponseWritten is returned when a response method is called after
// a response has already been written.
var ErrResponseWritten = errors.New("celeris: response already written")

// ErrEmptyBody is returned by Bind, BindJSON, and BindXML when the request
// body is empty. It is returned as itself, so err == ErrEmptyBody holds, and a
// handler that returns it unchanged is answered 400 by the default error
// handling.
var ErrEmptyBody = errors.New("celeris: empty request body")

// ErrInvalidRedirectCode is returned by [Context.Redirect] when the status
// code is not in the range 300–308.
var ErrInvalidRedirectCode = errors.New("celeris: redirect status code must be 3xx")

// ErrHijackNotSupported is returned by Hijack when the connection does not
// support takeover (e.g. HTTP/2 multiplexed streams).
var ErrHijackNotSupported = stream.ErrHijackNotSupported

// ErrHijackAfterDetach is returned by [Context.Hijack] when the Context has
// been detached with [Context.Detach]. A detached stream belongs to the
// middleware that detached it (a WebSocket or SSE writer), and a hijacked
// connection belongs to the caller: it cannot be both. Hijack before
// detaching, or not at all; Detach after a successful Hijack is allowed.
var ErrHijackAfterDetach = errors.New("celeris: cannot hijack a detached context")

// ErrAcceptControlNotSupported is returned by PauseAccept/ResumeAccept when
// the engine does not implement accept control, and before the server has
// started. Of the engines only std does not implement it: epoll, io_uring and
// adaptive do.
var ErrAcceptControlNotSupported = errors.New("celeris: engine does not support accept control")

// ErrDetached is returned by response methods (JSON, Blob, XML, HTML, String,
// File, StreamReader) when the Context has been detached. After Detach(), the
// connection is owned by streaming middleware (WebSocket frames, SSE event
// stream, etc.) and the standard response writers would corrupt the stream.
// Use [Context.StreamWriter] or the relevant middleware's write API instead.
var ErrDetached = errors.New("celeris: cannot write standard response on detached context")

// ErrStreamEnded is what a [StreamWriter] call returns when the response
// belongs to a handler that has returned: a goroutine kept the writer past the
// handler (on the std engine and on HTTP/2 the response ends with the handler,
// detached or not; see [Context.Detach] and [Context.EngineSupportsAsyncDetach])
// and called it afterwards. The call sends nothing: no byte reaches the
// response, or the response of another request. Test for it with errors.Is.
// [StreamWriter.WriteHeader] after [StreamWriter.Close] returns it too.
var ErrStreamEnded = stream.ErrStreamEnded

// ErrStreamRefused is what a [StreamWriter] write returns on an HTTP/1.1
// connection of the epoll, io_uring or Adaptive engine once the engine has
// refused bytes of the response: the response staged and not yet sent is at
// the engine's 64 MiB limit, so the response is cut and the connection is
// closed once what was staged has gone out. [StreamWriter.Write],
// [StreamWriter.WriteHeader], [StreamWriter.Flush] and [StreamWriter.Close]
// all return it, the one that hit the limit and each one after it. Test for it
// with errors.Is.
//
// Before [Context.Detach] a Write that would take the response past the limit
// stages nothing of its chunk. After Detach the Write that finds the unsent
// bytes over the limit is dropped; the one that took them over was staged, so
// the unsent bytes are bounded at the limit plus one chunk.
//
// The limit is on what is unsent, so a writer that paces itself never meets
// it: [StreamWriter.Unsent] reports the figure it is measured against and
// [StreamWriter.WaitDrain] waits, from a goroutine, until the client has taken
// enough for the writer to go on. A response that is longer than the limit is
// written that way, after [Context.Detach]. Write itself never waits, and a
// writer that never calls either is cut at the limit.
//
// It is not an error of a connection that went away: that one wraps
// [net.ErrClosed], so a handler can tell a peer that left (stop quietly) from
// a response the engine cut (the client sees a body that never ends, and the
// handler may want to log it). The std engine and HTTP/2 do not return it:
// they report their own errors.
var ErrStreamRefused = conn.ErrWriteRefused

// ErrAddrInUse is what a start error matches ([errors.Is]) when another
// socket already listens on [Config.Addr], or on an address that overlaps it,
// on every engine: the epoll, io_uring and adaptive engines check the address
// before they bind (unless [Config.ReusePort] is set), and the std engine's
// net.Listen refuses it. The error names the address and says whether
// [Config.ReusePort] could share it. It also matches [syscall.EADDRINUSE].
//
// A sentinel of its own and not EADDRINUSE alone, because EADDRINUSE also
// comes from a bind of the native loops that fails for other reasons (a
// socket of another user in the port's SO_REUSEPORT group, a bound socket
// that set no reuse option), while this error means a listener holds the
// address and the server did not start on it.
var ErrAddrInUse = portcheck.ErrAddrInUse

// ErrWaitOnLoop is what [StreamWriter.WaitDrain] returns, at once and without
// waiting, when it is called where waiting would stall an event loop. On
// HTTP/1.1 that is a detached connection asked on the thread of an epoll or
// io_uring event loop: a handler the engine runs inline, which is a route that
// is not marked Async, until the adaptive promotion of [Config.AsyncHandlers]
// has moved it to a goroutine (setting AsyncHandlers alone does not move a
// route). On HTTP/2 it is a handler that is not on the worker pool. Wait from a
// goroutine ([Context.Detach] on HTTP/1.1) or mark the route [Route.Async]. It
// is a programming error to be found in a test, not a condition to retry.
var ErrWaitOnLoop = conn.ErrWaitOnLoop

// ErrWaitBeforeDetach is what [StreamWriter.WaitDrain] returns, at once and
// without waiting, on HTTP/1.1 on the epoll, io_uring and Adaptive engines
// before [Context.Detach]: nothing of the response is sent while the handler
// runs, so waiting could not make progress. Detach the Context and write from
// a goroutine.
var ErrWaitBeforeDetach = conn.ErrWaitBeforeDetach

// ErrUnauthorized is the canonical 401 [HTTPError] used by all auth-style
// middleware (jwt, keyauth, basicauth). Each package re-exports it under
// the same name so callers can `errors.Is(err, celeris.ErrUnauthorized)`
// across mixed auth stacks.
var ErrUnauthorized = NewHTTPError(401, "Unauthorized")

// ErrServiceUnavailable is the canonical 503 [HTTPError] used by
// infrastructure middleware that sheds load (timeout, circuitbreaker,
// ratelimit). Re-exported by each package so callers can match across
// stacks with errors.Is.
var ErrServiceUnavailable = NewHTTPError(503, "Service Unavailable")

// HTTPError is a structured error that carries an HTTP status code.
// Handlers return HTTPError to signal a specific status code to the
// routerAdapter safety net. Use NewHTTPError to create one.
type HTTPError struct {
	// Code is the HTTP status code (e.g. 400, 404, 500).
	Code int
	// Message is a human-readable error description sent in the response body.
	Message string
	// Err is an optional wrapped error for use with errors.Is / errors.As.
	Err error
}

// Error returns a string representation including the status code and message.
func (e *HTTPError) Error() string {
	// Direct concat with a 128-byte stack buffer avoids fmt.Sprintf's
	// formatter-state alloc on the hot auth-deny path, where every
	// rejected request flows through HTTPError.Error during logging.
	var buf [128]byte
	dst := append(buf[:0], "code="...)
	dst = strconv.AppendInt(dst, int64(e.Code), 10)
	dst = append(dst, ", message="...)
	dst = append(dst, e.Message...)
	if e.Err != nil {
		dst = append(dst, ", err="...)
		dst = append(dst, e.Err.Error()...)
	}
	return string(dst)
}

// Unwrap returns the wrapped error for use with errors.Is and errors.As.
func (e *HTTPError) Unwrap() error { return e.Err }

// WithError sets the wrapped error and returns the HTTPError for chaining.
func (e *HTTPError) WithError(err error) *HTTPError {
	e.Err = err
	return e
}

// NewHTTPError creates an HTTPError with the given status code and message.
// To wrap an existing error, use the WithError method on the returned HTTPError.
func NewHTTPError(code int, message string) *HTTPError {
	return &HTTPError{Code: code, Message: message}
}
