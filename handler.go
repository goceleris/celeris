package celeris

import (
	"context"
	"errors"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/safefmt"
	"github.com/goceleris/celeris/validation"
)

type routerAdapter struct {
	server *Server
	// notFoundChain and methodNotAllowedChain answer a request no route
	// matches (celeris#852, celeris#156): the global middleware, then the
	// custom NotFound / MethodNotAllowed handler or the built-in answer
	// (newUnmatchedChain). Built by buildUnmatchedChains when Start
	// installs the adapter; nil on a bare adapter (tests), where
	// handleUnmatched builds them per request.
	notFoundChain         []HandlerFunc
	methodNotAllowedChain []HandlerFunc
	// optionsChain answers an OPTIONS request to a path that has routes but
	// no OPTIONS route (celeris#421): the global middleware, so a CORS
	// middleware installed with Server.Use answers its preflight, then
	// autoOptions. Built by doPrepare; nil on a bare adapter (tests), where
	// handleUnmatched builds it per request.
	optionsChain []HandlerFunc
	errorHandler func(*Context, error)
}

// autoOptions is the end of optionsChain: 200 with Content-Length: 0 and the
// Allow header handleUnmatched already set (RFC 9110 §9.3.7: a successful
// OPTIONS response without content MUST carry Content-Length: 0, which std's
// net/http would otherwise replace with chunked framing).
func autoOptions(c *Context) error {
	c.SetHeader("content-length", "0")
	return c.NoContent(200)
}

// newOptionsChain is the global middleware followed by autoOptions, which
// answers only if no middleware has (a CORS preflight's 204 is not answered
// again: answerUnlessAnswered, celeris#852).
func newOptionsChain(middleware []HandlerFunc) []HandlerFunc {
	chain := make([]HandlerFunc, 0, len(middleware)+1)
	chain = append(chain, middleware...)
	return append(chain, answerUnlessAnswered(autoOptions))
}

// buildUnmatchedChains builds the chains a request no route matches runs,
// once, when Start installs the adapter. The global middleware runs for
// unmatched requests too, whether or not a NotFound / MethodNotAllowed
// handler is set (celeris#852).
//
// Those chains can block an engine worker as a route's can. So where the
// server dispatches async at all (the AsyncHandlers default, or a route that is
// .Async() under the sync default, celeris#886) and they run more than the
// built-in answer, an unmatched request is dispatched adaptively: inline until
// a run blocks, then async (router.unmatchedAdaptive). Without that, every 404
// from a blocking global middleware (a remote session store, an auth upstream)
// would stall the worker and every connection on it, and it has no .Async()
// mark to carry.
func (a *routerAdapter) buildUnmatchedChains() {
	s := a.server
	a.notFoundChain = newUnmatchedChain(s.middleware, s.notFoundHandler, builtinNotFound)
	a.methodNotAllowedChain = newMethodNotAllowedChain(s.middleware, s.methodNotAllowedHandler)
	// Written only when true, and only when the default is async or a route is:
	// Server.AsyncHandlers, which a driver opened WithEngine may call while
	// Start runs, reads the flag only when neither is so (it returns on the
	// config flag, and hasAsyncRoutes tests asyncRouteCount before the flag),
	// and then nothing writes it.
	if (s.router.defaultAsync || s.router.asyncRouteCount > 0) &&
		(len(s.middleware) > 0 || s.notFoundHandler != nil || s.methodNotAllowedHandler != nil) {
		s.router.unmatchedAdaptive = true
	}
}

// newUnmatchedChain is the chain a request no route matches runs
// (celeris#852): the global middleware ([Server.Use]), so logger, metrics,
// otel and requestid see the request and a middleware that serves its own
// paths (swagger, pprof, debug, healthcheck, metrics' endpoint, static)
// answers them, then custom (the NotFound or MethodNotAllowed handler), or
// builtin when custom is nil. The end of the chain answers only if nothing
// before it has (answerUnlessAnswered).
func newUnmatchedChain(middleware []HandlerFunc, custom, builtin HandlerFunc) []HandlerFunc {
	end := builtin
	if custom != nil {
		end = custom
	}
	chain := make([]HandlerFunc, 0, len(middleware)+1)
	chain = append(chain, middleware...)
	return append(chain, answerUnlessAnswered(end))
}

// newMethodNotAllowedChain is newUnmatchedChain for a 405, whose end sets the
// Allow header before the NotFound-like handler runs (withAllow).
func newMethodNotAllowedChain(middleware []HandlerFunc, custom HandlerFunc) []HandlerFunc {
	end := builtinMethodNotAllowed
	if custom != nil {
		end = custom
	}
	return newUnmatchedChain(middleware, withAllow(end), nil)
}

// withAllow sets the Allow header of the 405 under way (handleUnmatched
// stored it in c.unmatchedAllow) and runs h, so only a 405 answered by h
// carries it. A middleware that answers first (an auth 401, a rate limit's
// 429) sends none: celeris#889.
func withAllow(h HandlerFunc) HandlerFunc {
	return func(c *Context) error {
		if c.unmatchedAllow != "" {
			c.SetHeader("allow", c.unmatchedAllow)
		}
		return h(c)
	}
}

// answerUnlessAnswered runs h only if no handler before it in the chain has
// answered the request: written the response, had it captured by a buffering
// middleware (compress, etag, cache, ...) or taken the connection over.
// [Context.Next] already ends the chain when a handler that answered returns
// (celeris#927); this also covers a middleware that answers and then calls
// Next itself. Without it the not-found answer would run after such a
// middleware: on the wire the first write wins, but a buffered page would be
// overwritten by the 404, and the handler's ErrResponseWritten would reach
// every middleware above it.
func answerUnlessAnswered(h HandlerFunc) HandlerFunc {
	return func(c *Context) error {
		if c.written || c.buffered || c.detached {
			return nil
		}
		return h(c)
	}
}

// builtinNotFound and builtinMethodNotAllowed are the answers to an unmatched
// request when no NotFound / MethodNotAllowed handler is set. They write
// through the Context, as a route handler does, so buffering middleware sees
// the response; the end of a 405 chain sets its Allow header (withAllow).
func builtinNotFound(c *Context) error {
	c.dropContentFields()
	return c.Blob(404, "text/plain", []byte("404 Not Found"))
}

func builtinMethodNotAllowed(c *Context) error {
	c.dropContentFields()
	return c.Blob(405, "text/plain", []byte("405 Method Not Allowed"))
}

func (a *routerAdapter) HandleStream(ctx context.Context, s *stream.Stream) error {
	c := acquireContext(s)
	// Prefer the engine's worker-local cached "now" (set on the stream
	// by populateCachedStream from H1State.NowNs) over a per-request
	// time.Now() vDSO. Falls back to time.Now() for synthetic / std-engine
	// streams that didn't go through populateCachedStream.
	if s.StartTimeNs != 0 {
		// Store the raw stamp (internal/mono's clock) and only materialize a
		// time.Time (mono.Time) when c.StartTime() is actually called (rare — the
		// per-request hot path only needs the stamp for the duration computation
		// in recoverAndRelease).
		c.startTimeNs = s.StartTimeNs
	} else {
		t := time.Now()
		c.startTime = t
		c.startTimeNs = mono.FromTime(t) // t is the clock read above: no second read
	}
	c.trustedNets = a.server.trustedNets

	// Propagate engine-supplied worker affinity into the celeris.Context.
	// Prefer the value stashed on the stream (set by the engine at accept
	// time on the per-conn cached H1State and copied to the stream by
	// populateCachedStream) — that's a direct field load. Fall back to
	// ctxkit for streams that didn't go through populateCachedStream
	// (synthetic test contexts, std engine path).
	if s.WorkerIDSet {
		c.workerID = s.WorkerID
		c.workerIDSet = true
	} else if ctx != nil {
		if wid, ok := ctxkit.WorkerIDFrom(ctx); ok {
			c.workerID = int32(wid)
			c.workerIDSet = true
		}
	}

	if a.server.config.MaxFormSize != 0 {
		c.maxFormSize = a.server.config.MaxFormSize
	}

	// WriteTimeout is enforced at the engine level via periodic timeout checks
	// (epoll/iouring) or http.Server.WriteTimeout (std), avoiding per-request
	// timer allocations.

	defer a.recoverAndRelease(c, s)

	// Run pre-routing middleware before route lookup. Pre-middleware may modify
	// c.method or c.path (e.g. URL rewriting, method override). If any
	// pre-middleware aborts, skip routing entirely.
	if len(a.server.preMiddleware) > 0 {
		c.handlers = a.server.preMiddleware
		c.index = -1
		// Error AND abort: error wins — handleError still runs, then we
		// flush any buffered body.
		// Marked for the middleware that must know it is under Server.Pre. A
		// panic clears the mark in recoverAndRelease.
		c.preRouting = true
		err := c.Next()
		c.preRouting = false
		if err != nil {
			a.handleError(c, s, err)
			if c.buffered && !c.written {
				c.bufferDepth = 1
				_ = c.FlushResponse()
			}
			return nil
		}
		// Pure abort (handler wrote a response and called Abort with no
		// error), or a pre-middleware that answered the request without
		// Abort (celeris#927): skip routing and flush.
		if c.IsAborted() || c.answered() {
			if c.buffered && !c.written {
				c.bufferDepth = 1
				_ = c.FlushResponse()
			}
			// A pre-middleware that stopped the request and sent nothing is
			// answered as a handler that sent nothing is, with the headers it set
			// (celeris#1788; a detached one: recoverAndRelease on std and
			// HTTP/2). A writer it only took marks the response written too.
			if (!c.written || c.streamTakenOnly) && !c.detached {
				c.answerStopped(s)
			}
			return nil
		}
		// Reset for the actual handler chain.
		c.handlers = nil
		c.index = -1
	}

	// Per-connection route cache: keep-alive connections that hit the
	// same static method+path on every request can skip the static-route
	// map lookup. Only valid when the lookup produced no params (a fully
	// static route — dynamic routes need fresh params each time).
	//
	// strings.Clone on cache fill: c.method and c.path may alias the H1
	// recv buffer, which is reused on the next request. Cloning gives
	// the cache a stable backing array so the byte-wise compare on the
	// next request reads the right bytes. Allocates once per conn (per
	// route fill); amortized across the entire keep-alive session.
	var handlers []HandlerFunc
	var fullPath string
	if cached, ok := s.CachedRouteHandlers.([]HandlerFunc); ok &&
		s.CachedRouteMethod == c.method && s.CachedRoutePath == c.path {
		handlers = cached
		fullPath = s.CachedRouteFullPath
	} else {
		var routeAsync bool
		n := len(c.params)
		handlers, fullPath, routeAsync = a.server.router.find(c.method, c.path, &c.params)
		if handlers == nil && c.method == "HEAD" {
			// celeris#421: HEAD without a HEAD route runs the GET route.
			handlers, fullPath, routeAsync = a.server.router.findHEADAsGET(c.path, &c.params, n)
		}
		if handlers != nil && len(c.params) == 0 {
			s.CachedRouteMethod = strings.Clone(c.method)
			s.CachedRoutePath = strings.Clone(c.path)
			s.CachedRouteHandlers = handlers
			s.CachedRouteFullPath = fullPath
			s.CachedRouteAsync = routeAsync
		}
	}

	if handlers == nil {
		// celeris#852: timed and promoted like an adaptive route (below)
		// while router.unmatchedAdaptive is learning; one key for all
		// unmatched requests (unmatchedAdaptiveKey).
		if rt := a.server.router; rt.unmatchedAdaptive && rt.adaptiveLearning(unmatchedAdaptiveKey) {
			hook := s.OnDetach != nil // a snapshot: the stream is not read after a detach
			start := time.Now()
			a.handleUnmatched(c, s)
			// An upgrade or a detach that left the loop is not a measurement of
			// a blocking handler, and a wait for the peer's window is not part
			// of one; see the route's block below.
			dur := ownRunTime(c, s, hook, time.Since(start))
			switch {
			case c.detached && hook && !c.hijacked:
				// not classified
			case dur > unmatchedImmediateThreshold:
				// One run over unmatchedImmediateThreshold (10 ms, not the
				// route's 2 ms): see the constant. A run between
				// adaptivePromoteThreshold and it goes to the streak below.
				rt.promoteRouteImmediate(unmatchedAdaptiveKey)
			default:
				if dur > adaptivePromoteThreshold {
					// The loop's own budget of slow time (unmatchedBudget): touched
					// on a slow run only, so a fast run reads nothing new. An HTTP/2
					// stream carries no worker id, so on HTTP/2 the budget is one
					// slot for the whole server (the std engine shares one too).
					rt.recordUnmatchedSlowRun(c.workerID, c.workerIDSet, dur)
				}
				rt.recordInlineRun(unmatchedAdaptiveKey, dur > adaptivePromoteThreshold)
			}
			return nil
		}
		a.handleUnmatched(c, s)
		return nil
	}

	c.handlers = handlers
	c.fullPath = fullPath

	// celeris#356: an adaptive route (inherited the AsyncHandlers=true default)
	// runs INLINE here until observed to block. Time this inline run; if the
	// handler chain exceeds adaptivePromoteThreshold it is genuinely blocking,
	// so promote the route to async dispatch — future requests then run on a
	// goroutine instead of stalling the event-loop worker. Non-adaptive configs
	// (no AsyncHandlers default) hit the empty-map fast path and skip timing.
	rt := a.server.router
	if rt.adaptiveRoutes[fullPath] && rt.adaptiveLearning(fullPath) {
		hook := s.OnDetach != nil // a snapshot: the stream is not read after a detach
		start := time.Now()
		err := c.Next()
		dur := ownRunTime(c, s, hook, time.Since(start))
		switch {
		case c.detached && hook && !c.hijacked:
			// A run that ends in an upgrade or an SSE detach on a native HTTP/1
			// stream (the stream has the engine's detach hook: the handler handed
			// the connection over and returned) is not a measurement of a blocking
			// handler, so it is not classified at all: no promotion, no streak, no
			// settle count. Its window is the upgrade request, which on a loaded
			// host usually measures the thread waiting for a CPU, and a promotion
			// would leave the connection on a dispatch goroutine for life, as a
			// detached connection never reverts. So the classifier never moves a
			// WebSocket or SSE upgrade to a goroutine: a route whose code before
			// the upgrade blocks is marked .Async() by its owner. A route that
			// only ever sees upgrades stays in learning, timed on every request
			// (two clock reads), as before.
			//
			// Not exempt: a hijacked run (Hijack, then Detach, is allowed: the
			// connection has left the engine and its handler usually runs the
			// session inline), and a detach on a stream with no hook (for example
			// HTTP/2), whose handler goes on serving the stream inline on the loop
			// thread after Detach: a blocking run, timed as a plain one.
		case !hook && dur > adaptivePromoteThreshold && rt.isStreamRoute(c.method, fullPath):
			// An HTTP/2 stream of an sse.New route runs on the h2 worker pool
			// for as long as the stream lasts (celeris#1505). Its length says
			// nothing about the route's HTTP/1 requests, which a promotion
			// would move to a dispatch goroutine, so it is not classified.
		case dur > adaptiveBlockingThreshold:
			// Over the blocking bar, so taken as a blocking I/O round-trip:
			// promote on the first such run rather than waiting for
			// adaptivePromoteStreak slow runs (a busy host can push a CPU run
			// over the bar too: see adaptiveBlockingThreshold).
			rt.promoteRouteImmediate(fullPath)
		default:
			rt.recordInlineRun(fullPath, dur > adaptivePromoteThreshold)
		}
		if err != nil {
			a.handleError(c, s, err)
		}
	} else if err := c.Next(); err != nil {
		a.handleError(c, s, err)
	}
	if c.buffered && !c.written {
		c.bufferDepth = 1
		_ = c.FlushResponse()
	}
	// A handler that returned without answering is answered with an empty 200,
	// as net/http does and as the unmatched paths below do, including one that
	// took a StreamWriter and never used it (celeris#889). The native HTTP/1
	// engines would otherwise send nothing, and the next response on the
	// connection would be read as this request's. Only their writer asks for it
	// (the std engine's net/http and HTTP/2's processor answer by themselves, but
	// without the Context's headers, so their writers are given them here,
	// answerAtReturn, celeris#1788). A detached or hijacked request answers for
	// itself (hijack marks the response written); on std and HTTP/2 a detached one
	// is answered at its return all the same (recoverAndRelease).
	if !c.detached && s.ResponseWriter != nil {
		// One test per branch a request takes: a response written whole (c.written
		// set, no writer taken: nearly every request) tests !c.written (as before)
		// and streamTakenOnly, the load reclaimUnusedStreamWriter made first and
		// still makes only for a request that took a writer; nothing else is read
		// for it (celeris#1766).
		answer := !c.written
		if !answer && c.streamTakenOnly {
			if c.reclaimUnusedStreamWriter() {
				answer = true
			} else if sw := c.streamWriter; sw != nil && sw.bytesWritten.Load() == 0 {
				// A writer was taken on an unwritten response and used only in ways
				// that put nothing on the wire (a Flush on an upgraded connection
				// that was not detached: streamUsed is set, so the reclaim above
				// does not take it): the native HTTP/1 writer's own
				// state says whether the response began, and a response that did
				// not is answered like one the handler never touched. A begun
				// response is ended as before; a Close already answered (it holds a
				// refusal). (Three loads and no call for a response that began and
				// wrote bytes, the common streamed request.)
				c.answerUnbegunWriter(sw)
			}
		}
		if answer {
			if _, ok := s.ResponseWriter.(interface{ NeedsEmptyAnswer() }); ok {
				c.statusCode = 200
				_ = s.ResponseWriter.WriteResponse(s, 200, emptyAnswerHeaders(c, s.Method == "HEAD"), nil)
				c.written = true
			} else {
				c.answerAtReturn(s)
			}
		}
	}
	return nil
}

// answerStopped is the end of HandleStream's answer for a request a
// pre-middleware stopped: the empty 200 for one that put nothing on the wire,
// on every engine (celeris#1788). The route path writes the same rules in line,
// where a plain request runs them. Cold.
//
//go:noinline
func (c *Context) answerStopped(s *stream.Stream) {
	if s.ResponseWriter == nil {
		return
	}
	if c.written && !c.reclaimUnusedStreamWriter() {
		// A writer was taken on an unwritten response and used.
		if sw := c.streamWriter; sw != nil && sw.bytesWritten.Load() == 0 {
			c.answerUnbegunWriter(sw)
		}
		return
	}
	if _, ok := s.ResponseWriter.(interface{ NeedsEmptyAnswer() }); !ok {
		c.answerAtReturn(s)
		return
	}
	c.statusCode = 200
	_ = s.ResponseWriter.WriteResponse(s, 200, emptyAnswerHeaders(c, s.Method == "HEAD"), nil)
	c.written = true
}

// answerAtReturn gives the std engine's and HTTP/2's writers (stream.ReturnAnswerer)
// the empty 200 of a handler that sent nothing, or only interim (1xx) heads, with
// the headers it set, as the native HTTP/1 engines answer it (celeris#1788). A
// detached request's are those set before Detach, as on every head it sends. It
// does nothing for any other writer, once a final head went out, or on a
// hijacked or upgraded connection. It runs on the handler's goroutine at its
// return; for a detached request it writes no field of the Context, which is its
// goroutine's. Cold.
//
//go:noinline
func (c *Context) answerAtReturn(s *stream.Stream) {
	ra, ok := s.ResponseWriter.(stream.ReturnAnswerer)
	if !ok || s.GetHeadersSent() && !c.finalHeadOwed() || c.hijacked || c.upgraded {
		return
	}
	ra.AnswerEmptyAtReturn(s, emptyAnswerHeadersOf(c.headHeaders(), headRequest(s)))
	if !c.detached {
		c.statusCode, c.written = 200, true
	}
}

// answerWriterUnbegun is the end of an unmatched or OPTIONS chain that took a
// StreamWriter and used it with nothing on the wire: closed first, or sent only
// interim (1xx) heads. It is answered as a route's is, with the headers set on
// the Context (celeris#1788). Cold.
//
//go:noinline
func (c *Context) answerWriterUnbegun() {
	if c.detached || !c.streamUsed.Load() && !c.interimOnly.Load() {
		return
	}
	if sw := c.streamWriter; sw != nil && sw.bytesWritten.Load() == 0 {
		c.answerUnbegunWriter(sw)
	}
}

// finalHeadOwed reports that only interim (1xx) heads went out through a
// StreamWriter, so that the request still owes its final answer.
func (c *Context) finalHeadOwed() bool {
	return c.interimOnly.Load() && !c.streamUsed.Load()
}

// emptyAnswerHeaders is the header list of an empty answer given for a handler
// that sent none: the headers it set, and a content-length that agrees with
// the empty body: 0. A content-length of its own is dropped, as two differing
// ones are a framing error (RFC 9112 section 6.3); a HEAD keeps the size its
// handler declared for a GET (RFC 9110 section 9.3.2), with no second one.
func emptyAnswerHeaders(c *Context, head bool) [][2]string {
	hdrs := make([][2]string, 0, len(c.respHeaders)+1)
	declared := false
	for _, h := range c.respHeaders {
		if strings.EqualFold(h[0], "content-length") {
			if !head || declared {
				continue
			}
			declared = true
		}
		hdrs = append(hdrs, h)
	}
	if !declared {
		hdrs = append(hdrs, [2]string{"content-length", "0"})
	}
	if len(c.respHeaders) > 0 {
		// A handler header keeps its name beside the length (celeris#1811).
		hdrs = bodylessHeaders(hdrs, head)
	}
	return hdrs
}

// ownRunTime is dur, the duration of a timed run of s's chain, without the
// time the run's writes waited for the peer's HTTP/2 window (celeris#886). A
// stream on the worker pool because its connection is over the outbound budget
// blocks in its response write until the peer grants window (celeris#893):
// counted as the handler's time, a client that reads late would promote any
// adaptive route to async dispatch, for every connection.
//
// A run no longer than adaptivePromoteThreshold is fast whatever it waited, so
// the stream is asked only above it. It is not asked either after a hijack, or
// after a detach that left the loop (hook): the stream is not read then, and
// the caller does not classify the latter.
func ownRunTime(c *Context, s *stream.Stream, hook bool, dur time.Duration) time.Duration {
	if dur <= adaptivePromoteThreshold || c.hijacked || (c.detached && hook) {
		return dur
	}
	return dur - s.SendWaited()
}

// adaptivePromoteThreshold is the inline handler duration that counts as a
// "slow" run for adaptive promotion (celeris#356). A non-blocking handler —
// even a heavy middleware chain — returns in tens of microseconds; a blocking
// one (DB/cache round-trip) takes hundreds of µs to ms. The bar sits well above
// the CPU-bound range so a transient GC/scheduling burst cannot push a
// CPU-bound chain over it for adaptivePromoteStreak consecutive runs and
// wrongly promote it to the slower async path — a 50µs bar did exactly that,
// intermittently collapsing iouring-async chain-fullstack (celeris#364).
// Genuinely-blocking routes are marked .Async() explicitly (opting out of
// adaptive); auto-promotion is a safety net for an unmarked handler that blocks
// on EVERY request.
const adaptivePromoteThreshold = 300 * time.Microsecond

// adaptiveBlockingThreshold is the inline duration meant to mark a blocking
// I/O round-trip rather than CPU work under contention. A single inline run
// over this bar promotes the route IMMEDIATELY, skipping the
// adaptivePromoteStreak hysteresis — a genuinely-blocking handler that an
// operator forgot to mark .Async() then stalls a worker for at most one request
// instead of adaptivePromoteStreak of them. The bar sits above the wall-clock of
// a CPU-bound chain on an idle host, but a busy host can push a short run over
// it (hosted CI measured 2.6 to 6 ms for a handler that holds 0.7 ms), by a
// GC pause, a preemption or a wait for a CPU. A route promoted that way is
// dispatched to a goroutine until the promotion expires (adaptivePromoteTTL)
// and is then timed inline again, which is the designed answer: it costs a
// dispatch, not a wrong response. The 300µs/streak path still handles the
// borderline 300µs–2ms band.
const adaptiveBlockingThreshold = 2 * time.Millisecond

// unmatchedImmediateThreshold is adaptiveBlockingThreshold for the unmatched
// key only (celeris#886): one inline run of the unmatched chain over it
// promotes the key at once. It is 10 ms, not 2 ms, because every request no
// route matches shares ONE key, and a single run over 2 ms of such a chain is
// far more often a GC pause or a preemption on a busy loop than a blocking
// chain. A diagnostic on the hosted runners found that 22 of 22 promotions of
// the unmatched key in 6 windows were one run of 2.0 to 4.1 ms, each held on
// the goroutine path for adaptivePromoteTTL. A chain that blocks for 10 ms or
// more still promotes after one run. One that blocks for 0.3 to 10 ms
// promotes after adaptivePromoteStreak CONSECUTIVE runs over
// adaptivePromoteThreshold, as a route in that band does. The streak is one
// count for the key, and a fast unmatched run resets it, so a chain that
// blocks only on some unmatched requests, between fast ones, is not promoted
// by the streak or by one run, and holds the loop for that one run each time
// (up to 10 ms; up to 2 ms before this constant), unless the per-loop budget
// of recordUnmatchedSlowRun promotes it (10 ms of slow runs within 100 ms on
// one loop). A route's key keeps adaptiveBlockingThreshold.
// Internal: not a Config field, not an option.
const unmatchedImmediateThreshold = 10 * time.Millisecond

// The budget (unmatchedBudget, router.go) must not be under the single-run
// bar, or one run between them would promote through the budget and lower the
// bar: this does not compile if it is. It sits here, with the bar.
const _ = uint64(unmatchedBudget - unmatchedImmediateThreshold)

// adaptivePromoteStreak is how many CONSECUTIVE slow inline runs promote an
// adaptive route to async. The consecutive requirement (a fast run resets the
// streak) makes a one-off cold start / GC pause harmless, while a handler that
// blocks on every request promotes within a handful of requests.
const adaptivePromoteStreak = 8

// adaptiveSettleStreak is how many CONSECUTIVE fast inline runs SETTLE an
// adaptive route (celeris#361): proven non-blocking, it is removed from the
// timed path so the hot loop stops paying two time.Now() vDSO calls per
// request forever. High enough that only consistently-static routes settle (a
// slow run resets the streak); at scale a static route settles in well under a
// millisecond. A genuinely-blocking handler should be marked .Async() — it
// promotes long before it could settle.
const adaptiveSettleStreak = 256

// adaptivePromoteTTL bounds how long a promotion lasts before the route is
// re-evaluated inline (celeris#364). Promotion is otherwise terminal — a
// promoted route runs async and is never re-timed — so a CPU-bound chain that
// was falsely promoted by a transient load/jitter spike (inline wall-clock
// crossing adaptivePromoteThreshold under worker contention, not actual
// blocking) stayed on the ~32%-slower async path until restart. After the TTL
// the route runs inline again and re-settles if fast, or re-promotes within
// adaptivePromoteStreak runs if genuinely blocking. The clock is read only for
// already-promoted routes, so the fast path is unaffected.
const adaptivePromoteTTL = 5 * time.Second

// adaptiveSettleTTL bounds how long a SETTLED classification lasts before the
// route is re-timed (celeris#592). Settling is otherwise TERMINAL — a settled
// route is dropped from the timed path (adaptiveLearning short-circuits on
// `settled`) and the only statement that ever removed it again was an explicit
// .Async()/.Sync() at registration — so a route that settled while its backend
// was fast (a sub-300µs store call) and whose backend LATER turns slow kept
// running inline on the engine worker for every request, forever, pinning the
// worker and queueing every other connection on it behind the blocking call
// (measured under celeris#589: 20/20 runs on both native engines ended
// settled, never promoted, with an unrelated /ping on the same worker stalled
// in 100% of samples at a ~1.2 s median).
//
// Mirrors adaptivePromoteTTL so both terminal states are re-evaluated on the
// same cadence: the promoted set expires per-route on read, the settled set is
// cleared wholesale by a background ticker (router.startSettleReopener).
//
// Why a ticker instead of per-request sampling: the whole point of celeris#361
// was to take the two time.Now() vDSO calls OFF the settled hot path, so the
// re-timing decision must not put anything back on it — no counter, no clock
// read, no extra atomic. The fast path is byte-for-byte what it was: one
// sync.Map load in adaptiveLearning. The re-opener runs off-path on one
// per-server goroutine that wakes every adaptiveSettleTTL and clears the
// settled set.
//
// Cost, MEASURED (TestRouteAdaptive_SettleReopenCost, 200 re-opens per case).
// Clearing the settled set opens a gate that stays open until the FIRST
// re-timed run returns and stores `settled` again — the fast streak is
// deliberately not reset, so a route that is still fast re-settles on its very
// next run — and every inline run that passes the gate inside that window is
// timed. That is one timed run per CONCURRENTLY-EXECUTING inline handler, not
// one per tick and not one per request: an inline run occupies its engine
// worker for the whole run, so that worker's next request cannot start until
// the route has already re-settled. Timed runs per re-open at K concurrent
// inline runners, with the maximum seen in any single re-open in brackets:
//
//	darwin/arm64, 10 cores:  K=1 1.00 [1]  K=2 1.96 [2]  K=4 3.96 [4]  K=8 7.75 [8]
//	golang:1.27, 4 CPUs:     K=1 1.00 [1]  K=2 1.99 [2]  K=4 3.39 [4]  K=8 3.02 [8]
//
// The maximum is exactly K at every K on both; the 4-CPU mean falls below K
// from K=4 because only GOMAXPROCS runs are truly concurrent there, which is
// the same bound seen from the other side. One timed run costs a measured
// 124 ns more than a settled one in the container (116 ns on darwin/arm64) —
// two time.Now() calls plus recordInlineRun — so a route served inline by W
// workers pays W×~120 ns, under 1 µs, of extra CPU per adaptiveSettleTTL. As a
// share of traffic: at 1M req/s on one route with 4 workers that is ~3.4 timed
// runs per 5 s, about 1 request in 1.5 million.
//
// A route whose backend has turned slow is caught by the first re-timed run:
// 300µs–2ms feeds the adaptivePromoteStreak hysteresis, and anything over
// adaptiveBlockingThreshold promotes immediately. Worst-case detection latency
// is therefore adaptiveSettleTTL plus one request.
const adaptiveSettleTTL = 5 * time.Second

// recoverAndRelease handles panic recovery and context release. Extracted to a
// separate noinline function so that HandleStream's stack frame is not inflated
// by the deferred closure and debug.Stack() call (P5).
//
// Layering with middleware/recovery: this is the last-resort safety net.
// Panics from user handlers normally hit middleware/recovery (when
// installed) inside the chain, which converts them to errors before
// they reach this function. recover() here is for catastrophic cases
// where recovery middleware itself panics, isn't installed, or where
// pre-routing middleware panics outside the route chain. Custom panic
// handling (Sentry, structured 500 responses, etc.) belongs in
// middleware/recovery — this function's a.handlePanic is intentionally
// minimal.
//
//go:noinline
func (a *routerAdapter) recoverAndRelease(c *Context, s *stream.Stream) {
	if r := recover(); r != nil {
		c.preRouting = false
		a.handlePanic(c, s, r)
	}
	if c.detached {
		// The std engine and HTTP/2 end a detached request at its handler's
		// return: with nothing sent, it is answered here (celeris#1788). Before
		// the return is marked, so that a done on another goroutine cannot
		// answer first, without the headers.
		if snap := c.detachSnap; snap != nil && snap.fail != nil {
			c.answerFailureAtReturn(s, snap.fail)
		} else {
			c.answerAtReturn(s)
		}
		c.handlerReturned()
		go func() {
			<-c.detachDone
			c.completeDetached()
			c.closeDetached()
			if a.server.collector != nil {
				// Read the snapshot captured by Detach's done() callback
				// to avoid racing late writes from a handler that touched
				// the Context after calling done().
				status := 200
				var elapsed time.Duration
				if snap := c.detachSnap; snap != nil {
					if snap.status != 0 {
						status = snap.status
					}
					elapsed = snap.elapsed
					// The answer the server gave for a failure.
					if f := snap.fail; f != nil && f.sent != 0 {
						status = f.sent
					}
				}
				a.server.collector.RecordRequestSharded(uint32(c.workerID), elapsed, status)
			}
			releaseContext(c)
		}()
		return
	}
	if a.server.collector != nil {
		status := c.statusCode
		if status == 0 {
			status = 200
		}
		// Use the raw stamp: the difference of two readings of internal/mono's
		// clock, which a step of the wall clock does not move (celeris#1178).
		// This saves the detour through a time.Time.
		duration := time.Duration(mono.Now() - c.startTimeNs)
		a.server.collector.RecordRequestSharded(uint32(c.workerID), duration, status)
	}
	releaseContext(c)
}

// handlePanic logs the panic and, when nothing was sent and the request is not
// detached, writes a 500 response (a detached request's response is its
// taker's, celeris#852: the failure is recorded, and answered when the response
// ends with nothing sent). Separated from
// recoverAndRelease so debug.Stack() only runs when a panic actually occurs.
//
//go:noinline
func (a *routerAdapter) handlePanic(c *Context, s *stream.Stream, r any) {
	// validation.RecordPanic is a no-op in production (zero-cost stub
	// from validation/disabled.go); under -tags=validation it bumps
	// PanicCount, which probatorium reads via the unix socket to
	// assert that no panics escape the recover safety net.
	validation.RecordPanic()
	// Copies: Config.Logger's handler may keep the record (slog's
	// Record.Clone shares the strings), and on epoll and io_uring the method
	// and path are views of the connection's receive buffer, which the engine
	// reuses for the next request (celeris#732).
	a.server.logger().Error("handler panic recovered",
		"error", safefmt.Sprint(r),
		"method", strings.Clone(c.method),
		"path", strings.Clone(c.path),
		"stack", string(debug.Stack()),
	)
	// A detached request's Context is its taker's: the done func Detach
	// returned reads c.statusCode on the taker's goroutine for the metrics
	// snapshot, so a write here would race that read, and the status recorded
	// would be whichever ran first (celeris#1774). The taker's snapshot is what
	// the collector records: the status the taker set, or 200 if it set none.
	if !c.detached {
		c.statusCode = 500
	} else {
		c.detachFailed(500, "Internal Server Error")
	}
	// A StreamWriter taken but not used yet has sent nothing: the 500 still
	// goes out (celeris#835). A detached request's response is its taker's
	// (celeris#852).
	if !c.detached && (!c.written || c.reclaimUnusedStreamWriter()) && s.ResponseWriter != nil {
		hdrs := ownAnswerHeaders(c, 2)
		hdrs = append(hdrs, [2]string{"content-type", "text/plain"})
		hdrs = append(hdrs, [2]string{"cache-control", "no-store"})
		_ = s.ResponseWriter.WriteResponse(s, 500, hdrs, []byte("Internal Server Error"))
		c.written = true
	} else {
		// No 500 can follow a response that is under way: tell the HTTP/2
		// processor that a streamed one is broken off, so it resets the stream
		// instead of ending it at the handler's return (celeris#889).
		failResponse(c, s)
	}
}

// failResponse tells the engine that a streamed response under way was broken
// off by its handler, with the failure swallowed here: on HTTP/2 the processor
// resets the stream (Stream.FailResponse), on HTTP/1 the native engines close
// the connection without the last chunk (the writer's FailResponse), and the std
// engine aborts the request at the handler's return (FailAtReturn,
// celeris#1787). None may end the response as if it were whole: a truncated body
// must not look complete. A detached native request's writer belongs to its
// goroutine and is not touched; the std writer only records the failure, for the
// handler's return, which ends the response detached or not.
func failResponse(c *Context, s *stream.Stream) {
	s.FailResponse()
	if f, ok := s.ResponseWriter.(stream.ReturnFailer); ok {
		// Not what a writer born closed, or closed since, counted: a Close ended
		// the response whole, and what it was given was discarded.
		f.FailAtReturn(!c.detached && c.streamWriter != nil && c.streamWriter.bytesWritten.Load() > 0 &&
			c.streamWriter.refused.Load() != errClosed)
	}
	if c.detached {
		c.handlerFailed = true // completeDetached then does not end it (celeris#1770)
		return
	}
	if f, ok := s.ResponseWriter.(interface{ FailResponse() }); ok {
		f.FailResponse()
	}
}

func (a *routerAdapter) handleUnmatched(c *Context, s *stream.Stream) {
	var allowed []string
	if c.method == "OPTIONS" && !a.server.router.noAutoOPTIONS {
		// celeris#421: a path with routes but no OPTIONS route is answered
		// with what it allows (OPTIONS included). That list is never empty
		// for a routed path, so an empty one means the path has no route at
		// all: a 404, with no second walk of the method trees (celeris#889).
		if allowed = a.server.router.allowedMethods(c.path, ""); len(allowed) > 0 {
			a.answerOptions(c, s, strings.Join(allowed, ", "))
			return
		}
	} else {
		allowed = a.server.router.allowedMethods(c.path, c.method)
	}
	if len(allowed) > 0 {
		c.statusCode = 405
		c.fullPath = "<method-not-allowed>"
		allowVal := strings.Join(allowed, ", ")
		chain := a.methodNotAllowedChain
		if chain == nil {
			chain = newMethodNotAllowedChain(a.server.middleware, a.server.methodNotAllowedHandler)
		}
		// The end of the chain sets Allow (withAllow), not this function
		// before the middleware: a middleware's own answer (an auth 401)
		// must not tell the client which methods a path takes (celeris#889).
		c.unmatchedAllow = allowVal
		a.runUnmatched(c, s, chain)
		if !c.written && !c.detached && s.ResponseWriter != nil {
			// Nothing answered: a middleware aborted without writing, or
			// the custom handler wrote nothing.
			hdrs := ownAnswerHeaders(c, 2)
			hdrs = append(hdrs, [2]string{"content-type", "text/plain"})
			if !slices.ContainsFunc(c.respHeaders, func(h [2]string) bool { return h[0] == "allow" }) {
				hdrs = append(hdrs, [2]string{"allow", allowVal})
			}
			_ = s.ResponseWriter.WriteResponse(s, 405, hdrs, []byte("405 Method Not Allowed"))
			c.written = true
		}
	} else {
		c.statusCode = 404
		c.fullPath = "<unmatched>"
		chain := a.notFoundChain
		if chain == nil {
			chain = newUnmatchedChain(a.server.middleware, a.server.notFoundHandler, builtinNotFound)
		}
		a.runUnmatched(c, s, chain)
		if !c.written && !c.detached && s.ResponseWriter != nil {
			// Nothing answered: a middleware aborted without writing, or
			// the custom handler wrote nothing.
			hdrs := ownAnswerHeaders(c, 1)
			hdrs = append(hdrs, [2]string{"content-type", "text/plain"})
			_ = s.ResponseWriter.WriteResponse(s, 404, hdrs, []byte("404 Not Found"))
			c.written = true
		}
	}
}

// runUnmatched runs an unmatched request's chain (newUnmatchedChain) and,
// like HandleStream after a route's chain, flushes a response a buffering
// middleware captured and did not send.
func (a *routerAdapter) runUnmatched(c *Context, s *stream.Stream, chain []HandlerFunc) {
	c.handlers = chain
	a.handleError(c, s, c.Next())
	if c.buffered && !c.written {
		c.bufferDepth = 1
		_ = c.FlushResponse()
	}
	if c.streamTakenOnly {
		c.answerWriterUnbegun()
	}
}

// answerOptions runs optionsChain for an OPTIONS request the router answers
// itself (celeris#421). The Allow header is set before the chain runs, so it
// is on the response whether autoOptions or a middleware (a CORS preflight's
// 204, an authentication 401) writes it. That is intended: RFC 9110 §10.2.1
// allows Allow on any response (only a 405 must carry it), and an OPTIONS
// request asks what the path takes. The 405 path is the other way round, its
// Allow is set at the end of its chain (withAllow). See
// options_allow_rfc9110_889_test.go.
func (a *routerAdapter) answerOptions(c *Context, s *stream.Stream, allowVal string) {
	c.fullPath = "<options>"
	c.SetHeader("allow", allowVal)
	chain := a.optionsChain
	if chain == nil {
		chain = newOptionsChain(a.server.middleware)
	}
	c.handlers = chain
	a.handleError(c, s, c.Next())
	if c.buffered && !c.written {
		c.bufferDepth = 1
		_ = c.FlushResponse()
	}
	if !c.written && !c.detached && s.ResponseWriter != nil {
		// A middleware returned without writing and without calling Next.
		c.statusCode = 200
		_ = s.ResponseWriter.WriteResponse(s, 200, emptyAnswerHeaders(c, false), nil)
		c.written = true
	} else if c.streamTakenOnly {
		c.answerWriterUnbegun()
	}
}

func (a *routerAdapter) handleError(c *Context, s *stream.Stream, err error) {
	// A response marked written only because a StreamWriter was taken, with
	// nothing sent through it yet, is still answered (celeris#835): sse.New
	// takes the writer before OnConnect, whose rejection must reach the
	// client.
	if err == nil {
		return
	}
	if c.isWritten() && !c.reclaimUnusedStreamWriter() {
		// The response is under way and cannot be answered with the error. A
		// streamed one that ends here would be taken for whole by the HTTP/2
		// processor, which ends a response its handler did not close
		// (celeris#889): tell it the response is broken off.
		failResponse(c, s)
		if c.detached {
			c.detachFailed(errorAnswer(err))
		}
		return
	}
	if a.errorHandler != nil {
		// Every middleware has returned, so a BufferResponse level still
		// open (a FlushResponse with nothing to send does not end it) has
		// no one left to flush it: it would capture the handler's answer
		// and the client would get the default one instead.
		// What was buffered stays: the handler may send or read it.
		if !c.detached {
			c.bufferDepth = 0
		} else {
			// Its writes are refused (ErrDetached), so the request still gets
			// the default answer: recorded before it runs.
			c.detachFailed(errorAnswer(err))
		}
		a.errorHandler(c, err)
		if c.written {
			return
		}
	}
	if c.detached {
		// A request a middleware detached (WebSocket, SSE) is answered by
		// whoever took it over (celeris#852). A middleware that detaches and
		// returns ends the chain (celeris#927), but one that detaches and
		// calls Next lets a later handler's error reach here. The Context's
		// writers refuse a detached request (ErrDetached); the writes below
		// would not. If nothing has been sent when the response ends, the
		// error recorded here is the answer.
		c.detachFailed(errorAnswer(err))
		return
	}
	writeErrorResponse(c, s, err)
}

// writeErrorResponse answers err as the default error handling does: the
// headers the handler set before returning it (ownAnswerHeaders: all but
// content-type and content-length), text/plain, no-store, and the status and
// body of errorAnswer. ToHandler uses it too.
func writeErrorResponse(c *Context, s *stream.Stream, err error) {
	hdrs := ownAnswerHeaders(c, 2)
	hdrs = append(hdrs, [2]string{"content-type", "text/plain"})
	hdrs = append(hdrs, [2]string{"cache-control", "no-store"})
	code, msg := errorAnswer(err)
	c.statusCode = code
	if s.ResponseWriter != nil {
		_ = s.ResponseWriter.WriteResponse(s, code, hdrs, []byte(msg))
		c.written = true
	}
}

// detachFailed records the failure of a detached request: the status and the
// body of the default error answer, given if no final response has been sent
// when the response ends. A later one (a panic in the error handler) replaces
// it. msg is copied: it may be a view of the request. Only a detached request
// comes here.
//
//go:noinline
func (c *Context) detachFailed(code int, msg string) {
	if s := c.detachSnap; s != nil {
		s.fail = &detachFailure{code: code, msg: strings.Clone(msg)}
	}
}

// detachedErrorHeaders are the headers of a detached request's default error
// answer: writeErrorResponse's, from the response headers set before Detach.
func (c *Context) detachedErrorHeaders() [][2]string {
	set := c.headHeaders()
	hdrs := appendOwnAnswerHeaders(make([][2]string, 0, len(set)+2), set)
	hdrs = append(hdrs, [2]string{"content-type", "text/plain"})
	return append(hdrs, [2]string{"cache-control", "no-store"})
}

// answerFailureAtReturn is answerAtReturn for a detached request whose handler
// failed: on std and HTTP/2, where the response ends at the handler's return,
// one with no final response gets the default error answer. A response closed
// with nothing sent is answered with the empty 200, as without Detach. It runs
// on the handler's goroutine and writes no field of the Context. Cold.
//
//go:noinline
func (c *Context) answerFailureAtReturn(s *stream.Stream, f *detachFailure) {
	ra, ok := s.ResponseWriter.(stream.ReturnAnswerer)
	if !ok || s.GetHeadersSent() && !c.finalHeadOwed() || c.hijacked || c.upgraded {
		return
	}
	sent, closed := ra.AnswerFailureAtReturn(s, f.code, c.detachedErrorHeaders(), []byte(f.msg))
	if closed {
		c.answerAtReturn(s)
		return
	}
	f.sent = sent
}

// ownAnswerHeaders is the headers set on c, for an answer celeris writes
// itself (an error, a panic, the 404 or 405 nothing else answered), with room
// for extra more. A content-type and a content-length among them are left out:
// they described the response the handler meant to send, not this one, and a
// length longer than this body is a response that never completes
// (celeris#1811).
func ownAnswerHeaders(c *Context, extra int) [][2]string {
	return appendOwnAnswerHeaders(make([][2]string, 0, len(c.respHeaders)+extra), c.respHeaders)
}

// appendOwnAnswerHeaders appends set to hdrs without its content-type and
// content-length (see ownAnswerHeaders).
func appendOwnAnswerHeaders(hdrs, set [][2]string) [][2]string {
	for _, h := range set {
		if strings.EqualFold(h[0], "content-type") || strings.EqualFold(h[0], "content-length") {
			continue
		}
		hdrs = append(hdrs, h)
	}
	return hdrs
}

// errorAnswer is the status and body the default error handling gives an error
// a handler returned: an [HTTPError] answers with its code and message, a
// request that had to carry a body and carried none (ErrEmptyBody) with 400,
// anything else with 500. A binding or decode error is an HTTPError 400 already.
// The net/http bridge (ToHandler) answers the same way.
func errorAnswer(err error) (int, string) {
	var he *HTTPError
	switch {
	case errors.As(err, &he):
		return he.Code, he.Message
	case errors.Is(err, ErrEmptyBody):
		return 400, ErrEmptyBody.Error()
	default:
		return 500, "Internal Server Error"
	}
}

// RouteAsync reports whether the route matching method+path is configured
// for async dispatch. Implements stream.AsyncRouteResolver so the H2
// processor can choose inline vs. pooled handler execution per stream.
//
// path is a request target and may carry a query string (the H1 engines pass
// it as parsed): it is cut at the first '?', as Context.extractRequestInfo does
// for the router lookup, so both resolve the same route (celeris#857).
func (a *routerAdapter) RouteAsync(method, path string) bool {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	return a.server.router.routeAsync(method, path)
}

// HasAsyncRoutes reports whether any route opted into async dispatch.
func (a *routerAdapter) HasAsyncRoutes() bool {
	return a.server.router.hasAsyncRoutes()
}

// h2Routes is the routerAdapter as the HTTP/2 processor asks it on a server
// with a stream route (sse.New, see noteStreamRoute): the same routes, and a
// stream route is async too.
type h2Routes routerAdapter

// H2RouteResolver implements stream.H2RouteResolverProvider. A server with no
// stream route gives the processor the adapter itself, so its HTTP/2 streams
// cost what they would without stream routes. The processor asks as it is made,
// once for a connection: the routes are all registered by then (before Start).
func (a *routerAdapter) H2RouteResolver() stream.AsyncRouteResolver {
	if len(a.server.router.streamRoutes) == 0 {
		return a
	}
	return (*h2Routes)(a)
}

// RouteAsync reports whether an HTTP/2 stream for method+path runs on the h2
// worker pool. The processor passes the path without its query string.
func (h *h2Routes) RouteAsync(method, path string) bool {
	return h.server.router.h2RouteAsync(method, path)
}

// HasAsyncRoutes is true: there is a stream route to resolve.
func (h *h2Routes) HasAsyncRoutes() bool { return true }

// AsyncRouteCount returns the number of routes registered with .Async() or .UsesDriver().
// Engines expose this through Metrics().AsyncRoutes for diagnostics.
func (a *routerAdapter) AsyncRouteCount() int {
	return a.server.router.asyncRouteCount
}

var (
	_ stream.Handler                 = (*routerAdapter)(nil)
	_ stream.AsyncRouteResolver      = (*routerAdapter)(nil)
	_ stream.H2RouteResolverProvider = (*routerAdapter)(nil)
	_ stream.AsyncRouteResolver      = (*h2Routes)(nil)
)
