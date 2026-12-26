package celeris

import (
	"context"
	"math"
	"mime/multipart"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/testhooks"
)

func init() {
	// internal/conn/h1.go needs to release cached contexts on connection close
	// but cannot import the root package (circular dependency). This single
	// hook is the only remaining ctxkit indirection.
	ctxkit.ReleaseContext = func(c any) {
		releaseContext(c.(*Context))
	}
	ctxkit.TakenUnbuffered = func(c any) bool {
		ctx := c.(*Context)
		return (ctx.detached || ctx.hijacked) && !ctx.buffered
	}
	ctxkit.ResponseOutcome = func(c any) ctxkit.Outcome {
		return c.(*Context).responseOutcome()
	}
	ctxkit.KeepSent = func(c any) {
		c.(*Context).sent = sentWanted
	}
	ctxkit.SentResponse = func(c any) (int, string, [][2]string, []byte) {
		x := c.(*Context)
		return x.capturedStatus, x.capturedType, x.blobHdrScratch, x.capturedBody
	}
	ctxkit.PreRouting = func(c any) bool {
		return c.(*Context).preRouting
	}
	ctxkit.ReclaimUnusedStreamWriter = func(c any) bool {
		return c.(*Context).reclaimUnusedStreamWriter()
	}
	ctxkit.Answerable = func(c any) bool {
		ctx, ok := c.(*Context)
		return ok && ctx.answerable()
	}
	ctxkit.BeforeSend = func(c any, fn *func() error) {
		c.(*Context).setBeforeSend(fn)
	}
	ctxkit.RecordedStatus = func(c any, err error) int {
		return c.(*Context).recorded(err)
	}
	ctxkit.DetachedHeaders = func(c any) *[][2]string {
		if s := c.(*Context).detachSnap; s != nil {
			return &s.headers
		}
		return nil
	}
	ctxkit.JoinedHeader = func(c any, key string) string {
		return c.(*Context).joinedHeader(key)
	}
	ctxkit.AbortStreamWrite = func(sw any) {
		sw.(*StreamWriter).abortWrite()
	}
	ctxkit.AbortedStreamWrite = func(sw any) bool {
		return sw.(*StreamWriter).abortedByUs()
	}
}

// The functions below give the module's test infrastructure (celeristest,
// and the tests of the middleware) access to a Context's internals. They
// are not exported: init registers them in internal/testhooks, which
// cannot import this package, so a *Context crosses it as any and a
// handler chain as a []any of HandlerFunc values. End-user tests use
// celeristest.

// acquireTestContext returns a Context from the pool, bound to the given Stream.
func acquireTestContext(s *stream.Stream) *Context { return acquireContext(s) }

// releaseTestContext returns a Context to the pool, firing OnRelease callbacks.
func releaseTestContext(c *Context) { releaseContext(c) }

// testStream returns the underlying stream, or nil. A released Context has
// none of the caller's: its stream is the shared read-only stand-in
// (stream.Released), which celeristest.ReleaseContext must never reset and
// put into the stream pool, as a second release of one test Context (the
// celeris#512 shape) would otherwise do (celeris#1598).
func testStream(c *Context) *stream.Stream {
	if c.released() {
		return nil
	}
	return c.stream
}

// setTestStartTime sets the start time on a test context.
func setTestStartTime(c *Context, t time.Time) { c.startTime = t }

// setTestFullPath sets the full path on a test context.
func setTestFullPath(c *Context, path string) { c.fullPath = path }

// setTestTrustedNets sets the trusted proxy networks on a test context.
func setTestTrustedNets(c *Context, nets []*net.IPNet) { c.trustedNets = nets }

// addTestParam appends a route parameter to a test context.
func addTestParam(c *Context, key, value string) {
	c.params = append(c.params, Param{Key: key, Value: value})
}

// setTestHandlers installs a handler chain on a test context, using the
// inline handlerBuf when the chain is small enough. Each element of
// handlers is a HandlerFunc; the chain is copied, never retained.
func setTestHandlers(c *Context, handlers []any) {
	n := len(handlers)
	if n <= len(c.handlerBuf) {
		c.handlers = c.handlerBuf[:n]
	} else {
		c.handlers = make([]HandlerFunc, n)
	}
	for i, h := range handlers {
		c.handlers[i] = h.(HandlerFunc)
	}
	c.index = -1
}

// setTestScheme sets the scheme override on a test context.
func setTestScheme(c *Context, scheme string) {
	c.extended = true
	c.schemeOverride = scheme
}

func init() {
	testhooks.AcquireContext = func(s *stream.Stream) any { return acquireTestContext(s) }
	testhooks.ReleaseContext = func(c any) { releaseTestContext(c.(*Context)) }
	testhooks.Stream = func(c any) *stream.Stream { return testStream(c.(*Context)) }
	testhooks.SetStartTime = func(c any, t time.Time) { setTestStartTime(c.(*Context), t) }
	testhooks.SetFullPath = func(c any, path string) { setTestFullPath(c.(*Context), path) }
	testhooks.SetTrustedNets = func(c any, nets []*net.IPNet) { setTestTrustedNets(c.(*Context), nets) }
	testhooks.AddParam = func(c any, key, value string) { addTestParam(c.(*Context), key, value) }
	testhooks.SetHandlers = func(c any, handlers []any) { setTestHandlers(c.(*Context), handlers) }
	testhooks.SetScheme = func(c any, scheme string) { setTestScheme(c.(*Context), scheme) }
}

// respHdrBufCap is the inline response-header buffer slot count. The
// fast-path scratch array in context_response.go is derived from this
// (respHdrBufCap-2) so the two can never drift apart and index-panic — Go
// array sizes must be constants, so this is the single source of truth.
const respHdrBufCap = 24

// Context is the request context passed to handlers. Outside a race or
// validation build it is pooled via sync.Pool and reused for later requests,
// so it must not be retained after the handler returns.
//
// A Context is valid until its handler returns. To keep writing the response
// after that, call [Context.Detach] before returning. To keep reading the
// request, call [Context.Copy] before returning and use the copy. Anything
// else is a mistake, which a race build catches as stated below.
//
// In a race or validation build, a Context is never reused, and any method
// called on it after its handler returned panics. In other builds the call is
// not detected and can act on another request. Neither build can detect a
// string or byte slice read from the Context earlier and kept: those point
// into buffers the next request reuses, so copy them before returning, or use
// Copy().
//
// A race build (go test -race) and a validation build (-tags validation)
// therefore allocate a new Context for every request: do not benchmark with
// -race or -tags validation, or report the numbers of such a build. (The std
// engine over HTTP/1.1 allocates one for every request in every build: each
// request gets a stream of its own, the Context is cached on that stream, and
// the stream's release drops it. Over h2c it reuses Contexts from the pool, as
// the native engines do.)
type Context struct {
	stream      *stream.Stream
	index       int16
	handlers    []HandlerFunc
	handlerBuf  [8]HandlerFunc
	params      Params
	paramBuf    [4]Param
	keys        map[string]any
	ctx         context.Context
	startTime   time.Time
	startTimeNs int64 // primary representation; startTime is materialized lazily by StartTime()

	method   string
	path     string
	rawQuery string
	fullPath string
	// unmatchedAllow is the Allow value of a 405 under way (celeris#889),
	// written by the end of the 405 chain, not before the middleware.
	unmatchedAllow string

	statusCode  int
	respHeaders [][2]string
	written     bool
	aborted     bool
	hijacked    bool // a Hijack succeeded: Detach leaves the connection to the caller
	// respMulti: respHeaders may hold two entries with the same key. Set by
	// every method that appends an entry without looking for its key
	// (AddHeader, AppendRespHeader, varyOn) and by SetResponseHeaders; cleared
	// by reset. SetHeader and SetHeaderTrust never add a second entry for a
	// key, so while it is false a set that found its key has nothing more to
	// look for and returns. It sits in the padding after the three bools:
	// Context keeps its size and every field its offset.
	respMulti bool
	// endByDone: done was called and the handler has returned on a detached
	// request whose response that pair ends (endDetached, completeDetached,
	// native HTTP/1), so a Close from then on does nothing:
	// only one of the two writes the end. In the same padding, after respMulti.
	// Atomic: a late Close reads it while the release resets it.
	endByDone atomic.Bool

	queryCache  url.Values
	queryCached bool
	queryErr    error // what url.ParseQuery reported for rawQuery, kept for BindQuery

	cookieCache  [][2]string
	cookieCached bool

	formParsed    bool
	formErr       error // the error parseForm returned, kept for the next call
	formValues    url.Values
	multipartForm *multipart.Form
	maxFormSize   int64

	captureBody bool
	// preRouting is set while the Server.Pre chain runs (HandleStream). It
	// sits in the padding after captureBody.
	preRouting bool
	// sent is sentWanted once a middleware has asked for what FlushResponse
	// sends to be held, and sentHeld while it is (ctxkit.KeepSent). Same
	// padding.
	sent uint8
	// recordedStatus is the status of the error answer a middleware has
	// recorded before it was sent (ctxkit.RecordedStatus), 0 otherwise. It
	// sits in the same padding (celeris#1837).
	recordedStatus uint16
	capturedBody   []byte
	capturedStatus int
	capturedType   string

	bufferDepth  int
	buffered     bool
	bytesWritten int
	// streamWriter is the latest StreamWriter taken on this request (its prev
	// chain holds the earlier ones). The take and the release write it, and
	// StreamWriter.Close reads it (to refuse the request's other writers,
	// celeris#1766) from whichever goroutine closes. In the supported orders
	// those accesses are ordered: the take happens before the goroutine that uses
	// the writer starts (Detach before the goroutine; or the goroutine started
	// after the take), that goroutine's Close happens before its done and before
	// the release (the waiter reads detachDone), and the release happens after.
	//
	// One unsupported order must still stay harmless: a handler that returns
	// without Detach while a goroutine of its is inside Close. Close's load then
	// runs beside the release's store of nil, so those two are atomic
	// (headBesideRelease, clearStreamWriter). The Close finds its own writer or
	// not, and neither does harm: the release refuses every writer of the chain
	// (endStreamWriters) before it stores nil, so the Close's CompareAndSwap
	// from nil fails after it, and an errClosed stored just before it is
	// replaced.
	//
	// The take and every other access are plain, and must stay so. A take or a
	// Close that runs concurrently with another take or Close of the same request
	// is the documented misuse (calls on the writers of one request count as one
	// for the concurrency rule), and -race reports it (celeris#1575, #1618). An
	// atomic store in the take would order the second take after the first, and
	// the detector would then report nothing.
	streamWriter *StreamWriter
	// streamTakenOnly: StreamWriter was taken while nothing was written, so
	// the response is marked written by the take alone. streamUsed: a
	// StreamWriter taken on this request has been used (shared by all of
	// them). Together they let an error before the first use still be
	// answered (celeris#835, reclaimUnusedStreamWriter).
	streamTakenOnly bool
	// upgraded is set by UpgradeWebSocket when it returns true. It registers
	// releaseUpgrade once per request, which clears it (celeris#1775), and while
	// it is set a StreamWriter puts no HTTP head or answer of its own on an
	// upgraded connection (celeris#1770). In the padding after streamTakenOnly.
	upgraded bool
	// handlerFailed: a detached request's handler returned an error or panicked
	// after its response began; donePanicked: done ran as the deferred call of a
	// panicking goroutine. Each has one writer, and completeDetached reads both
	// after done (celeris#1770). In padding, as upgraded is.
	handlerFailed bool
	donePanicked  bool
	streamUsed    atomic.Bool

	detached bool
	// detachNative: Detach ran on a native HTTP/1 request (the stream has the
	// engine's detach hook and the connection was not hijacked), whose
	// connection the server closes once the request is over (closeDetached,
	// celeris#1768). rawTaken: WSRawWriteFn handed the raw write function to a
	// detached request, whose connection is then its own, as an upgraded one is
	// (ownsConn). Detach assigns both, and they are read only for a detached
	// request, so the release path does not touch them.
	detachNative bool
	rawTaken     bool
	// interimOnly: a StreamWriter's first use was an interim head, so the final
	// one is owed (interimHead) and the response is not given back. In the
	// padding before detachGen. Atomic, as streamUsed.
	interimOnly atomic.Bool
	// detachGen is the stream's use token (Stream.Gen) when Detach ran, while
	// the handler was still running. On HTTP/2 the stream ends with the
	// handler and goes back to a pool shared by every connection, so a call a
	// detached Context makes later that reads the stream at call time
	// (StreamWriter) presents this token, not whatever the stream serves now,
	// and is refused once the use is over (celeris#904).
	detachGen uint64
	// pooled guards against a double release. Returning one Context to
	// contextPool twice lets two concurrent Get calls hand the SAME object
	// to two goroutines, which then both write c.stream / c.index in
	// acquireContext -- a data race whose symptom appears in whatever
	// unrelated test or request next draws from the pool (celeris#512).
	// Release is therefore idempotent: the second call is a no-op.
	pooled bool
	// poison is set when a race or validation build retires the Context at
	// its release (retireContext, celeris#1575). In every other build it is
	// an empty struct here, in the padding after pooled, so the layout is
	// unchanged.
	poison     keptPoison
	detachDone chan struct{}
	// detachSnap is allocated only when Detach() runs. It holds the copy of
	// the response headers taken there, which the detached request's heads are
	// written from, and the status + elapsed snapshot captured by done() so the metrics
	// goroutine can read final values without racing late writes from
	// a handler that touches the Context after calling done()
	// (contract violation but seen in practice with deferred logger
	// blocks). Heap allocation is acceptable here because Detach is
	// the slow path; the alternative — embedding the fields directly —
	// grows every pooled Context by 24 bytes and pessimizes the H1/H2
	// hot path through cache pressure.
	detachSnap *detachSnapshot

	extended bool // true when keys/query/cookie/form/capture/buffer/detach/overrides were used

	// requestID is the canonical request ID, set by middleware/requestid
	// via [Context.SetRequestID]. Dedicated field so per-request writes
	// skip the any-interface boxing that Set(RequestIDKey, id) would cost.
	requestID string

	// stringKeys stores string-valued per-request data without the
	// any-interface boxing that c.Set would pay. Populated lazily on
	// first [Context.SetString]. Preferred storage for auth principals,
	// tenant IDs, trace correlators — any stringly-typed scalar that
	// middleware wants to share downstream without an alloc per request.
	stringKeys map[string]string

	// workerID is the engine-supplied event-loop worker affinity for
	// this request. Stored as a direct field (not via context.Value) so
	// the routerAdapter avoids a context.WithValue allocation per
	// request — that single alloc dominated the iouring-h1-sync profile.
	// Zero-value safe: WorkerID() reports -1 when unset.
	workerID    int32
	workerIDSet bool

	clientIPOverride string
	schemeOverride   string
	hostOverride     string

	// respHdrBuf is the inline response-header buffer (avoids heap escape).
	// Sized 24 to swallow the full middleware-stack header count without an
	// overflow alloc: the fullstack chain emits ~18 user headers (recovery +
	// requestid + secure×8 + cors + ratelimit×3 + etag + cache) and Blob then
	// prepends content-type + content-length, so the per-request response
	// reaches ~20 — under 24 with headroom. 16 left the dominant fullstack
	// path one alloc short.
	respHdrBuf [respHdrBufCap][2]string
	// respHdrScratch retains the heap backing array the moment a middleware
	// stack pushes respHeaders past respHdrBuf's 24 slots. Reused across
	// requests so a >24-header route reallocates once per pooled Context, not
	// once per request. nil until the first overflow.
	respHdrScratch [][2]string
	// blobHdrScratch is the reused assembly buffer for Blob's response header
	// list (content-type + content-length + user headers) when the total exceeds
	// respHdrBuf's 24 slots. Without it, Blob allocates make([][2]string,0,total)
	// on EVERY many-header response (the dominant per-request alloc + GC
	// pressure). Reused so it reallocates once per pooled Context, not once per
	// request. nil until the first many-header Blob.
	blobHdrScratch [][2]string

	trustedNets []*net.IPNet

	onRelease    []func()
	onReleaseBuf [4]func()

	// beforeSend, when set (ctxkit.BeforeSend), runs before the first byte of
	// the response can leave; see [Context.runBeforeSend]. Atomic: a
	// StreamWriter's first use can come from a goroutine of the handler, and a
	// check made after the Context was released must not race its reset.
	// beforeSendChain is set only once a second function registers, and is
	// touched only by the goroutine that registers or runs them.
	beforeSend      atomic.Pointer[func() error]
	beforeSendChain *beforeSendChain
}

var contextPool = sync.Pool{New: func() any {
	c := &Context{keys: make(map[string]any, 4)}
	c.params = c.paramBuf[:0]
	c.respHeaders = c.respHdrBuf[:0]
	c.onRelease = c.onReleaseBuf[:0]
	return c
}}

const abortIndex int16 = math.MaxInt16 / 2

// capturedBodyMaxRetained caps the backing array size kept across
// Context pool cycles. Requests that produce larger bodies don't
// retain their buffer (avoiding pool-wide memory bloat from outliers).
const capturedBodyMaxRetained = 64 * 1024

// RequestIDKey is the canonical context store key for the request ID.
// Middleware that generates or reads request IDs should use this key
// with [Context.Set] and [Context.Get] for interoperability.
const RequestIDKey = "request_id"

func acquireContext(s *stream.Stream) *Context {
	var c *Context
	if keptContextCheck && !testhooks.ReuseContexts.Load() {
		// A race or validation build never reuses a Context (celeris#1575): a
		// new one for every request, never cached on the stream (so the
		// HTTP/1 connection's close and HTTP/2's InlineCachedCtx find none),
		// never taken from the pool. In other builds the constant is false
		// and this branch is not compiled.
		c = contextPool.New().(*Context)
	} else if s.CachedCtx != nil {
		c = s.CachedCtx.(*Context)
	} else {
		c = contextPool.Get().(*Context)
		// Cache on H1 streams for per-connection reuse (keep-alive).
		// H2 streams are ephemeral (released after one request), so caching
		// would leak the context — releaseContext skips pool.Put for cached
		// contexts, but stream.Release() nils CachedCtx, leaving the context
		// unreachable. H2 inline handlers use InlineCachedCtx instead.
		if s.IsH1() {
			s.CachedCtx = c
		}
	}
	c.pooled = false
	c.stream = s
	c.index = -1
	c.statusCode = 200
	// Every field a response method can write, cleared here and not only at
	// the release: a goroutine that kept the Context past its handler can call
	// one in the gap between the release and this request (celeris#1598). The
	// release leaves written set (see releaseContext); a late SetHeader,
	// Redirect or Abort leaves its header or its abort; a late BufferResponse,
	// CaptureResponse or OnRelease leaves extended state, which resetExtended
	// clears. Without this the request inherited them: its own response was
	// refused as already written, and it was never answered.
	c.written = false
	c.aborted = false
	c.bytesWritten = 0
	c.respHeaders = c.respHeaders[:0]
	if c.extended {
		c.resetExtended()
	}
	c.maxFormSize = DefaultMaxFormSize
	if s.IsH1() {
		// context.Background(), set here as before: a detached HTTP/1
		// handler may call Context() after the engine has released the
		// stream, so Context() must not read it then.
		c.ctx = s.Context()
	}
	// On HTTP/2 c.ctx stays nil: Context() asks the stream for its context
	// only when something wants it, so a request that never does allocates
	// none (celeris#836).
	c.extractRequestInfo()
	return c
}

func releaseContext(c *Context) {
	// Idempotent: a second release is a no-op. Returning one Context to
	// contextPool twice lets two concurrent Get calls hand the SAME object
	// to two goroutines (celeris#512); the symptom then surfaces in whatever
	// unrelated code next draws from the pool, which makes it very hard to
	// trace back. Callers that release both explicitly and via a cleanup
	// hook land here.
	if c.pooled {
		return
	}
	if keptContextCheck && !testhooks.ReuseContexts.Load() {
		retireContext(c)
		return
	}
	// If the context is cached on the stream for reuse, reset but
	// do not return to the pool. The stream owns its lifecycle.
	//
	// Detached contexts (Server-Sent Events, WebSocket) are released
	// from a goroutine that fires when the user-handler signals
	// done(). At that point the engine's request-side stream cleanup
	// may already be running (std engine: deferred Stream.Release in
	// Bridge.ServeHTTP; iouring/epoll: closeConn → CloseH1 →
	// stream.Release). Reading c.stream.CachedCtx here races those
	// writers — and the caching optimisation is irrelevant for a
	// detached context anyway because the conn is single-use SSE /
	// long-lived WS, not pooled keep-alive H1. Always pool the
	// Context directly in that case; see celeris#273 for the failure
	// mode the race detector pinned.
	cached := !c.detached && c.stream != nil && c.stream.CachedCtx == c
	c.reset()
	// Released, the Context reads as written until acquireContext hands it
	// to the next request: a goroutine that kept it past its handler (without
	// Detach) and calls Blob, NoContent, Redirect, FlushResponse or Hijack
	// now gets ErrResponseWritten from the test each of them makes first,
	// before it can touch the stream reset has cleared (celeris#1598). Nothing
	// reads written between here and acquireContext: the collector has read
	// the status before the release, and the onRelease hooks ran in reset.
	// Before the Put: the next Get must find the store done.
	c.written = true
	if !cached {
		c.pooled = true
		contextPool.Put(c)
	}
}

// retireContext is the release of a race or validation build (celeris#1575):
// the Context is never handed to another request. Its onRelease functions run
// first, while it is still valid (they may call its methods). Then it is
// poisoned, so that every exported method called on it from now on panics
// (panicIfKept), and reset as in every build: multipart files removed, kept
// StreamWriters ended, the stream replaced by the read-only stand-in. It is
// marked written and pooled, so a second release does nothing, and it is not
// put into the pool: acquireContext takes a new Context in these builds.
//
// What released() means here: true from this point on, forever. No method
// called by a user reaches a test of it, because panicIfKept panics first; it
// is read only by the module's own paths that run after a release (a second
// release, and celeristest.ReleaseContext's testStream).
func retireContext(c *Context) {
	for i := len(c.onRelease) - 1; i >= 0; i-- {
		func() {
			defer func() { _ = recover() }()
			c.onRelease[i]()
		}()
	}
	clear(c.onRelease)
	c.onRelease = c.onRelease[:0]
	c.poison.set()
	c.reset()
	c.written = true
	c.pooled = true
}

func (c *Context) extractRequestInfo() {
	// H1 dispatch primes Stream.Method / Stream.Path directly so we skip
	// the s.Headers walk entirely. For H2 streams the pseudo-headers
	// still arrive via HPACK in s.Headers — fall back to the headers
	// walk in that case.
	if c.stream.Method != "" {
		c.method = c.stream.Method
		p := c.stream.Path
		if i := strings.IndexByte(p, '?'); i >= 0 {
			c.path = p[:i]
			c.rawQuery = p[i+1:]
		} else {
			c.path = p
		}
		return
	}

	headers := c.stream.Headers

	// Direct index access: H2 HPACK usually places :method first and
	// :path second.
	if len(headers) >= 2 &&
		len(headers[0][0]) > 1 && headers[0][0][1] == 'm' &&
		len(headers[1][0]) > 1 && headers[1][0][1] == 'p' {
		c.method = headers[0][1]
		p := headers[1][1]
		if i := strings.IndexByte(p, '?'); i >= 0 {
			c.path = p[:i]
			c.rawQuery = p[i+1:]
		} else {
			c.path = p
		}
		return
	}

	// Fallback: scan all headers (non-standard ordering or malformed).
	for _, h := range headers {
		switch h[0] {
		case ":method":
			c.method = h[1]
		case ":path":
			p := h[1]
			if i := strings.IndexByte(p, '?'); i >= 0 {
				c.path = p[:i]
				c.rawQuery = p[i+1:]
			} else {
				c.path = p
			}
		}
	}
}

// Next executes the next handler in the chain. It returns the first non-nil
// error from a downstream handler, short-circuiting the remaining chain.
// Middleware can inspect or swallow errors by checking the return value.
//
// A handler that answers the request ends the chain: once it has written the
// response, had it captured by a buffering middleware (compress, etag,
// cache, ...) or taken the connection over (Detach, Hijack), the handlers
// after it do not run, although it returned without calling Next and
// without Abort. So a middleware that serves its own paths (swagger, pprof,
// healthcheck, static, cors' preflight) wins over a route that also
// matches the request (celeris#927). A handler that returns without
// answering and without calling Next still lets the chain continue.
func (c *Context) Next() error {
	if keptContextCheck {
		c.panicIfKept("Next")
	}
	c.index++
	for c.index < int16(len(c.handlers)) {
		if err := c.handlers[c.index](c); err != nil {
			return err
		}
		if c.answered() {
			// Every enclosing Next stops too.
			c.index = abortIndex
			return nil
		}
		c.index++
	}
	return nil
}

// answered reports whether a handler has answered the request: written the
// response, had a buffering middleware capture it, or taken the connection
// over.
func (c *Context) answered() bool {
	return c.written || c.buffered || c.detached
}

// Abort prevents pending handlers from being called.
// Does not write a response. Use AbortWithStatus to abort and send a status code.
func (c *Context) Abort() {
	if keptContextCheck {
		c.panicIfKept("Abort")
	}
	c.index = abortIndex
	c.aborted = true
}

// AbortWithStatus calls Abort and writes a status code with no body.
// It returns the error from NoContent for propagation.
func (c *Context) AbortWithStatus(code int) error {
	if keptContextCheck {
		c.panicIfKept("AbortWithStatus")
	}
	c.Abort()
	return c.NoContent(code)
}

// IsAborted returns true if the handler chain was aborted.
func (c *Context) IsAborted() bool {
	if keptContextCheck {
		c.panicIfKept("IsAborted")
	}
	return c.aborted
}

// Context returns the request's context.Context. The returned context is
// always non-nil; it defaults to the stream's context. On HTTP/2 that context
// is cancelled with the stream (the client resets it or goes away, on every
// engine, std included), and it stays cancelled after the request is over: the
// stream is pooled, its context is not (celeris#836). On HTTP/1 it is
// context.Background() on every engine: an HTTP/1 client that disconnects does
// not cancel it. [ToHandler] is the exception: there it ends with the
// request's context (r.Context()), on HTTP/1 as well.
func (c *Context) Context() context.Context {
	if keptContextCheck {
		c.panicIfKept("Context")
	}
	if c.ctx != nil {
		return c.ctx
	}
	if c.stream != nil {
		return c.stream.Context()
	}
	return context.Background()
}

// SetContext sets the request's context. The provided ctx must be non-nil.
// On a released Context (a goroutine kept it past its handler) it does
// nothing: on HTTP/2 the next request's acquire does not set ctx, so the
// value would reach that request (celeris#1598).
func (c *Context) SetContext(ctx context.Context) {
	if keptContextCheck {
		c.panicIfKept("SetContext")
	}
	if c.released() {
		return
	}
	c.ctx = ctx
}

// released reports whether the Context has been released and not yet handed
// to its next request: its stream is the read-only stand-in (celeris#1598).
// Request accessors need no test (they read empty values from the stand-in);
// what would store into the stream, or leave state the next acquire does not
// clear, tests this first.
func (c *Context) released() bool { return c.stream == stream.Released() }

// WorkerID returns the numeric ID of the event-loop worker handling this
// request, or -1 if no worker identity is available (std engine, tests
// constructing a Context without a Server, etc.). Handlers forwarding a
// DB or cache call through a celeris driver pool can pass this to the
// driver's WithWorker option to pin the pool conn to the same CPU,
// preserving per-request locality end-to-end:
//
//	import "github.com/goceleris/celeris/driver/postgres"
//
//	func handler(c *celeris.Context) error {
//	    ctx := postgres.WithWorker(c.Context(), c.WorkerID())
//	    row, err := pool.QueryContext(ctx, "SELECT ...")
//	    ...
//	}
//
// Epoll and io_uring engines populate this at accept time; the std
// engine (all platforms) returns -1 because Go's runtime scheduler
// picks the goroutine and there is no meaningful worker identity.
func (c *Context) WorkerID() int {
	if keptContextCheck {
		c.panicIfKept("WorkerID")
	}
	if c.workerIDSet {
		return int(c.workerID)
	}
	// Fallback for synthetic contexts (tests etc.) that came in
	// pre-populated via context.WithValue without going through
	// routerAdapter.HandleStream. Production hot path uses the field
	// above and never reaches this Value() walk.
	// An HTTP/2 stream's own context carries no values, so it is not asked
	// for (that would make it).
	if c.ctx == nil {
		return -1
	}
	id, _ := ctxkit.WorkerIDFrom(c.ctx)
	return id
}

// StartTime returns the time at which request processing began. Set once by
// the framework before the handler chain runs, so all middleware share the
// same timestamp without calling time.Now() independently.
func (c *Context) StartTime() time.Time {
	if keptContextCheck {
		c.panicIfKept("StartTime")
	}
	// Materialize lazily from the raw stamp set by routerAdapter.HandleStream
	// (internal/mono's clock). mono.Time gives the true wall time of the stamp with
	// a monotonic reading, so (once the clock is monotonic, celeris#1178) time.Since(c.StartTime()) (the logger, metrics and
	// otel latencies) ignores steps of the wall clock. Most requests never call
	// StartTime(), so this one clock read is deferred off the hot path.
	if c.startTime.IsZero() && c.startTimeNs != 0 {
		c.startTime = mono.Time(c.startTimeNs)
	}
	return c.startTime
}

// Set stores a key-value pair for this request.
func (c *Context) Set(key string, value any) {
	if keptContextCheck {
		c.panicIfKept("Set")
	}
	c.extended = true
	c.keys[key] = value
}

// Get returns the value for a key.
//
// Consults c.keys first (values set via [Context.Set]), then the
// dedicated string storage from [Context.SetString] and
// [Context.SetRequestID]. The any-interface boxing on fallback paths
// is re-done per Get call, so celeris-ecosystem code prefers the typed
// [Context.GetString] and [Context.RequestID] getters for zero-alloc
// reads.
func (c *Context) Get(key string) (any, bool) {
	if keptContextCheck {
		c.panicIfKept("Get")
	}
	if v, ok := c.keys[key]; ok {
		return v, ok
	}
	if c.stringKeys != nil {
		if s, ok := c.stringKeys[key]; ok {
			return s, true
		}
	}
	if key == RequestIDKey && c.requestID != "" {
		return c.requestID, true
	}
	return nil, false
}

// Keys returns a copy of all key-value pairs stored on this context.
// Returns nil if no values have been set. The map is a copy; the values in
// it are the stored values themselves, so a string that came from the
// request (a request ID, an API key, a token) is still a view of the
// receive buffer on epoll, io_uring and Adaptive and must be copied before
// it is kept past the handler (see the package documentation).
//
// Keys with the prefix "celeris." are reserved for the framework and its
// middleware: compress, static and etag set two of them while a request is in
// flight (so that the 304 of a compressed response carries the tag its 200
// does), and they show up here. Do not use the prefix for your own keys; a
// handler that sets one of them changes only how the ETag of its own response
// is weakened.
func (c *Context) Keys() map[string]any {
	if keptContextCheck {
		c.panicIfKept("Keys")
	}
	n := len(c.keys) + len(c.stringKeys)
	if c.requestID != "" {
		if _, inMap := c.stringKeys[RequestIDKey]; !inMap {
			if _, inKeys := c.keys[RequestIDKey]; !inKeys {
				n++
			}
		}
	}
	if n == 0 {
		return nil
	}
	cp := make(map[string]any, n)
	for k, v := range c.keys {
		cp[k] = v
	}
	for k, v := range c.stringKeys {
		if _, clash := cp[k]; !clash {
			cp[k] = v
		}
	}
	if c.requestID != "" {
		if _, clash := cp[RequestIDKey]; !clash {
			cp[RequestIDKey] = c.requestID
		}
	}
	return cp
}

// RequestID returns the canonical request ID for this context, set by
// middleware/requestid via [Context.SetRequestID]. Empty when no
// requestid middleware is installed or it skipped this request.
//
// Prefer this over Get(RequestIDKey) in celeris-ecosystem middleware:
// the underlying storage avoids the any-interface boxing that c.Get
// has to re-create on every call.
func (c *Context) RequestID() string {
	if keptContextCheck {
		c.panicIfKept("RequestID")
	}
	return c.requestID
}

// SetRequestID stores the canonical request ID for this context. The
// value is exposed via both [Context.RequestID] (zero-alloc, preferred)
// and Get(RequestIDKey) (back-compat; re-boxes per call).
func (c *Context) SetRequestID(id string) {
	if keptContextCheck {
		c.panicIfKept("SetRequestID")
	}
	c.extended = true
	c.requestID = id
}

// SetString stores a string value on the context under key. Unlike
// [Context.Set], the value is kept in typed string storage — no
// any-interface boxing alloc per call.
//
// Reads: pair with [Context.GetString] for zero-alloc access. [Context.Get]
// falls back to the string storage, but re-boxes the string into an
// any on each call.
func (c *Context) SetString(key, value string) {
	if keptContextCheck {
		c.panicIfKept("SetString")
	}
	c.extended = true
	if c.stringKeys == nil {
		c.stringKeys = make(map[string]string, 2)
	}
	c.stringKeys[key] = value
}

// GetString returns the string value stored under key by
// [Context.SetString], or ("", false) if absent. Also falls back to
// any-typed values written via [Context.Set] for back-compat, and to
// [Context.SetRequestID] when key == [RequestIDKey].
//
// Unlike Gin's single-return GetString, celeris returns ("", false)
// on absent keys so callers can distinguish "never set" from "set to
// empty string".
func (c *Context) GetString(key string) (string, bool) {
	if keptContextCheck {
		c.panicIfKept("GetString")
	}
	if c.stringKeys != nil {
		if s, ok := c.stringKeys[key]; ok {
			return s, true
		}
	}
	if v, ok := c.keys[key]; ok {
		if s, ok := v.(string); ok {
			return s, true
		}
	}
	if key == RequestIDKey && c.requestID != "" {
		return c.requestID, true
	}
	return "", false
}

// OnRelease registers a function to be called when this Context is released
// back to the pool. Callbacks fire in LIFO order (like defer), before fields
// are cleared, so context state is still accessible. Panics in callbacks are
// recovered and silently discarded. A function registered on a Context that
// was already released (a goroutine kept it past its handler) does not run at
// the end of the next request: that request's acquire drops it. On epoll,
// io_uring and Adaptive over HTTP/1.1, if the connection closes before another
// request, it can run once, at the engine's release on the close, with the
// Context's state already cleared (celeris#1598).
func (c *Context) OnRelease(fn func()) {
	if keptContextCheck {
		c.panicIfKept("OnRelease")
	}
	c.extended = true
	c.onRelease = append(c.onRelease, fn)
}

func (c *Context) reset() {
	// Only an extended request has release functions (OnRelease marks it). They
	// run first, and resetExtended refuses the request's StreamWriters and waits
	// for a head that another goroutine is copying out of the Context
	// (endStreamWriters, celeris#1770): all before any field such a head reads
	// is written below.
	if c.extended {
		c.releaseExtended()
	}
	// Not nil: the read-only stand-in (stream.Released), so a goroutine that
	// kept the Context reads empty request values in the gap instead of
	// dereferencing a nil stream (celeris#1598). Context.released tests it.
	c.stream = stream.Released()
	c.trustedNets = nil
	c.index = -1
	// Clear handler references so closures can be GCed, but only when
	// the slice is owned by this context (backed by handlerBuf or a
	// SetHandlers allocation). The production path assigns the router's
	// pre-composed chain directly; nilling those would corrupt shared state.
	if len(c.handlers) > 0 && cap(c.handlers) <= len(c.handlerBuf) &&
		&c.handlers[:cap(c.handlers)][0] == &c.handlerBuf[0] {
		for i := range c.handlers {
			c.handlers[i] = nil
		}
	}
	if cap(c.handlers) > 64 {
		c.handlers = nil
	} else {
		c.handlers = c.handlers[:0]
	}
	if n := len(c.params); n > 0 {
		clear(c.paramBuf[:n])
	}
	c.params = c.paramBuf[:0]
	c.ctx = nil
	c.method = ""
	c.path = ""
	c.rawQuery = ""
	c.fullPath = ""
	c.unmatchedAllow = ""
	c.statusCode = 200
	if n := len(c.respHeaders); n > 0 {
		// When a middleware stack emits more response headers than respHdrBuf
		// holds (secure + cache + ratelimit + etag + ... can exceed it),
		// append() has moved respHeaders onto a heap backing array. Retain it
		// as respHdrScratch and reuse it next request rather than dropping it
		// (which forced a fresh alloc on every header-heavy request). The cap
		// check is the correct discriminator: cap<=len(respHdrBuf) means
		// respHeaders is still the inline buffer, so clear only its used
		// prefix; a larger cap is a heap array, clear its full length. (This
		// also removes the old clamp that papered over a
		// clear(respHdrBuf[:n>len]) bounds panic.)
		if cap(c.respHeaders) > len(c.respHdrBuf) {
			clear(c.respHeaders)
			c.respHdrScratch = c.respHeaders
		} else {
			clear(c.respHdrBuf[:n])
		}
	}
	if c.respHdrScratch != nil {
		c.respHeaders = c.respHdrScratch[:0]
	} else {
		c.respHeaders = c.respHdrBuf[:0]
	}
	c.written = false
	c.aborted = false
	c.hijacked = false
	c.respMulti = false
	c.bytesWritten = 0
	c.maxFormSize = 0
	c.requestID = ""
	c.workerID = 0
	c.workerIDSet = false
	c.startTimeNs = 0
	c.startTime = time.Time{}
}

// releaseExtended is what an extended request's release does before reset
// writes the other fields: its release functions, the last registered first, and
// then resetExtended.
//
//go:noinline
func (c *Context) releaseExtended() {
	for i := len(c.onRelease) - 1; i >= 0; i-- {
		func() {
			defer func() { _ = recover() }()
			c.onRelease[i]()
		}()
	}
	c.resetExtended()
}

// resetExtended clears the state that only an extended request sets (see
// Context.extended). releaseExtended calls it for every extended request, and
// acquireContext when a call on the Context in the gap after its release (a
// goroutine that kept it) set extended state again (celeris#1598).
func (c *Context) resetExtended() {
	clear(c.keys)
	if c.stringKeys != nil {
		clear(c.stringKeys)
	}
	c.queryCache = nil
	c.queryCached = false
	c.queryErr = nil
	c.cookieCache = c.cookieCache[:0]
	c.cookieCached = false
	if c.multipartForm != nil {
		_ = c.multipartForm.RemoveAll()
		c.multipartForm = nil
	}
	c.formParsed = false
	c.formErr = nil
	c.formValues = nil
	c.captureBody = false
	c.sent = 0
	c.recordedStatus = 0
	// Retain the capturedBody backing array across pool cycles so the
	// next Buffer/Capture request's append doesn't start from nil.
	// Cap retention at 64 KiB so an outlier response doesn't bloat
	// every pooled Context forever.
	if cap(c.capturedBody) > capturedBodyMaxRetained {
		c.capturedBody = nil
	} else {
		c.capturedBody = c.capturedBody[:0]
	}
	c.capturedStatus = 0
	c.capturedType = ""
	c.bufferDepth = 0
	c.buffered = false
	// After the onRelease hooks (they run first, in reset), which may
	// still end a stream through its writer.
	// The nil is stored only over a writer: a request that took none costs a
	// test here and no atomic store.
	if c.streamWriter != nil {
		c.endStreamWriters()
		c.clearStreamWriter()
		// Set only on a request with a writer. After endStreamWriters: a
		// Close that no longer finds it set finds its writer refused. A load
		// first, so only a request that set it stores.
		if c.endByDone.Load() {
			c.endByDone.Store(false)
		}
		if c.interimOnly.Load() {
			c.interimOnly.Store(false)
		}
	}
	c.streamTakenOnly = false
	c.handlerFailed = false
	c.donePanicked = false
	// Loaded first, as beforeSend below: a request that used no StreamWriter and
	// registered no function stores nothing. A store of the value already there
	// gives no reader anything to wait for, and what another goroutine must see
	// of this release, it sees through the writer's refusal (endStreamWriters
	// above) and through the pool.
	if c.streamUsed.Load() {
		c.streamUsed.Store(false)
	}
	c.detached = false
	c.detachGen = 0
	c.detachDone = nil
	c.detachSnap = nil
	c.clientIPOverride = ""
	c.schemeOverride = ""
	c.hostOverride = ""
	for i := range c.onRelease {
		c.onRelease[i] = nil
	}
	c.onRelease = c.onReleaseBuf[:0]
	// reset clears it too; here for a SetRequestID made in the gap, which
	// marks the Context extended (celeris#1598).
	c.requestID = ""
	if c.beforeSend.Load() != nil {
		c.beforeSend.Store(nil)
	}
	c.beforeSendChain = nil
	c.extended = false
}

// releaseUpgrade is the OnRelease function that UpgradeWebSocket registers. When
// the request did not call Detach, it clears the WebSocket hooks through the
// stream's setters (celeris#1775): the error handler, the idle deadline, the
// detach-close function and the delivery callback. A detached (live) WebSocket
// and a hijacked connection are not touched.
func (c *Context) releaseUpgrade() {
	// First, so that a hook that panics does not leave it set.
	c.upgraded = false
	if c.detached || c.hijacked {
		return
	}
	s := c.stream
	if s.OnWSSetError != nil {
		s.OnWSSetError(nil)
	}
	if s.OnWSSetIdleDeadline != nil {
		s.OnWSSetIdleDeadline(0)
	}
	if s.OnWSDetachClose != nil {
		s.OnWSDetachClose(nil)
	}
	if s.OnWSUpgrade != nil {
		s.OnWSUpgrade(nil)
	}
}

// beforeSendChain runs the functions registered on a Context in registration
// order, each exactly once: done counts those that completed.
type beforeSendChain struct {
	fns  []*func() error
	done int
	run  func() error // the chain as the Context's single pending function
}

func (h *beforeSendChain) step() error {
	for h.done < len(h.fns) {
		if err := (*h.fns[h.done])(); err != nil {
			return err
		}
		h.done++
	}
	return nil
}

// setBeforeSend registers fn to run before the first byte of the response can
// leave (ctxkit.BeforeSend), after the functions registered earlier. The first
// registration stores the caller's pointer as it is; the second builds the
// chain.
func (c *Context) setBeforeSend(fn *func() error) {
	c.extended = true
	cur := c.beforeSend.Load()
	switch {
	case cur == nil:
		c.beforeSendChain = nil
		c.beforeSend.Store(fn)
	case c.beforeSendChain == nil:
		h := &beforeSendChain{fns: []*func() error{cur, fn}}
		h.run = h.step
		c.beforeSendChain = h
		c.beforeSend.Store(&h.run)
	default:
		c.beforeSendChain.fns = append(c.beforeSendChain.fns, fn)
	}
}

// runBeforeSend runs the registered before-send functions, at the point where a
// response method is about to hand bytes to the engine and the response
// headers have not been read yet, so a function can still add or take back a
// header. Every caller tests c.beforeSend itself first, so a request that
// registered none pays one atomic load, a branch and no call. A function that
// returns an error stays pending, with those after it, and its error is
// returned, so the method that called it writes nothing and a later write asks
// again.
func (c *Context) runBeforeSend() error {
	fn := c.beforeSend.Load()
	if fn == nil {
		return nil
	}
	c.beforeSend.Store(nil)
	if err := (*fn)(); err != nil {
		c.beforeSend.Store(fn)
		return err
	}
	c.beforeSendChain = nil
	return nil
}

// detachSnapshot is what Detach allocates for a request, so non-detached
// requests pay no cost. headers is a copy of the response headers set before
// Detach, taken on the handler's goroutine: every head written for the
// detached request reads it (Context.headHeaders), never the live headers,
// which the handler's goroutine may go on changing (celeris#1770). status and
// elapsed are the response status and request elapsed time at the moment the
// detached handler signals completion via Detach's returned done().
//
// doneCalled and returned are the two halves of the end of a detached request
// (Context.endDetached): done stores the first and loads the second, the
// handler's return stores the second and loads the first, so whichever comes
// last sees both. They live here so that no other request pays for them.
type detachSnapshot struct {
	status     int
	elapsed    time.Duration
	headers    [][2]string
	doneCalled atomic.Bool
	returned   atomic.Bool
	// mu is held by a call made on a writer between the two (lateCall), and
	// taken before the response is ended, so that the end waits for it. late
	// is the refusal that sends such a call there (Context.guardWriters).
	mu   sync.Mutex
	late error
	// writer is the request's StreamWriter as the handler's goroutine may
	// read it while a detached goroutine takes one (Context.takenWriter).
	writer atomic.Pointer[StreamWriter]
	// fail is set when the handler returned an error or panicked after Detach:
	// the answer the request gets if no final response has been sent when the
	// response ends.
	fail *detachFailure
}

// detachFailure is the failure of a detached request. code and msg are written
// on the handler's goroutine before the handler returns. sent is the status of
// the answer the server gave for it, zero if it gave none, written by whoever
// answers and read by the goroutine that records the request.
type detachFailure struct {
	code int
	msg  string
	sent int
}

// recorded is the status a middleware records for a request: for one whose
// chain returned err with no response of its own yet, the status the default
// error handling answers it with (errorAnswer), kept for the request's other
// records; otherwise the Context's own. A StreamWriter that has been used is
// read through streamUsed only: on a detached request the writer is its
// goroutine's.
func (c *Context) recorded(err error) int {
	// A response of its own, written, buffered or taken over, is what the
	// client gets, whatever an inner middleware recorded. A StreamWriter taken
	// and not used is not one: the error is still answered (celeris#835).
	// detached first, as in reclaimUnusedStreamWriter.
	if c.buffered || c.hijacked || c.upgraded || c.streamUsed.Load() ||
		c.written && (c.detached || !c.streamTakenOnly || c.interimOnly.Load()) {
		return ctxkit.WireStatus(c.statusCode)
	}
	if err != nil {
		code, _ := errorAnswer(err)
		// What goes on the wire: a status outside 100 to 999 is sent as 500.
		c.recordedStatus, c.extended = uint16(ctxkit.WireStatus(code)), true
	}
	if c.recordedStatus != 0 {
		return int(c.recordedStatus)
	}
	return ctxkit.WireStatus(c.statusCode)
}
