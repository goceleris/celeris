package std

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// Bridge implements http.Handler, bridging net/http requests to stream.Handler.
type Bridge struct {
	engine  *Engine
	handler stream.Handler
}

// ServeHTTP converts an http.Request to a stream.Stream, calls the handler, and writes the response.
func (b *Bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 2 && r.Method == "PRI" && r.RequestURI == "*" {
		// "PRI * HTTP/2.0" is the start of the HTTP/2 connection preface
		// (RFC 9113 3.4), never a request. It gets here when the connection
		// is not served as HTTP/2: Protocol HTTP1, or a preface with header
		// lines, which the prior-knowledge test of h2cHandler does not take.
		// The handler never sees it, as on the native engines, which answer
		// it 400 on Protocol HTTP1 (celeris#889). Not counted as a request,
		// nor as an HTTP/2 stream.
		w.Header().Set("Connection", "close")
		http.Error(w, "400 Bad Request", http.StatusBadRequest)
		return
	}
	if r.ProtoMajor == 2 {
		// An h2c stream: the drain waits for it (celeris#759), unless the
		// drain has ended, when nothing new may start (celeris#878).
		if !b.engine.enterH2Stream() {
			// Only a connection that handed itself over after the drain's
			// GOAWAY went out gets here. It is sent GOAWAY when this stream
			// ends: Connection: close makes the HTTP/2 server do it with
			// this response, on every build (net/http's server would also
			// do it once the connection is idle, x/net's legacy one reads
			// no such state from the server).
			w.Header().Set("Connection", "close")
			http.Error(w, "server is shutting down", http.StatusServiceUnavailable)
			return
		}
		defer b.engine.h2Streams.Add(-1)
		if b.engine.draining.Load() {
			// A connection that handed itself over after the drain began
			// missed the GOAWAY Shutdown sent at its start, and this is a
			// stream it opened after it. Connection: close makes the HTTP/2
			// server send the connection GOAWAY with this response, where
			// otherwise it would wait for the connection to go idle, which a
			// connection with a long stream open does not. The response is
			// still delivered.
			w.Header().Set("Connection", "close")
		}
	}
	// Counted here, past the h2 gate: an h2c request refused after the drain
	// is not one the engine served and is not in RequestCount.
	b.engine.metrics.reqCount.Add(1)

	// An h2c request gets an HTTP/2 stream, whose context ends when the
	// client resets the stream or goes away, as it does on the native
	// engines (celeris#949). An HTTP/1 request keeps the HTTP/1 stream, whose
	// context is context.Background() on every engine: no engine cancels it
	// when an HTTP/1 client leaves (SSE and WebSocket handlers are told
	// through OnWSDetachClose, below).
	var s *stream.Stream
	if r.ProtoMajor == 2 {
		s = stream.NewStream(1)
		defer s.Release()
		// The stream's context ends with the request's, once the handler asks
		// for it (Context.Context): nothing is registered with r.Context()
		// for a handler that never does (celeris#889). Release ends the
		// binding.
		s.BindParentContext(r.Context())
	} else {
		s = stream.NewH1Stream(1)
		defer s.Release()
	}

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

	hdrs = AppendRequestHeaders(hdrs, r.Header)
	s.Headers = hdrs

	if r.Body != nil && r.Body != http.NoBody {
		maxBodySize := b.engine.cfg.MaxRequestBodySize // 0 = unlimited (after WithDefaults)
		// A declared Content-Length over the limit is refused before a byte
		// of the body is read: the client may never send it, and the read
		// below would wait for the bytes (or for ReadTimeout). No length
		// declared (-1, chunked) keeps the read, which stops one byte past
		// the limit. The body is left unread, so on HTTP/1 the answer says
		// Connection: close: otherwise net/http reads up to 256 KiB of it
		// before it writes the answer. Not on HTTP/2, where it would end the
		// whole connection.
		if maxBodySize > 0 && r.ContentLength > maxBodySize {
			b.engine.metrics.errs.RequestBody.Add(1)
			if r.ProtoMajor == 1 {
				closeAfterUnreadBody(w)
			}
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		var body []byte
		var err error
		if maxBodySize > 0 {
			// Prevent int64 overflow: maxBodySize+1 wraps for MaxInt64.
			limit := maxBodySize
			if limit < math.MaxInt64 {
				limit++
			}
			body, err = io.ReadAll(io.LimitReader(r.Body, limit))
		} else {
			body, err = io.ReadAll(r.Body)
		}
		_ = r.Body.Close()
		if err != nil {
			b.engine.metrics.errs.RequestBody.Add(1)
			http.Error(w, "failed to read body", http.StatusBadRequest)
			return
		}
		if maxBodySize > 0 && int64(len(body)) > maxBodySize {
			b.engine.metrics.errs.RequestBody.Add(1)
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if len(body) > 0 {
			// body is a freshly-allocated slice from io.ReadAll; install
			// as zero-copy override so GetData avoids the Buffer.Write
			// memcpy (critical for large-body POSTs).
			s.SetRawBody(body)
		}
	}

	s.RemoteAddr = r.RemoteAddr
	s.SetProtoMajor(uint8(r.ProtoMajor))
	s.EndStream = true
	s.SetState(stream.StateHalfClosedRemote)

	rw := &stdResponseWriter{w: w, eng: b.engine}
	// A stream that detached (StreamDetached) hands back its deadlines and its
	// poke when the request is over, whichever way: a panic included.
	defer rw.streamEnded()
	s.ResponseWriter = rw

	// celeris#494 parity: the native engines tell detached-stream
	// middleware (SSE, WebSocket) that the peer went away through
	// H1State.OnDetachClose. On std the equivalent signal is r.Context(),
	// which net/http cancels when the client connection closes (and at the
	// latest when ServeHTTP returns). Expose it through the same
	// SetWSDetachClose hook so an SSE handler that only watches
	// client.Context() — heartbeat disabled, no Send to fail — is woken on
	// std too. OnDetach stays nil (EngineSupportsAsyncDetach() stays false,
	// SSE keeps running inline here) and OnWSSetError stays nil. The
	// AfterFunc registration is dropped when rctx ends, so nothing
	// outlives the request; s is pooled and Release() nils the hook.
	rctx := r.Context()
	s.OnWSDetachClose = func(fn func()) { context.AfterFunc(rctx, fn) }

	herr := b.handler.HandleStream(rctx, s)
	// The handler has returned: a goroutine that still calls the stream's
	// writer is refused from here on, before the answers below (and net/http's
	// own) use the response (see detachedWriter.markOver).
	rw.handlerReturned()
	if err := herr; err != nil {
		b.engine.metrics.errs.Handler.Add(1)
		if !s.GetHeadersSent() {
			http.Error(w, "handler error", http.StatusInternalServerError)
		}
		return
	}

	if !s.GetHeadersSent() {
		w.WriteHeader(http.StatusOK)
	}
}

// closeAfterUnreadBody is for an HTTP/1 answer that leaves the request's body
// unread (a declared length over the limit): the connection is closed after
// the answer, and net/http is told not to wait for the body first. Connection:
// close alone is not enough: net/http's finishRequest still reads up to 256
// KiB of an unread body (a declared length within that) before it closes, so a
// client that declared a body and never sent it kept the connection's
// goroutine until ReadTimeout (celeris#889). The read deadline, set to now,
// makes that read fail at once; it is the connection's, which is closed
// anyway, and the answer is written regardless. A writer that cannot set one
// (http.ErrNotSupported) leaves the connection as it was.
func closeAfterUnreadBody(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
}

// stdResponseWriter adapts http.ResponseWriter to stream.ResponseWriter.
//
// It is 24 bytes, as it was before the detach support (celeris#855): w is
// replaced by a *detachedWriter when the handler takes its StreamWriter or
// detaches, so a request that does neither pays nothing for it. eng, the engine whose request this is
// (the write timeout and the base context a detached stream is bounded by,
// see StreamDetached), takes the place of the flag that says whether the
// response has begun, which is the stream's headersSent: the bridge reads it
// to answer for a handler that wrote nothing.
type stdResponseWriter struct {
	w   http.ResponseWriter
	eng *Engine
}

func (rw *stdResponseWriter) WriteResponse(s *stream.Stream, status int, headers [][2]string, body []byte) error {
	h := rw.w.Header()
	if s.ProtoMajor() == 2 {
		AddH2ResponseFields(h, headers)
	} else {
		for _, hdr := range headers {
			h.Add(hdr[0], hdr[1])
		}
	}

	// Two headers are the writer's own; only more can name one of them twice.
	if len(headers) > 2 && (len(h["Content-Type"]) > 1 || len(h["Content-Length"]) > 1) {
		SetOneOfEach(h, s, headers)
	}

	if len(body) > 0 && h.Get("Content-Length") == "" {
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}

	// net/http panics on a status outside 100 to 999. A 200 needs no test.
	if status != http.StatusOK {
		status = ctxkit.WireStatus(status)
	}
	rw.w.WriteHeader(status)
	s.SetHeadersSent()

	if len(body) > 0 {
		if _, err := rw.w.Write(body); err != nil {
			return fmt.Errorf("write body: %w", err)
		}
	}

	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// Streaming support — stdResponseWriter implements stream.Streamer.

func (rw *stdResponseWriter) WriteHeader(s *stream.Stream, status int, headers [][2]string) error {
	if dw, ok := rw.w.(*detachedWriter); ok {
		return dw.streamHeader(s, status, headers)
	}
	headers = StreamHeadFields(status, headers)
	h := rw.w.Header()
	if s.ProtoMajor() == 2 {
		AddH2ResponseFields(h, headers)
	} else {
		for _, hdr := range headers {
			h.Add(hdr[0], hdr[1])
		}
	}
	if status != http.StatusOK {
		status = ctxkit.WireStatus(status)
	}
	rw.w.WriteHeader(status)
	s.SetHeadersSent()
	return nil
}

func (rw *stdResponseWriter) Write(_ *stream.Stream, data []byte) error {
	_, err := rw.w.Write(data)
	return err
}

func (rw *stdResponseWriter) Flush(_ *stream.Stream) error {
	if dw, ok := rw.w.(*detachedWriter); ok {
		return dw.flush()
	}
	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// AbortWrite implements stream.WriteAborter: the stream's owner ended it (a
// Close answer, celeris#1759). The write that a goroutine of a detached stream
// is parked in is not cut at once: it gets 2 s, and so does each write after it
// (detachedWriter.abortWrite), at every WriteTimeout, the negative one included
// (the watchdog that cuts at WriteTimeout does not run there). When a bound runs
// out the write is cut (detachedWriter.cutWrite) and the HTTP/2 server of x/net
// resets the stream (INTERNAL_ERROR). A hijacked stream is left alone. An abort
// that comes before the stream has detached (a Close answer given in OnConnect)
// is remembered by the detachedWriter and StreamDetached applies it; for a stream
// that never detaches it is never applied (no deadline machinery of ours).
// rw.w is not written after the handler has taken its StreamWriter (StreamTaken
// installs the detachedWriter; StreamDetached only fills it in), which comes
// before anything that calls this.
func (rw *stdResponseWriter) AbortWrite(_ *stream.Stream, _ uint64) {
	if dw, ok := rw.w.(*detachedWriter); ok {
		dw.abortWrite()
	}
}

func (rw *stdResponseWriter) Close(_ *stream.Stream) error {
	if dw, ok := rw.w.(*detachedWriter); ok {
		return dw.closed()
	}
	return nil
}

// StreamDetached implements stream.DetachNotifier. net/http arms a write
// deadline (WriteTimeout) for each request and keeps it armed while the
// handler runs: a response that takes longer than WriteTimeout fails its next
// write, so an SSE stream was cut at WriteTimeout while the native engines,
// which apply neither timeout to a detached connection, kept it open
// (celeris#855). The handler has detached, so this stream is the connection's:
// clear the write deadline, for this request only. net/http arms it again for
// the next request on the connection, so nothing is restored.
//
// Nothing then ends a stream whose client stays connected and reads nothing,
// so the stream's writes are bounded the way the WebSocket middleware bounds
// its own: a write that has not finished within WriteTimeout is failed, and
// when the drain budget runs out the writes fail (see detachedWrites). No deadline is set per
// write: a detached stream's Write and Flush only note when they started.
// Runs when a stream starts, never per request.
//
// The read deadline (ReadTimeout) is left alone: it never cuts a stream the
// bridge is serving. net/http clears it once it starts watching the
// connection for the client going away, which for the bodies the bridge reads
// whole is before the handler runs (HTTP/1), and on h2 it only closes the
// request body, which the bridge has read whole. The read arms of
// TestSSEStaysOpenPastServerTimeouts855 pin that. The error of the write
// deadline is ignored: a writer that cannot set one (http.ErrNotSupported) has
// none armed to clear.
//
// A writer whose connection was hijacked first is left alone: the connection
// is the caller's, so no deadline is armed on it, here or when the request
// ends. Context.Detach does not call this after a Hijack; the check keeps a
// direct caller from arming one.
func (rw *stdResponseWriter) StreamDetached() {
	var dw *detachedWriter
	switch w := rw.w.(type) {
	case *detachedWriter:
		dw = w // the handler took its StreamWriter first (StreamTaken): upgrade it
	case *hijackedWriter:
		// Hijack came first: the connection is the caller's, with no deadline
		// of ours on it, and none is armed here or when the request ends.
		return
	}
	inner := rw.w
	if dw != nil {
		// Not under wmu: a goroutine of the handler may be parked in a write
		// that holds it, and Detach must neither wait for it nor leave the
		// write deadline armed under it (as before the guard).
		if dw.d.Load() != nil || dw.hijacked.Load() {
			return // already detached, or the connection is the caller's
		}
		inner = dw.ResponseWriter
	}
	rc := http.NewResponseController(inner)
	_ = rc.SetWriteDeadline(time.Time{})
	d := &detachedWrites{rc: rc}
	if e := rw.eng; e != nil {
		// http.Server's own, which stdTimeout has made negative for "none".
		if e.server != nil && e.server.WriteTimeout > 0 {
			d.wt = e.server.WriteTimeout
		}
		if e.baseCtx != nil {
			d.stopPoke = context.AfterFunc(e.baseCtx, d.poke)
		}
	}
	if dw != nil {
		if !dw.d.CompareAndSwap(nil, d) {
			if d.stopPoke != nil {
				d.stopPoke() // another Detach was first
			}
			return
		}
		if dw.abortPending.Load() {
			dw.abortWrite() // a Close answer came before the detach (celeris#1759)
		}
		return
	}
	dw = &detachedWriter{ResponseWriter: rw.w}
	dw.d.Store(d)
	rw.w = dw
}

// StreamTaken implements stream.TakeNotifier: the handler took its
// StreamWriter, so a goroutine may come to hold it. The writer is guarded
// (detachedWriter) before that can happen, so a call made after the handler
// returned gets an error instead of reaching a response net/http has finished.
// A request that never takes a StreamWriter keeps net/http's writer as it is.
// Idempotent; Context.StreamWriter calls it from the handler's goroutine only.
func (rw *stdResponseWriter) StreamTaken() {
	switch rw.w.(type) {
	case *detachedWriter, *hijackedWriter:
		return
	}
	rw.w = &detachedWriter{ResponseWriter: rw.w}
}

// handlerReturned is called when the handler has returned, before the bridge
// writes anything of its own: later calls of a guarded writer are refused, and
// a write that a goroutine is parked in is cut (detachedWriter.markOver). A
// handler that failed with a response under way ends here
// (detachedWriter.returned).
func (rw *stdResponseWriter) handlerReturned() {
	if dw, ok := rw.w.(*detachedWriter); ok {
		dw.returned() // out of line, so that this stays inlined in ServeHTTP
	}
}

// FailAtReturn implements stream.ReturnFailer (celeris#1787). A response under
// way on a StreamWriter has a guarded writer (StreamTaken); any other is written
// whole, and there is nothing to cut.
func (rw *stdResponseWriter) FailAtReturn(wrote bool) {
	if dw, ok := rw.w.(*detachedWriter); ok {
		dw.failed, dw.wrote = true, wrote
	}
}

// AnswerEmptyAtReturn implements stream.ReturnAnswerer (celeris#1788): the empty
// 200 of a handler that sent nothing, with the headers the router built. A
// detached handler's goroutine may still hold the writer, so its later calls
// are refused first, as handlerReturned does right after. net/http sends the
// answer when ServeHTTP returns, so there is no Flush here.
func (rw *stdResponseWriter) AnswerEmptyAtReturn(s *stream.Stream, headers [][2]string) {
	w := rw.w
	if dw, ok := w.(*detachedWriter); ok {
		dw.markOver(true)
		dw.early = true
		w = dw.ResponseWriter
		if dw.final || dw.failedInterim() {
			// A goroutine's final head went out meanwhile, or returned owes
			// the 500 of a handler that failed after only 1xx heads.
			return
		}
		// Headers sent here are interim (1xx) ones only: the final answer is
		// still owed, and net/http takes it after them.
	} else if s.GetHeadersSent() {
		return
	}
	h := w.Header()
	if s.ProtoMajor() == 2 {
		AddH2ResponseFields(h, headers)
	} else {
		for _, hdr := range headers {
			h.Add(hdr[0], hdr[1])
		}
	}
	w.WriteHeader(http.StatusOK)
	s.SetHeadersSent()
}

// AnswerFailureAtReturn implements stream.ReturnAnswerer. As
// AnswerEmptyAtReturn, the later calls of a detached handler's goroutine are
// refused first. A failure behind interim heads only is answered by returned
// (failedInterim).
func (rw *stdResponseWriter) AnswerFailureAtReturn(s *stream.Stream, status int, headers [][2]string, body []byte) (int, bool) {
	dw, ok := rw.w.(*detachedWriter)
	if !ok {
		if s.GetHeadersSent() {
			return 0, false
		}
		_ = rw.WriteResponse(s, status, headers, body)
		return status, false
	}
	dw.markOver(true)
	dw.early = true
	switch {
	case dw.failedInterim():
		return http.StatusInternalServerError, false
	case dw.final:
		return 0, false
	case dw.ended:
		return 0, true
	}
	// Bounded as every write of a detached stream is (the watchdog): its own
	// write deadline is cleared.
	d := dw.begin()
	_ = (&stdResponseWriter{w: dw.ResponseWriter}).WriteResponse(s, status, headers, body)
	dw.done(d)
	return status, false
}

// streamEnded is called as the request's ServeHTTP returns (see
// detachedWrites.end): after a panic the handler's return has not run
// handlerReturned.
func (rw *stdResponseWriter) streamEnded() {
	if dw, ok := rw.w.(*detachedWriter); ok {
		dw.markOver(false)
		if d := dw.d.Load(); d != nil {
			d.end()
		}
	}
}

func (rw *stdResponseWriter) Hijack(s *stream.Stream) (net.Conn, error) {
	h, ok := rw.w.(http.Hijacker)
	if !ok {
		return nil, stream.ErrHijackNotSupported
	}
	conn, _, err := h.Hijack()
	if err == nil {
		conn = rw.eng.wrapHijacked(conn)
		s.SetHeadersSent()
		// A detached writer has ended its watchdog through its own Hijack. A
		// plain one is marked, so a Detach after the Hijack leaves it alone
		// (StreamDetached), as the hijacked connection is the caller's.
		// stdResponseWriter has no room for a flag (TestStdResponseWriterSize855).
		if _, detached := rw.w.(*detachedWriter); !detached {
			rw.w = &hijackedWriter{ResponseWriter: rw.w}
		}
	}
	return conn, err
}

// hijackedWriter stands in for a plain net/http writer after a successful
// Hijack (see stdResponseWriter.Hijack). It embeds the writer, so a Write
// after the Hijack still fails with net/http's http.ErrHijacked; it has no
// Unwrap, Flush or SetWriteDeadline of its own, so nothing reaches the
// hijacked connection through it. That includes Flush: a Flush on the
// stdResponseWriter after a Hijack is a no-op.
type hijackedWriter struct{ http.ResponseWriter }

// Hijack on a connection already hijacked: net/http's own answer.
func (*hijackedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrHijacked
}

var _ stream.Hijacker = (*stdResponseWriter)(nil)
var _ stream.Streamer = (*stdResponseWriter)(nil)
var _ stream.DetachNotifier = (*stdResponseWriter)(nil)
var _ stream.TakeNotifier = (*stdResponseWriter)(nil)
var _ stream.WriteAborter = (*stdResponseWriter)(nil)
var _ stream.ReturnAnswerer = (*stdResponseWriter)(nil)
var _ stream.ReturnFailer = (*stdResponseWriter)(nil)

// AppendRequestHeaders appends the fields of h to hdrs as the stream's request
// headers: names lowercased, and several Cookie lines joined into one field
// with "; ", as HTTP/2 delivers a request (celeris#889, celeris#944). net/http
// groups the lines of a name, so one strings.Join does it, in one pass
// however many lines there are.
func AppendRequestHeaders(hdrs [][2]string, h http.Header) [][2]string {
	for name, values := range h {
		lowerName := strings.ToLower(name)
		if lowerName == "cookie" && len(values) > 1 {
			hdrs = append(hdrs, [2]string{lowerName, strings.Join(values, "; ")})
			continue
		}
		for _, v := range values {
			hdrs = append(hdrs, [2]string{lowerName, v})
		}
	}
	return hdrs
}

// StreamHeadFields returns the fields a StreamWriter's head of the given status
// carries: headers without a content-length for a 1xx or 204 head, which never
// carries one (RFC 9110 section 8.6; net/http's HTTP/2 server would send the
// field it was given), and headers itself, no copy, for every other status (a
// 304 may carry one) or when there is none. Used by the streamers' WriteHeader
// only, not by the whole-response writers (celeris#1770).
func StreamHeadFields(status int, headers [][2]string) [][2]string {
	if status >= 200 && status != 204 {
		return headers
	}
	for i, h := range headers {
		if len(h[0]) == len("content-length") && strings.EqualFold(h[0], "content-length") {
			out := make([][2]string, i, len(headers)-1)
			copy(out, headers[:i])
			for _, h := range headers[i+1:] {
				if len(h[0]) != len("content-length") || !strings.EqualFold(h[0], "content-length") {
					out = append(out, h)
				}
			}
			return out
		}
	}
	return headers
}

// SetOneOfEach leaves h one content-type and one content-length line where the
// header list of a response named either more than once: those
// stream.OneOfEach picks from headers (celeris#1811). ToHandler uses it too.
func SetOneOfEach(h http.Header, s *stream.Stream, headers [][2]string) {
	// Only the native HTTP/1 parser sets Stream.Method: here the method is the
	// request's :method field.
	head := slices.Contains(s.Headers, [2]string{":method", "HEAD"})
	for _, hdr := range stream.OneOfEach(headers, head) {
		if strings.EqualFold(hdr[0], "content-type") || strings.EqualFold(hdr[0], "content-length") {
			h.Set(hdr[0], hdr[1])
		}
	}
}

// AddH2ResponseFields copies the handler's response fields into h for an
// HTTP/2 response, leaving out the fields HTTP/2 must not carry: the
// connection-specific ones (RFC 9113 section 8.2.2) and any field a connection
// value names (RFC 9110 section 7.6.1). Go's HTTP/2 server removes Connection
// and Transfer-Encoding itself but passes the others through (celeris#1712).
// The classification is the one the native engines' HTTP/2 writer uses
// (celeris#1695): stream.ConnectionSpecific and stream.OmittedOverH2.
//
// Only the handler's fields are filtered, not h: a Connection: close the bridge
// set itself on h (the drain GOAWAY, celeris#878) is not in headers and stays.
// A handler's own Connection: close is left out like any connection field, so it
// no longer ends the HTTP/2 connection. The callers use it for HTTP/2 only; an
// HTTP/1 response copies every field as before.
//
// The common response has no such field and costs one pass over headers to look
// for one, a length-and-first-byte test per field
// (stream.MayBeConnectionSpecific, inlined), and no allocation of its own; the
// fields are then added to h in a second loop. At the first field that is
// connection-specific the loop that looks stops, and the fields are added to h
// leaving out those stream.OmittedOverH2 names, in place of the plain loop.
func AddH2ResponseFields(h http.Header, headers [][2]string) {
	for _, hdr := range headers {
		if stream.MayBeConnectionSpecific(hdr[0]) && stream.ConnectionSpecific(hdr[0], hdr[1]) {
			for _, hdr := range headers {
				if !stream.OmittedOverH2(headers, hdr[0], hdr[1]) {
					h.Add(hdr[0], hdr[1])
				}
			}
			return
		}
	}
	for _, hdr := range headers {
		h.Add(hdr[0], hdr[1])
	}
}
