// Package ctxkit provides small context helpers shared between celeris
// root-package and sub-packages that cannot import the root due to
// circular-dependency constraints.
package ctxkit

import (
	"context"
	"reflect"
	"sync"
	"time"
)

// WireStatus is the status that goes on the wire for the one a handler gave: a
// status outside 100 to 999 (a 0, say) goes out as 500, which keeps the status
// line three digits.
func WireStatus(status int) int {
	if uint(status-100) > 899 {
		return 500
	}
	return status
}

// Outcome is where a Context's response is when the chain below a buffering
// middleware has returned (singleflight, idempotency, cache). The five are
// exhaustive: ResponseOutcome tests for them in the order Taken, then Sent or
// Gone (written), then Held (buffered), and what is left is Unwritten.
type Outcome uint8

const (
	// Unwritten means nothing was written, buffered or taken over.
	Unwritten Outcome = iota
	// Held means the response is buffered and not sent; the capture is what goes out.
	Held
	// Sent means the handler flushed the buffered response, and what went out
	// (status, type, headers, body) is still held (KeepSent, SentResponse).
	Sent
	// Gone means it was written past the capture (a StreamWriter, a write after the buffer
	// was discarded), or flushed and no longer held in full.
	Gone
	// Taken means the connection or the response was taken over (Hijack, Detach, a
	// WebSocket upgrade). No other field of the Context may be read.
	Taken
)

// ResponseOutcome is registered by the celeris package at init time: the
// Outcome of c, a *celeris.Context.
var ResponseOutcome func(c any) Outcome

// KeepSent is registered by the celeris package at init time: it asks c to hold
// what a later FlushResponse sends, so that the outcome is Sent and not Gone.
// Call it after BufferResponse.
var KeepSent func(c any)

// SentResponse is registered by the celeris package at init time: the response
// of a c whose outcome is Sent. The slices are the Context's own and are used
// again after the request: copy what outlives it.
var SentResponse func(c any) (status int, contentType string, headers [][2]string, body []byte)

// PreRouting is registered by the celeris package at init time: it reports
// whether c, a *celeris.Context, is running the Server.Pre chain. The route's
// handler runs after that chain has returned, so a middleware in it cannot see
// the response.
var PreRouting func(c any) bool

// streamHandlers holds the code pointers of the handlers that run a stream for
// as long as it lasts (MarkStreamHandler). One entry for each function literal,
// or copy of one the compiler made by inlining, not one per handler made from
// it, so it does not grow with the number of handlers.
var streamHandlers sync.Map

// MarkStreamHandler records h, a handler function, as one that runs a
// long-lived stream (middleware/sse.New), for the router to run its route's
// HTTP/2 streams on the h2 worker pool. The handler is known by its code
// pointer, which the closures of one function literal share and no other
// function has, so it is called with the very function that is returned to the
// user.
func MarkStreamHandler(h any) {
	p := reflect.ValueOf(h).Pointer()
	if _, ok := streamHandlers.Load(p); !ok {
		streamHandlers.Store(p, struct{}{})
	}
}

// IsStreamHandler reports whether h, a handler function, was recorded by
// MarkStreamHandler. It is asked at registration only.
func IsStreamHandler(h any) bool {
	_, ok := streamHandlers.Load(reflect.ValueOf(h).Pointer())
	return ok
}

// ReleaseContext is registered by the celeris package at init time.
// internal/conn/h1.go uses it to release cached contexts on connection close.
var ReleaseContext func(c any)

// ReclaimUnusedStreamWriter is registered by the celeris package at init time:
// it is Context.reclaimUnusedStreamWriter for the middleware that decide, once
// the handler below them has returned or panicked, whether the response is
// still theirs to write (recovery, timeout). c is the *celeris.Context. It
// reports whether it gave the response back: a Context whose response is
// "written" only because StreamWriter was taken, with nothing sent through any
// writer, is answered as if nothing had been written (celeris#835, #888).
// Context.IsWritten stays what it was (true for such a Context) so that a
// handler that still holds its StreamWriter is not made to answer twice.
var ReclaimUnusedStreamWriter func(c any) bool

// BeforeSend is registered by the celeris package at init time: it is
// Context.setBeforeSend for the middleware whose work must be complete before
// the response can reach the client (middleware/session: the store holds the
// session before the response that carries its cookie leaves; a rate limiter
// that refunds a token could register one too). c is the *celeris.Context.
// fn points at a function the caller keeps alive until the Context is released
// (a field of a pooled per-request value, so registering allocates nothing).
//
// Each registered function runs once, on the goroutine that writes the
// response, before the first byte of the response can leave: from c.Blob (and
// so String, JSON, HTML, XML, Respond, StreamReader), c.NoContent and
// c.Redirect, from the file-serving methods, from the first WriteHeader, Write,
// Flush or Close of a StreamWriter, and from Hijack and UpgradeWebSocket. A
// response a middleware outside the registering one holds back with
// BufferResponse does not count: it leaves when that middleware flushes it.
//
// A registered function must not write the response itself (no Blob, String,
// NoContent or StreamWriter call on c): the method that called it goes on to set
// its own headers and write after it returns, so Context.Redirect, for one,
// would add its Location header to a response that has already gone. The one
// user today, the session middleware, only persists the session.
//
// Registrations compose: the functions run in the order they were registered,
// each exactly once. The first to return an error refuses the send: nothing is
// written, the method that called them returns the error, and the later ones
// are not run for that send. The refused function and those after it are asked
// again by the next send on the Context (the ones before it are not). A
// StreamWriter whose first use is refused stays refused: every later call on
// that writer returns the same error, and Context.StreamWriter hands the same
// refused writer back, so a retry cannot send what the function refused (until
// the response is given back, as the session middleware does so that the error
// handler can answer). A function that panics ends the send with that panic:
// the functions after it are not run, and an answer the recovery middleware
// then writes goes out without them having run. A function registered from
// inside a running one waits for the next send, and is lost if the send in
// progress is refused and the response then answered by other means. Registering when none is pending, as the only
// middleware does, takes no allocation; a second registration on the same
// request allocates the chain. The registrations are dropped when the Context
// is released. Use of a StreamWriter after its request has ended (without
// Detach) is invalid, and is not guarded here.
var BeforeSend func(c any, fn *func() error)

// DetachedHeaders is registered by the celeris package at init time: the list
// of response headers that the heads of a detached Context are written from
// (the copy Detach took), or nil for a Context that is not detached. c is the
// *celeris.Context. A before-send function that has to take a header back on a
// detached Context replaces this list: it runs on the goroutine that writes the
// head, and the live headers are the handler goroutine's. The array of the list
// must not be written in place.
var DetachedHeaders func(c any) *[][2]string

// JoinedHeader is registered by the celeris package at init time: it is
// Context.joinedHeader for the proxy middleware. c is the *celeris.Context and
// key a lowercase header name. It returns every non-empty line of the header,
// in order, joined with ",": the one line unchanged (no allocation) when the
// request has one, "" when it has none. A header list built from several lines
// (X-Forwarded-For) reads as one list, where Context.Header returns the first
// line only.
var JoinedHeader func(c any, key string) string

// FileFromDir is registered by the celeris package at init time: it is
// Context.FileFromDir for the static middleware, which must set the validators
// of the file it serves from the descriptor that is then served, not from a
// stat of the path made earlier. c is the
// *celeris.Context. onOpen runs once the file is open, with its mtime and
// size, before the response is decided and only for a file that will be sent
// (not for a 413). contentType, when not empty, replaces
// the type taken from the extension of the file served (a pre-compressed ".gz"
// variant is served with the original's type).
//
// hidden, when not nil, is called with the slash path of the file below the
// base once symlinks are resolved, before the file is opened; when it reports
// true the call returns ErrHidden and writes nothing.
var FileFromDir func(c any, baseDir, userPath, contentType string,
	onOpen func(modTime time.Time, size int64), hidden func(rel string) bool) error

// RefuseLoopStream is registered by the celeris package at init time: it is
// Context.refuseLoopStream for middleware that run a long-lived stream in the
// handler on HTTP/2 (middleware/sse). c is the *celeris.Context and what names
// the stream in the message ("SSE stream"). It returns nil when the stream may
// run: HTTP/1, the std engine, a stream on the h2 worker pool (as on a route
// whose handler was marked, MarkStreamHandler), or an engine with a detach
// hook. Otherwise the stream would hold the event loop thread that
// runs it, and it returns the error to answer the request with, after one
// warning for the route (not one per request).
var RefuseLoopStream func(c any, what string) error

// AbortStreamWrite is registered by the celeris package at init time: it is
// StreamWriter.abortWrite for middleware/sse. sw is the *celeris.StreamWriter.
// It tells the engine that the stream's owner has decided the stream is over (a
// Close answer, celeris#1759), for a write another goroutine is parked in: the
// write goes on while the client keeps taking data (what is queued is flushed,
// as on HTTP/1.1) and ends 2 s after the last progress, on HTTP/2 on the native
// engines by a reset with CANCEL, on the std engine by a cut of the write. It
// does nothing for a
// writer whose request has ended, for HTTP/1 on the native engines (a write
// there does not wait), and on a second call. It touches no lock a write holds
// and costs a write that is not parked nothing: it is only called by a Close.
var AbortStreamWrite func(sw any)

// AbortedStreamWrite is registered by the celeris package at init time: it is
// StreamWriter.abortedByUs for middleware/sse. sw is the *celeris.StreamWriter. It
// reports whether the stream's cancellation is the engine's own abort reset (the
// one AbortStreamWrite led to) and not the peer's RST_STREAM or the stall judge's
// verdict, so that Client.Close returns nil after its own abort and the
// cancellation's error otherwise (celeris#1759). False for a writer without the
// information (HTTP/1, std), whose Close ends with no cancellation to tell.
var AbortedStreamWrite func(sw any) bool

// workerIDKey is the private context key carrying the event-loop worker ID
// that accepted / is servicing the current connection. Engines set it at
// accept time via WithWorkerID; handlers read it via
// celeris.Context.WorkerID() and may forward it to a DB / cache driver
// pool via the driver's WithWorker option for per-CPU affinity.
type workerIDKey struct{}

// WithWorkerID annotates ctx with the event-loop worker ID that owns the
// connection. Engines call this at accept-time so per-request handlers
// can thread the worker affinity through driver calls without the
// engines and the celeris root package coupling directly.
//
// id is the worker's numeric ID (0..NumWorkers-1). A worker ID of -1
// means no meaningful worker identity (e.g. the std engine where Go's
// scheduler picks the goroutine).
func WithWorkerID(ctx context.Context, id int) context.Context {
	return context.WithValue(ctx, workerIDKey{}, id)
}

// WorkerIDFrom extracts the engine worker ID stored by WithWorkerID.
// Returns (-1, false) when the context carries no annotation (synthetic
// contexts, tests without a Server, etc.).
func WorkerIDFrom(ctx context.Context) (int, bool) {
	v := ctx.Value(workerIDKey{})
	if v == nil {
		return -1, false
	}
	id, ok := v.(int)
	if !ok {
		return -1, false
	}
	return id, true
}
