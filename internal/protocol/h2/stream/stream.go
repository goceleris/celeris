package stream

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var bufferPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// bgCtx is a cached context.Background() to avoid per-call interface boxing.
var bgCtx = context.Background()

func getBuf() *bytes.Buffer {
	b := bufferPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

var streamPool = sync.Pool{New: func() any {
	return &Stream{}
}}

// Stream flag bits packed into flags atomic.Uint32.
const (
	flagCancelled    uint32 = 1 << 0
	flagAsyncRunning uint32 = 1 << 1
	// flagReqDeadline marks a stream whose request deadline is armed
	// (Manager.ArmRequest): the request was not whole at its HEADERS, and
	// StartTimeNs holds the instant it was armed. The loop thread alone arms and
	// disarms it, under H2State.mu; takeLocked clears it with the stream.
	flagReqDeadline uint32 = 1 << 2
	// flagBudgetPool marks an inline-eligible stream that runs on the worker
	// pool only because its connection was over its outbound budget
	// (celeris#893). Its response never goes to its OutboundBuffer
	// (TryBufferOutbound): it all goes through the write queue, behind its
	// HEADERS.
	flagBudgetPool uint32 = 1 << 3
	// flagDetached marks a use that Context.Detach handed to a goroutine which
	// can outlive the handler. The stream is reset when its use ends but is not
	// returned to the pool: the Context (a detached one is never reset or
	// pooled by the router) keeps pointing at the object, and a pooled object
	// is the next request's, on any connection (celeris#904).
	flagDetached uint32 = 1 << 4
	// flagPlaceholder marks the idle stream a PRIORITY frame left in the
	// manager (Manager.CreatePlaceholder): it counts against the
	// connection's bound on placeholders until the stream is opened over it
	// (TryOpenStream) or taken out of the map (takeLocked, handleGoAway).
	flagPlaceholder uint32 = 1 << 5
	// flagStreamed marks a use whose response is a StreamWriter's
	// (NoteStreamHeader): its HEADERS went out without END_STREAM, so the
	// response is whole only once the handler closed the writer (flagRespEnded)
	// or, when it never did, once the processor has settled it at the handler's
	// return (Processor.settleStreamed). A response written whole
	// (WriteResponse) never sets it, so the hot path pays nothing.
	flagStreamed uint32 = 1 << 6
	// flagRespEnded marks a streamed response whose END_STREAM has been sent or
	// queued behind the buffered DATA (Manager.EndOutbound).
	flagRespEnded uint32 = 1 << 7
	// flagRespFailed marks a streamed response whose handler failed after the
	// headers were out, with the failure swallowed above the processor (the
	// router recovers a panic and cannot write its 500 over a committed
	// response; FailResponse): the response is truncated whatever it declared,
	// and the processor resets it instead of ending it.
	flagRespFailed uint32 = 1 << 8
	// flagAbortIntent marks a use whose owner has decided it is over (a Close
	// answer of the SSE package, Stream.AbortIntentUse, celeris#1759): a Write
	// parked for the peer's window then waits only while the peer keeps granting
	// it (awaitSendWindowRate, abortStallBound). Sticky until the stream's flags
	// are cleared with the stream. Set and read only by that cold wait.
	flagAbortIntent uint32 = 1 << 9
	// flagAbortReset marks a stream whose cancellation is the abort's own: the
	// reset the engine sent because the owner closed the stream and the peer then
	// granted no window (CancelFirstAbort). A peer's RST_STREAM and the stall
	// judge's verdict cancel the stream without it. Close reads it to tell its own
	// abort from them (Stream.AbortReset, celeris#1759).
	flagAbortReset uint32 = 1 << 10
	// flagFinalHead marks a use whose StreamWriter has sent its final head (a
	// status of 200 and up; NoteStreamHeader): a second head sends nothing
	// (celeris#1770). A 1xx sets flagStreamed only, so 103 then 200 stays legal.
	flagFinalHead uint32 = 1 << 11
	// flagClosedUnsent marks a detached use whose StreamWriter was closed with
	// no head sent (NoteClosedUnsent).
	flagClosedUnsent uint32 = 1 << 12
)

// Stream represents an HTTP/2 stream with its associated state and data.
type Stream struct {
	ID    uint32
	state atomic.Int32
	// WorkerID is the engine worker ID (0..NumWorkers-1) that owns this
	// stream's connection, or -1 when there is no meaningful worker identity
	// (e.g. the std engine where Go's runtime scheduler picks the goroutine).
	// Engines populate this once per connection at accept-time so handlers
	// can read affinity without a per-request ctx.Value() walk.
	WorkerID    int32
	WorkerIDSet bool
	// The one-byte flags below sit with WorkerIDSet, in the four bytes that
	// follow WorkerID: spread among the wider fields they cost 16 bytes of
	// padding, which BindParentContext's field (celeris#889) needs, in a
	// Stream that is exactly 1024 bytes, the edge of its malloc size class.
	lazyHeadersBuilt   bool
	pseudoMaterialized bool
	CachedRouteAsync   bool // resolved per-route async dispatch flag (cached with the chain)
	// LazyRawHeaders, when non-nil on an H1 stream, holds raw request
	// header bytes that have NOT been appended to Headers yet — the H1
	// dispatch sets only the 4 pseudo-headers eagerly and defers the raw
	// header lowercase + slice append until a handler actually reads them
	// via Context.Header / Context.RequestHeaders. Materialized once per
	// request via MaterializeHeaders. Cleared on stream reset.
	LazyRawHeaders [][2][]byte
	// H1 dispatch sets these directly so extractRequestInfo / Host()
	// don't need to walk Headers[0..3]. Empty for H2 streams (where
	// pseudo-headers come from HPACK and live in s.Headers as before).
	Method    string
	Path      string
	Scheme    string
	Authority string
	// CachedRoute holds a (method, path) → (handlers, fullPath) cache
	// scoped to the connection. The router adapter populates it on the
	// first request and reuses it on subsequent requests on the same
	// keep-alive connection that match the same method+path AND produced
	// no path params (i.e. a fully-static route). Skips a static-route
	// map lookup on every request after the first. Per-conn lifetime;
	// reset on stream pool Release.
	CachedRouteMethod   string
	CachedRoutePath     string
	CachedRouteHandlers any // []celeris.HandlerFunc — typed any to avoid cycle
	CachedRouteFullPath string
	// StartTimeNs is the engine's cached mono.Now() for the
	// recv that produced this request. populated by populateCachedStream
	// from the engine's worker-local clock cache so HandleStream avoids a
	// per-request time.Now() vDSO call. Zero means "unset, fall back to
	// time.Now()" (synthetic / std-engine path).
	StartTimeNs    int64
	manager        *Manager
	Headers        [][2]string
	Trailers       [][2]string
	Data           *bytes.Buffer
	rawBody        []byte // zero-copy body slice (preferred over Data when set)
	OutboundBuffer *bytes.Buffer
	// gen counts the ends of this stream object's uses: it moves on when the
	// handler of a use returns (EndUse) and again when the object is reset for
	// the pool. A StreamWriter takes it when it is made (Gen) and presents it
	// with every call (UseStreamer), so a call from a goroutine that outlived
	// its handler is refused instead of landing on whatever the object is
	// used for next, on any connection (celeris#904).
	gen            atomic.Uint64
	headersSent    atomic.Bool
	handlerStarted atomic.Bool
	windowSize     atomic.Int32
	// The one-byte flags sit together, after the four-byte atomics: they fill
	// the bytes that the Stream's size class has to spare, so the fields
	// celeris#889 added (respWritten, respDeclared) do not move a Stream, which
	// was exactly 1024 bytes, into the next class.
	OutboundEndStream bool
	// outboundAbandoned is set when an inline handler returned with DATA
	// still buffered and without ending the response (a StreamWriter never
	// closed). The buffer is still sent as the peer grants window, but
	// without END_STREAM, and the stream is released when it is out
	// (FlushOutbound's finished), so the stream does not hold its
	// MAX_CONCURRENT_STREAMS slot and its budget until the connection closes.
	// Since celeris#889 the processor ends or resets a streamed response at the
	// handler's return (settleStreamed) before it looks at the buffer, so this
	// is reached only by a stream settleStreamed left alone because the peer had
	// reset it. Guarded by mu.
	outboundAbandoned      bool
	EndStream              bool
	DeferResponse          bool
	ReceivedWindowUpd      chan int32 // buffered; consumed by engine layer during DATA writes
	mu                     sync.RWMutex
	writeMu                sync.Mutex
	ResponseWriter         ResponseWriter
	RemoteAddr             string
	ReceivedDataLen        int
	ReceivedInitialHeaders bool
	ClosedByReset          bool
	IsHEAD                 bool
	h1Mode                 bool  // single-threaded H1 stream; skip mutex in GetHeaders
	protoMajor             uint8 // 0=infer from h1Mode, 1=HTTP/1.1, 2=HTTP/2
	// trailerAt is the index in Headers of the first request trailer field, or
	// 0 when the request has no trailers (a request's own fields start with its
	// pseudo-headers, so a real boundary is never 0). A uint16 fits the padding
	// before flags: a request's header list is bounded by MaxHeaderListSize.
	trailerAt uint16
	flags     atomic.Uint32
	// seedSince is how many bytes a StreamWriter has sent since the stream's last
	// write-deadline record ended, plus one, saturating at MaxInt32; zero for a stream
	// that has had no record (write_deadline.go, celeris#1170 review r2 F2): a later
	// record's seed counts no more than this. Four bytes after flags,
	// in the padding before the next pointer, where the Stream's size
	// class has room. Guarded by mu.
	seedSince           int32
	ctx                 atomic.Pointer[streamCtx] // this use's context, made on first ask (celeris#836)
	parent              context.Context           // what this use's context ends with, bound when it is made (BindParentContext, celeris#889); unlocked, see there
	phase               Phase
	CachedCtx           any                     // per-connection cached context (avoids pool Get/Put per request)
	OnDetach            func()                  // called by Context.Detach to install write-thread safety
	OnWSUpgrade         func(func([]byte))      // called by Context to install WS data delivery callback
	OnWSRawWrite        func() func([]byte)     // returns raw write fn (bypasses chunked encoding)
	OnWSDetachClose     func(func())            // installs callback for engine-side connection close
	OnWSSetError        func(func(error))       // installs error handler for engine-side I/O failures
	OnWSReadPauser      func() (func(), func()) // returns (pause, resume) callbacks for inbound backpressure
	OnWSSetIdleDeadline func(int64)             // sets the absolute idle deadline (Unix nanoseconds)
	hdrBuf              [16][2]string
	// Last in the struct, so the fields the hot paths read keep their offsets.
	// respWritten is how many body bytes a StreamWriter has handed to this
	// use of the stream, sent or buffered (Manager.StreamWrite). Guarded by mu.
	respWritten int64
	// respDeclared is the content-length a StreamWriter's headers declared,
	// plus one: 0 is none declared (NoteStreamHeader).
	respDeclared atomic.Int64
}

// streamCtx is the context.Context of one use of an HTTP/2 stream.
//
// A Stream is pooled and reset for its next use; its context is not. It used
// to be a view of the Stream (its flags and done channel), and a reset made
// the context of the use before it read "not cancelled" again: Err returned
// nil while the Done channel that use had handed out stayed closed. A context
// derived from it (context.WithCancel, WithTimeout, AfterFunc) runs a
// propagation goroutine that reads the parent's Err after it sees Done
// closed, so it got nil, and the context package panicked ("context: internal
// error: missing cancel error"), which killed the process (celeris#836). Now
// each use gets its own streamCtx, made the first time the use asks for it,
// and a reset only detaches it from the Stream after cancelling it. Nothing
// clears its state, so once Done is closed Err is context.Canceled for good,
// as the context.Context contract requires, and a context derived from it
// never watches a later use of the stream.
type streamCtx struct {
	state atomic.Uint32 // ctxCancelled | ctxDoneClosed
	// sendWaitUs is how long, in microseconds, the writes of this use have
	// spent sending at the peer's pace (SendWait.End; Stream.SendWaited).
	// Here, and not on Stream, for the four bytes of padding before done:
	// neither struct grows. A write that waited has asked for this context.
	sendWaitUs atomic.Uint32
	done       atomic.Value // chan struct{}, set by the first Done: a new channel, or closedChan once cancelled
	// stop removes the registration with the parent context this one was
	// bound to (BindParentContext); nil if it has none. Written before the
	// context is published, read only after it is taken from the stream.
	stop func() bool
}

const (
	ctxCancelled  uint32 = 1 << 0
	ctxDoneClosed uint32 = 1 << 1
)

// closedChan is the Done channel of a context that was cancelled before
// anything asked for its Done.
var closedChan = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

func (c *streamCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *streamCtx) Value(_ any) any             { return nil }

func (c *streamCtx) Done() <-chan struct{} {
	if d, ok := c.done.Load().(chan struct{}); ok {
		return d
	}
	if c.state.Load()&ctxCancelled != 0 {
		// Cancelled before anything asked: share closedChan, stored so that
		// every later call returns the same channel. A first call racing
		// this one may have stored its own; then that one is returned (the
		// cancel, or that call, closes it).
		c.done.CompareAndSwap(nil, closedChan)
		return c.done.Load().(chan struct{})
	}
	ch := make(chan struct{})
	if !c.done.CompareAndSwap(nil, ch) {
		return c.done.Load().(chan struct{})
	}
	// A cancel between the check above and the swap found no channel to
	// close: close it here. Either way it is closed only after
	// ctxCancelled is set, so whoever sees it closed reads a non-nil Err.
	if c.state.Load()&ctxCancelled != 0 {
		c.closeDone(ch)
	}
	return ch
}

func (c *streamCtx) Err() error {
	if c.state.Load()&ctxCancelled != 0 {
		return context.Canceled
	}
	return nil
}

// cancel cancels the context. Idempotent; never undone.
func (c *streamCtx) cancel() {
	if c.state.Or(ctxCancelled)&ctxCancelled != 0 {
		return
	}
	if d, ok := c.done.Load().(chan struct{}); ok {
		c.closeDone(d)
	}
}

func (c *streamCtx) closeDone(d chan struct{}) {
	if d == closedChan {
		return // closed already, and shared
	}
	if c.state.Or(ctxDoneClosed)&ctxDoneClosed == 0 {
		close(d)
	}
}

// NewStream creates a new stream with full H2 initialization.
func NewStream(id uint32) *Stream {
	s := streamPool.Get().(*Stream)
	// A use starts with no context. Every reset that ends a use detaches
	// its context, so one is here only if something called Context on the
	// stream after its release, while it sat in the pool. This use would
	// hand that context out as its own, and the late caller would hold
	// this request's context: #836's shape, one hop removed. endCtx ends
	// it; the check costs one atomic load when there is none.
	if s.ctx.Load() != nil {
		s.endCtx()
	}
	if s.OutboundBuffer != nil { // never set by a reset; see resetAndPool
		s.OutboundBuffer.Reset()
		bufferPool.Put(s.OutboundBuffer)
		s.OutboundBuffer = nil
	}
	s.ID = id
	s.state.Store(int32(StateIdle))
	s.windowSize.Store(65535)
	s.phase = PhaseInit
	s.Headers = s.hdrBuf[:0]
	return s
}

// NewH1Stream creates a lightweight stream optimized for H1 requests.
func NewH1Stream(id uint32) *Stream {
	s := streamPool.Get().(*Stream)
	if s.ctx.Load() != nil { // as in NewStream
		s.endCtx()
	}
	s.ID = id
	s.state.Store(int32(StateIdle))
	s.h1Mode = true
	s.Headers = s.hdrBuf[:0]
	return s
}

// GetBuf lazily allocates the Data buffer and returns it.
func (s *Stream) GetBuf() *bytes.Buffer {
	if s.Data == nil {
		s.Data = getBuf()
	}
	return s.Data
}

// IsH1 returns true if this is an H1 stream (single-threaded, persistent per connection).
func (s *Stream) IsH1() bool { return s.h1Mode }

// ProtoMajor returns the HTTP major version (1 or 2).
func (s *Stream) ProtoMajor() uint8 {
	if s.protoMajor != 0 {
		return s.protoMajor
	}
	if s.h1Mode {
		return 1
	}
	return 2
}

// SetProtoMajor sets the HTTP major version explicitly.
func (s *Stream) SetProtoMajor(v uint8) { s.protoMajor = v }

// Context returns the context of this use of the stream. For an HTTP/1
// stream it is context.Background(). For an HTTP/2 stream it is cancelled
// when the stream is (Cancel: RST_STREAM, connection close, Release), and it
// belongs to this use only: it is made the first time this use asks for it,
// the stream's next use gets a new one, and once this use is over (Release,
// or a reset for reuse) it stays cancelled, Err context.Canceled, whatever
// the stream does next (celeris#836).
func (s *Stream) Context() context.Context {
	if s.h1Mode {
		return bgCtx
	}
	return s.useCtx()
}

// BindParentContext makes this use's context end when parent does, from the
// moment something asks for the context (Context): a client that resets an
// HTTP/2 stream or goes away cancels the request context of net/http and of
// the HTTP/2 server behind the std engine's h2c front end, and a handler that
// waits on c.Context() is told (celeris#949). Nothing is registered with
// parent until then, so a request whose handler never asks pays for no
// binding (celeris#889): one stored interface value, and no allocation.
//
// It cancels the context of this use, not the stream: a cancel that races the
// end of the use can reach only a context nobody can ask for any more, never
// the stream's next use. The registration is removed when the use ends (every
// reset that ends one, endCtx), and parent is dropped then. The field is an
// unlocked two-word interface: written before the handler runs, read by
// Context during it, cleared by endCtx. A race on it is reachable only through
// misuse, a goroutine that calls Context after its request ended, which already
// races h1Mode and the other fields the reset writes; Context.Detach caches the
// context during the handler, and on the native engines parent is always nil.
// A parent that cannot
// end (context.Background) binds nothing; one that has ended makes the context
// cancelled when it is made, without a goroutine. The stream's
// cancelled flag (IsCancelled) is not set by the parent: the readers of it
// belong to the native engines' write path, and the std engine's writers do
// not read it.
//
// Call it before the handler runs, on an HTTP/2 stream: an HTTP/1 stream's
// context is context.Background() whatever is cancelled.
func (s *Stream) BindParentContext(parent context.Context) {
	if s.h1Mode {
		return
	}
	s.parent = parent
}

// ParentContext is the context BindParentContext bound this use to, nil if
// none. celeris.ToHandler reads the request's own context here.
func (s *Stream) ParentContext() context.Context { return s.parent }

// bindTo binds c, a context no one has seen yet, to the parent if there is
// one.
func (s *Stream) bindTo(c *streamCtx) {
	p := s.parent
	if p == nil || p.Done() == nil {
		return
	}
	if p.Err() != nil {
		c.cancel()
		return
	}
	c.stop = context.AfterFunc(p, c.cancel)
}

// useCtx returns this use's context, making it on the first call.
func (s *Stream) useCtx() *streamCtx {
	for {
		if c := s.ctx.Load(); c != nil {
			return c
		}
		c := new(streamCtx)
		if s.parent != nil {
			s.bindTo(c)
		}
		if s.ctx.CompareAndSwap(nil, c) {
			// Cancel sets flagCancelled before it looks for the context,
			// and this looks at the flag after publishing the context, so
			// one of the two cancels it.
			if s.flags.Load()&flagCancelled != 0 {
				c.cancel()
			}
			return c
		}
		// Another caller published its context first: drop this one's
		// registration and use theirs.
		if c.stop != nil {
			c.stop()
		}
	}
}

// Cancel cancels the stream's context.
func (s *Stream) Cancel() {
	s.CancelFirst()
}

// CancelFirst is Cancel, and reports whether this call was the one that
// cancelled the stream: false when it was already cancelled (the peer's
// RST_STREAM, a connection that closed, another reset). A caller that is about
// to send a RST_STREAM sends it only when it was first, so a stream the peer has
// reset gets no second reset after it (RFC 9113 §5.1).
func (s *Stream) CancelFirst() bool {
	old := s.flags.Or(flagCancelled)
	if old&flagCancelled != 0 {
		return false // already cancelled
	}
	if c := s.ctx.Load(); c != nil {
		c.cancel()
	}
	return true
}

// AbortIntentUse records that the owner of this use of s has decided the
// stream is over, and wakes the Write parked for its window, if there is one
// (celeris#1759). It sends nothing and does not cancel the stream: the parked
// Write keeps waiting only while the peer keeps granting window, and when it
// goes abortStallBound without a grant it ends with ErrAbortStall, which its
// caller turns into the reset. A call whose use is over does nothing. It takes
// the use's read lock only, which the parked wait does not hold.
func (s *Stream) AbortIntentUse(gen uint64) {
	if s.UseLock(gen) != nil {
		return
	}
	m, id := s.manager, s.ID
	s.flags.Or(flagAbortIntent)
	s.UseUnlock()
	if m != nil {
		// After the flag: a wait that registered before this wakes and reads it, and
		// one that registers after reads it itself (it checks after it registers).
		m.notifyStreamWindow(id)
	}
}

// CancelFirstAbort is CancelFirst for the abort's own reset (celeris#1759): it
// cancels the stream and marks the cancellation as the abort's, in one step, and
// only if the stream was not cancelled already (the peer's RST_STREAM, the stall
// judge, a closed connection): a stream another cause cancelled first is not
// marked, whoever sends a frame after. It reports whether this call cancelled it.
func (s *Stream) CancelFirstAbort() bool {
	for {
		old := s.flags.Load()
		if old&flagCancelled != 0 {
			return false
		}
		if s.flags.CompareAndSwap(old, old|flagCancelled|flagAbortReset) {
			if c := s.ctx.Load(); c != nil {
				c.cancel()
			}
			return true
		}
	}
}

// AbortReset reports whether this use of s was cancelled by the abort's own reset
// (CancelFirstAbort), and not by the peer or the stall judge. False once gen is no
// longer the stream's use. Cold: only Client.Close asks, after a write that
// returned a cancellation.
//
// It does not use UseLock: that refuses a stream that is cancelled (useErr returns
// the context's error), and the stream this asks about is cancelled, by the abort.
// The use is checked against gen under the read lock the release takes to write.
func (s *Stream) AbortReset(gen uint64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gen.Load() == gen && s.flags.Load()&flagAbortReset != 0
}

// endCtx ends this use's context: it is cancelled, if it is not yet, and
// detached, so the stream's next use gets a new one (celeris#836). Called by
// every reset that ends a use.
func (s *Stream) endCtx() {
	if s.parent != nil {
		s.parent = nil
	}
	if s.ctx.Load() == nil {
		return
	}
	if c := s.ctx.Swap(nil); c != nil {
		c.cancel()
		if c.stop != nil {
			// A false answer means the cancel has started; it reaches c alone.
			c.stop()
		}
	}
}

// IsCancelled reports whether the stream has been cancelled.
func (s *Stream) IsCancelled() bool {
	return s.flags.Load()&flagCancelled != 0
}

// HasDoneCh reports whether this use's context has a Done channel,
// indicating something (e.g. a context.WithTimeout derived from it) is
// watching it.
func (s *Stream) HasDoneCh() bool {
	c := s.ctx.Load()
	return c != nil && c.done.Load() != nil
}

// released is the one stream every released celeris Context points at until
// it is handed to its next request (celeris#1598): a goroutine that kept the
// Context past its handler reads its request values from it, through the same
// instructions as a live request's, and finds them empty, instead of
// dereferencing a nil stream. It is READ-ONLY: nothing may store into it.
//   - h1Mode: Context returns the background context and GetData and
//     GetHeaders take no lock;
//   - lazyHeadersBuilt: MaterializeHeaders returns at once and builds nothing.
//
// Every method that stores into a stream (the response writers, Detach's
// MarkDetached and copies, Hijack, the WebSocket hooks) is refused on a
// released Context before it reaches the stream; the root package's
// context_gap_1598_test.go calls each of them in the gap and checks that this
// stream is unchanged. Static data: no init code.
var released = Stream{h1Mode: true, lazyHeadersBuilt: true}

// Released returns the read-only stand-in of a released Context (see
// released). Its address is a link-time constant.
func Released() *Stream { return &released }

// ErrStreamEnded is what a StreamWriter call returns when the stream's use is
// over: its handler returned (on HTTP/2 the stream ends then, detached or not;
// see Context.Detach) or the stream was released (celeris#904).
var ErrStreamEnded = errors.New("celeris: the response has ended (the handler returned)")

// Gen returns the stream's use token: the value a StreamWriter presents with
// its calls (UseStreamer) to prove they belong to the use that made it.
func (s *Stream) Gen() uint64 { return s.gen.Load() }

// EndUse ends the use of s that its handler served: every call that presents
// an earlier Gen is refused from now on (ErrStreamEnded). The HTTP/2 processor
// calls it when the handler returns, before it decides whether the stream
// stays for a buffered response, so a goroutine the handler started cannot
// add to what the stream keeps. Not for HTTP/1, where Detach keeps the
// stream for the detached goroutines.
func (s *Stream) EndUse() { s.gen.Add(1) }

// EndUseAndWait is EndUse under s.mu held for writing: a call that holds the
// use (UseLock) has finished when it returns, so what that call sent can be
// seen, and every later one is refused. For an answer given on the handler's
// goroutine while a detached one may still hold the writer (celeris#1788).
func (s *Stream) EndUseAndWait() {
	s.mu.Lock()
	s.gen.Add(1)
	s.mu.Unlock()
}

// MarkDetached records that Context.Detach gave this use to a goroutine that
// may outlive the handler. When the use ends the stream is reset but not
// pooled, so a call the Context makes later (c.Header, c.NoContent, c.Hijack,
// a WebSocket hook) reads or acts on an object no other request can have, not
// on another connection's stream. The cost is the stream's allocation, once per
// detached request (celeris#904).
func (s *Stream) MarkDetached() { s.flags.Or(flagDetached) }

// UseResponseWriter returns the stream's ResponseWriter if gen is still the
// stream's use, and false once that use is over. The read is ordered against
// the release's reset (which clears the field under s.mu), so it is race-free
// even when the use ends while it runs. Context.StreamWriter takes a detached
// Context's writer through it (celeris#904).
func (s *Stream) UseResponseWriter(gen uint64) (ResponseWriter, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.gen.Load() != gen {
		return nil, false
	}
	return s.ResponseWriter, true
}

// useErr reports why a call that presents gen must be refused, or nil. The
// caller holds s.mu (either mode), which resetAndPool takes to write.
func (s *Stream) useErr(gen uint64) error {
	if s.gen.Load() != gen {
		return ErrStreamEnded
	}
	if s.IsCancelled() {
		return context.Canceled // the peer reset the stream, or its connection closed
	}
	return nil
}

// UseLock takes s.mu for reading if gen is still the stream's use, and
// returns nil: the use cannot end, nor the object be reset, until UseUnlock.
// Otherwise it returns why the call is refused (ErrStreamEnded, or the
// context error of a cancelled stream) and holds nothing. Keep it short:
// the release of the stream waits for it.
func (s *Stream) UseLock(gen uint64) error {
	s.mu.RLock()
	if err := s.useErr(gen); err != nil {
		s.mu.RUnlock()
		return err
	}
	return nil
}

// UseUnlock releases what a successful UseLock holds.
func (s *Stream) UseUnlock() { s.mu.RUnlock() }

// Release returns pooled buffers, cancels the context, and returns the stream
// to its pool. Call it once per use: it is not idempotent. A second Release
// puts the object in the pool a second time, and two later streams, on any
// connections, then share it (celeris#947, celeris#950). For a stream a pool
// handler runs on, who releases it is decided under its Manager's lock
// (Manager.takeLocked, Manager.handOffBuffered), and it is always the event
// loop that does (Manager.retire), never the handler's goroutine: the loop may
// hold the *Stream from a lookup (celeris#951).
func (s *Stream) Release() {
	if !s.h1Mode {
		s.Cancel()
	}
	s.resetAndPool()
}

// ResetForPool returns pooled buffers and returns the stream to its pool,
// like Release but without setting the stream's cancelled flag first. The
// context this use handed out is cancelled all the same: the use is over,
// and the stream's next use gets a new context (celeris#836).
func ResetForPool(s *Stream) {
	s.resetAndPool()
}

// resetAndPool ends a use of s and returns it to the pool. The reset runs
// under s.mu, the lock every call of a StreamWriter that outlived its handler
// takes (StreamWrite, EndOutbound, FlushOutbound, UseLock), and moves
// gen, so such a call either finishes before the reset or sees that its use
// is over and is refused (celeris#904). Without it a late Write buffered its
// bytes in the object's OutboundBuffer after the reset, and the next use of
// the object, on any connection, sent them to its own client.
//
// s.mu is a leaf for this: nothing here takes another lock (endCtx runs
// first, outside it), and none of the callers of Release or ResetForPool hold
// s.mu.
func (s *Stream) resetAndPool() {
	s.endCtx()
	s.mu.Lock()
	s.gen.Add(1)
	keep := s.flags.Load()&flagDetached != 0 // read before the reset clears the flags
	s.resetLocked()
	s.mu.Unlock()
	if keep {
		return // a detached Context may still point at s: never hand it to another request
	}
	streamPool.Put(s)
}

// resetRequestLocked drops what a Context reads of the request: its headers,
// trailers and body view. s.mu is held. A pool handler's stream gets this when
// the handler returns (Manager.retire), though the object is reset and pooled
// only later, by the event loop (celeris#951).
func (s *Stream) resetRequestLocked() {
	s.rawBody = nil
	clear(s.hdrBuf[:])
	s.Headers = s.hdrBuf[:0]
	s.trailerAt = 0
	s.Trailers = s.Trailers[:cap(s.Trailers)]
	clear(s.Trailers)
	s.Trailers = s.Trailers[:0]
}

func (s *Stream) resetLocked() {
	if s.Data != nil {
		s.Data.Reset()
		bufferPool.Put(s.Data)
		s.Data = nil
	}
	s.resetRequestLocked()
	if s.OutboundBuffer != nil {
		// What is still buffered is dropped with the stream: give it back
		// to the connection's budget (celeris#893).
		if m := s.manager; m != nil {
			m.refundOutbound(s.OutboundBuffer.Len())
		}
		s.OutboundBuffer.Reset()
		bufferPool.Put(s.OutboundBuffer)
		s.OutboundBuffer = nil
	}
	s.ID = 0
	s.state.Store(0)
	s.manager = nil
	s.OutboundEndStream = false
	s.outboundAbandoned = false
	s.respWritten = 0
	s.seedSince = 0
	s.respDeclared.Store(0)
	s.headersSent.Store(false)
	s.EndStream = false
	s.handlerStarted.Store(false)
	s.DeferResponse = false
	s.windowSize.Store(0)
	s.ResponseWriter = nil
	s.RemoteAddr = ""
	s.ReceivedDataLen = 0
	s.ReceivedInitialHeaders = false
	s.ClosedByReset = false
	s.IsHEAD = false
	s.h1Mode = false
	s.protoMajor = 0
	s.flags.Store(0)
	s.phase = 0
	s.CachedCtx = nil
	s.OnDetach = nil
	s.OnWSUpgrade = nil
	s.OnWSRawWrite = nil
	s.OnWSDetachClose = nil
	s.OnWSSetError = nil
	s.OnWSReadPauser = nil
	s.OnWSSetIdleDeadline = nil
	s.LazyRawHeaders = nil
	s.lazyHeadersBuilt = false
	s.pseudoMaterialized = false
	s.Method = ""
	s.Path = ""
	s.Scheme = ""
	s.Authority = ""
	s.CachedRouteMethod = ""
	s.CachedRoutePath = ""
	s.CachedRouteHandlers = nil
	s.CachedRouteFullPath = ""
	s.CachedRouteAsync = false
	s.WorkerID = 0
	s.WorkerIDSet = false
	s.StartTimeNs = 0
	if s.ReceivedWindowUpd != nil {
		for len(s.ReceivedWindowUpd) > 0 {
			<-s.ReceivedWindowUpd
		}
		s.ReceivedWindowUpd = nil
	}
}

// ResetH1Stream performs a lightweight per-request reset for H1 stream reuse.
// It clears ONLY the fields populateCachedStream + handleH1Request do not
// unconditionally overwrite on the next request. rawBody is load-bearing: the
// caller installs it only when the request carries a body, so a bodyless GET
// would otherwise inherit the previous request's body. Headers/Method/Path/
// Scheme/Authority/LazyRawHeaders/IsHEAD/EndStream/ResponseWriter/state are all
// re-set per request (h1.go:852-941), so re-zeroing them here is dead work.
func ResetH1Stream(s *Stream) {
	if s.Data != nil {
		s.Data.Reset()
		bufferPool.Put(s.Data)
		s.Data = nil
	}
	s.rawBody = nil
	s.lazyHeadersBuilt = false
	s.pseudoMaterialized = false
	s.headersSent.Store(false)
}

// MaterializeHeaders ensures that every header carried by this H1 stream
// has been appended to s.Headers. The H1 dispatch keeps the 4 pseudo-
// headers (:method/:path/:scheme/:authority) on direct Stream fields
// (Method/Path/Scheme/Authority) and defers BOTH the pseudo-header
// pretty-print and the raw-header lowercase+append until a handler
// actually reads them via Context.Header / Context.RequestHeaders.
// Idempotent.
func (s *Stream) MaterializeHeaders() {
	if s.lazyHeadersBuilt {
		return
	}
	s.lazyHeadersBuilt = true
	needed := len(s.LazyRawHeaders)
	if !s.pseudoMaterialized && s.Method != "" {
		needed += 4
	}
	if cap(s.Headers) < len(s.Headers)+needed {
		grown := make([][2]string, len(s.Headers), len(s.Headers)+needed)
		copy(grown, s.Headers)
		s.Headers = grown
	}
	if !s.pseudoMaterialized && s.Method != "" {
		s.Headers = append(s.Headers,
			[2]string{":method", s.Method},
			[2]string{":path", s.Path},
			[2]string{":scheme", s.Scheme},
			[2]string{":authority", s.Authority},
		)
		s.pseudoMaterialized = true
	}
	// Several Cookie lines become one field joined with "; ", as HTTP/2
	// delivers a request (celeris#889, see CookieJoiner). The loop is the plain
	// append; only a request with a second cookie line pays for the join.
	hdrs := s.Headers
	first, extra := -1, 0
	for _, rh := range s.LazyRawHeaders {
		name := lazyLowerHeaderName(rh[0])
		if name == "cookie" {
			if first < 0 {
				first = len(hdrs)
			} else {
				extra++
			}
		}
		hdrs = append(hdrs, [2]string{name, unsafeStringFromBytes(rh[1])})
	}
	if extra > 0 {
		hdrs = joinCookieFields(hdrs, first)
	}
	s.Headers = hdrs
}

// joinCookieFields joins every cookie field from index first on into the first
// one with "; " and removes the others, in place: one allocation of exactly
// the joined length, however many lines there are.
func joinCookieFields(hdrs [][2]string, first int) [][2]string {
	n := 0
	for _, h := range hdrs[first:] {
		if h[0] == "cookie" {
			n += len(h[1]) + 2
		}
	}
	var b strings.Builder
	b.Grow(n - 2)
	out := hdrs[:first+1]
	b.WriteString(hdrs[first][1])
	for _, h := range hdrs[first+1:] {
		if h[0] == "cookie" {
			b.WriteString("; ")
			b.WriteString(h[1])
			continue
		}
		out = append(out, h)
	}
	out[first][1] = b.String()
	clear(hdrs[len(out):])
	return out
}

// CookieJoiner joins the cookie fields of one request's header list into the
// first one with "; ". An HTTP/1.1 client may send several Cookie lines, and
// HTTP/2 joins the fields of a request at HPACK decode (RFC 9113 §8.2.3, as
// net/http's server does, celeris#944); joining where the HTTP/1 header list
// is built gives every protocol and engine one cookie field, so
// Header("cookie"), Context.Cookie and every key built from them (singleflight,
// cache VaryHeaders) see the same value (celeris#889). The pieces are
// gathered in one buffer and the first field takes the result in Finish, so
// the work is linear in the request however many lines it has (a line as small
// as "a=b" must not make joining quadratic, as in hpackEmit). A request with
// one cookie line allocates nothing. The zero value is ready; use one per
// header list, and call Finish after the last Append.
type CookieJoiner struct {
	at     int // index of the cookie field in the list, valid when seen
	seen   bool
	joined bool
	buf    []byte
}

// Append appends the request header field name: value to hdrs, except that a
// cookie field after the first is gathered for Finish instead of being
// appended. It does not lowercase: the caller passes name already lowercased
// (the HTTP/1 and HTTP/2 paths and celeristest all do).
func (j *CookieJoiner) Append(hdrs [][2]string, name, value string) [][2]string {
	if name == "cookie" {
		if !j.seen {
			j.seen, j.at = true, len(hdrs)
		} else {
			if !j.joined {
				j.buf = append(j.buf[:0], hdrs[j.at][1]...)
				j.joined = true
			}
			j.buf = append(j.buf, "; "...)
			j.buf = append(j.buf, value...)
			return hdrs
		}
	}
	return append(hdrs, [2]string{name, value})
}

// Finish stores the joined value in the first cookie field. hdrs must be the
// list Append returned last.
func (j *CookieJoiner) Finish(hdrs [][2]string) {
	if j.joined {
		hdrs[j.at][1] = string(j.buf)
	}
}

// lazyLowerHeaderName mirrors h1.UnsafeLowerHeader (interned + lowercased)
// without importing the protocol package here (would create a cycle).
// Implemented as a function-pointer set by the H1 layer at init.
var lazyLowerHeaderName func(b []byte) string

// unsafeStringFromBytes is wired by the H1 layer at init for the same
// reason — the stream package does not import internal/protocol/h1.
var unsafeStringFromBytes func(b []byte) string

// SetLazyHeaderHelpers wires the H1-package helpers used by
// MaterializeHeaders. Called from internal/conn package init.
func SetLazyHeaderHelpers(lower func([]byte) string, str func([]byte) string) {
	lazyLowerHeaderName = lower
	unsafeStringFromBytes = str
}

// ResetH2StreamInline performs a lightweight reset for inline H2 stream reuse.
// Similar to ResetH1Stream but for H2 inline handler path. Resets per-request
// fields while preserving the stream's pool buffers.
func ResetH2StreamInline(s *Stream, id uint32) {
	if s.Data != nil {
		s.Data.Reset()
	} else {
		s.Data = getBuf()
	}
	s.rawBody = nil
	if s.OutboundBuffer != nil {
		if m := s.manager; m != nil {
			m.refundOutbound(s.OutboundBuffer.Len()) // celeris#893
		}
		s.OutboundBuffer.Reset()
	} else {
		s.OutboundBuffer = getBuf()
	}
	s.ID = id
	s.Headers = s.hdrBuf[:0]
	s.Trailers = s.Trailers[:0]
	s.trailerAt = 0
	s.OutboundEndStream = false
	s.respWritten = 0
	s.seedSince = 0
	s.respDeclared.Store(0)
	s.headersSent.Store(false)
	s.EndStream = false
	s.handlerStarted.Store(false)
	s.DeferResponse = false
	s.windowSize.Store(65535)
	s.ResponseWriter = nil
	s.RemoteAddr = ""
	s.ReceivedDataLen = 0
	s.ReceivedInitialHeaders = false
	s.ClosedByReset = false
	s.IsHEAD = false
	s.h1Mode = false
	s.protoMajor = 0
	s.endCtx()
	s.flags.Store(0)
	s.phase = PhaseInit
	s.CachedCtx = nil
	s.state.Store(int32(StateIdle))
}

// AddHeader adds a header to the stream.
func (s *Stream) AddHeader(name, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Headers = append(s.Headers, [2]string{name, value})
}

// MarkTrailers records that the fields appended to Headers from now on are the
// request's trailers: RequestFields stops here. Call it once, before the
// AddHeadersBatch of a trailer block. A trailer is the sender's word about a
// request that is already whole, and a handler that reads a header by name must
// not be answered by one as if it had arrived in the request's own header block.
func (s *Stream) MarkTrailers() {
	s.mu.Lock()
	if n := len(s.Headers); s.trailerAt == 0 && n > 0 && n <= 1<<16-1 {
		s.trailerAt = uint16(n)
	}
	s.mu.Unlock()
}

// RequestFields returns the request's own header fields, in order: Headers
// without the trailers an HTTP/2 client sent after the body (MarkTrailers). It
// does not materialize the lazy H1 headers; call MaterializeHeaders first. The
// slice is Headers itself, valid as long as it, and read-only.
func (s *Stream) RequestFields() [][2]string {
	if n := int(s.trailerAt); n > 0 && n <= len(s.Headers) {
		return s.Headers[:n]
	}
	return s.Headers
}

// AddHeadersBatch adds multiple headers under a single lock acquisition.
func (s *Stream) AddHeadersBatch(headers [][2]string) {
	s.mu.Lock()
	s.Headers = append(s.Headers, headers...)
	s.mu.Unlock()
}

// AddData adds data to the stream buffer.
func (s *Stream) AddData(data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Data == nil {
		s.Data = getBuf()
	}
	_, err := s.Data.Write(data)
	return err
}

// GetData returns the buffered data.
//
// For H1 streams a raw body slice may be installed via SetRawBody — that
// slice is returned directly, avoiding the per-request memcpy that
// Data.Write would incur. H2 and the buffered fallback path still go
// through s.Data.
func (s *Stream) GetData() []byte {
	if s.h1Mode {
		// Single-threaded H1: no lock, no atomics on the read path.
		if s.rawBody != nil {
			return s.rawBody
		}
		if s.Data == nil {
			return nil
		}
		return s.Data.Bytes()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.rawBody != nil {
		return s.rawBody
	}
	if s.Data == nil {
		return nil
	}
	return s.Data.Bytes()
}

// SetRawBody installs a zero-copy body slice on the stream. The caller
// must guarantee the backing array stays valid for the handler's
// lifetime. Intended for H1 and std-bridge paths where the body is
// already materialised as a contiguous slice (into the read buffer or a
// freshly allocated heap slice). Passing nil clears the override.
func (s *Stream) SetRawBody(b []byte) {
	s.rawBody = b
}

// GetHeaders returns the headers. For single-threaded H1 streams, returns
// the slice directly (no lock, no copy). For H2 streams, returns a safe copy
// under lock. Materializes any deferred raw H1 headers first.
func (s *Stream) GetHeaders() [][2]string {
	if s.h1Mode {
		s.MaterializeHeaders()
		return s.Headers
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	headers := make([][2]string, len(s.Headers))
	copy(headers, s.Headers)
	return headers
}

// HeadersLen returns the number of headers on the stream.
func (s *Stream) HeadersLen() int {
	if s.h1Mode {
		s.MaterializeHeaders()
		return len(s.Headers)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.Headers)
}

// ForEachHeader calls fn for each header under a read lock.
func (s *Stream) ForEachHeader(fn func(name, value string)) {
	if s.h1Mode {
		s.MaterializeHeaders()
		for _, h := range s.Headers {
			fn(h[0], h[1])
		}
		return
	}
	s.mu.RLock()
	for _, h := range s.Headers {
		fn(h[0], h[1])
	}
	s.mu.RUnlock()
}

// SetState sets the stream state and atomically updates the manager's active count.
func (s *Stream) SetState(state State) {
	prev := State(s.state.Swap(int32(state)))
	// One read: a release sets the field to nil, and a second read after the
	// nil check would then dereference it (celeris#951).
	if m := s.manager; m != nil {
		m.updateActiveCount(prev, state)
	}
}

// StoreState is a lightweight SetState for H1 streams (no manager, no Swap).
// Avoids the atomic.Swap + updateActiveCount overhead on the H1 hot path.
func (s *Stream) StoreState(state State) {
	s.state.Store(int32(state))
}

// GetState returns the current stream state.
func (s *Stream) GetState() State {
	return State(s.state.Load())
}

// GetWindowSize returns the current flow control window size.
func (s *Stream) GetWindowSize() int32 {
	return s.windowSize.Load()
}

// DeductWindow subtracts n from the flow control window.
func (s *Stream) DeductWindow(n int32) {
	s.windowSize.Add(-n)
}

// SetWindowSize stores a new window size value. Used during initialization.
func (s *Stream) SetWindowSize(v int32) {
	s.windowSize.Store(v)
}

// AddWindowSize atomically adds delta to the window size and returns the new value.
func (s *Stream) AddWindowSize(delta int32) int32 {
	return s.windowSize.Add(delta)
}

// LoadWindowSize is an alias for GetWindowSize, used for clarity in CAS loops.
func (s *Stream) LoadWindowSize() int32 {
	return s.windowSize.Load()
}

// CompareAndSwapWindowSize atomically compares and swaps the window size.
func (s *Stream) CompareAndSwapWindowSize(old, val int32) bool {
	return s.windowSize.CompareAndSwap(old, val)
}

// Streamed reports whether s's response is a StreamWriter's: its HEADERS went
// out through WriteHeader without END_STREAM (NoteStreamHeader). A response
// written whole (WriteResponse) is not, and has nothing for a Close to end.
func (s *Stream) Streamed() bool {
	return s.flags.Load()&flagStreamed != 0
}

// GetHeadersSent reports whether headers have been sent.
func (s *Stream) GetHeadersSent() bool {
	return s.headersSent.Load()
}

// SetHeadersSent marks headers as sent.
func (s *Stream) SetHeadersSent() {
	s.headersSent.Store(true)
}

// GetHandlerStarted reports whether the handler has started.
func (s *Stream) GetHandlerStarted() bool {
	return s.handlerStarted.Load()
}

// SetHandlerStarted marks the handler as started.
func (s *Stream) SetHandlerStarted() {
	s.handlerStarted.Store(true)
}

// BufferOutbound stores data that couldn't be sent due to flow control, and
// charges it to the connection's outbound budget (celeris#893). A handler on
// the worker pool uses TryBufferOutbound, which waits for room instead of
// buffering past the budget.
func (s *Stream) BufferOutbound(data []byte, endStream bool) {
	s.bufferOutbound(data, endStream)
	if m := s.manager; m != nil {
		m.chargeOutbound(len(data))
	}
}

// bufferOutbound appends data to the stream's OutboundBuffer; the caller has
// charged the budget for it.
func (s *Stream) bufferOutbound(data []byte, endStream bool) {
	s.mu.Lock()
	if s.OutboundBuffer == nil {
		s.OutboundBuffer = getBuf()
	}
	s.OutboundBuffer.Write(data)
	s.OutboundEndStream = endStream
	if m := s.manager; m != nil {
		m.noteBuffered(s, len(data))
	}
	s.mu.Unlock()
}

// SetPhase sets the stream phase.
func (s *Stream) SetPhase(p Phase) {
	s.mu.Lock()
	s.phase = p
	s.mu.Unlock()
}

// GetPhase returns the current stream phase.
func (s *Stream) GetPhase() Phase {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.phase
}

// GetOrCreateWindowUpdateChan lazily allocates the ReceivedWindowUpd channel.
// Used by streaming handlers that need to wait for flow control updates.
func (s *Stream) GetOrCreateWindowUpdateChan() chan int32 {
	if s.ReceivedWindowUpd == nil {
		s.ReceivedWindowUpd = make(chan int32, 16)
	}
	return s.ReceivedWindowUpd
}

// WriteLock acquires the per-stream write lock.
func (s *Stream) WriteLock() { s.writeMu.Lock() }

// WriteUnlock releases the per-stream write lock.
func (s *Stream) WriteUnlock() { s.writeMu.Unlock() }

// noteWritten counts n body bytes a StreamWriter handed to this use of the stream
// (respWritten) and, once the stream has had a write-deadline record, since the last
// one ended (seedSince, which holds that count plus one; zero means no record has
// ended yet). The stream's lock must be held.
func (s *Stream) noteWritten(n int) {
	s.respWritten += int64(n)
	if s.seedSince > 0 {
		s.seedSince = int32(min(int64(s.seedSince)+int64(n), math.MaxInt32)) //nolint:gosec // G115: clamped to MaxInt32
	}
}

// recordEnded notes that a write-deadline record of the stream ended: its next
// record's seed counts the bytes sent from here. The stream's lock must be held.
func (s *Stream) recordEnded() { s.seedSince = 1 }
