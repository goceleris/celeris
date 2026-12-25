package std

import (
	"bufio"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// pastDeadline is a write deadline that has already passed: set on a
// connection (or an HTTP/2 stream) it fails the write that is parked in it, and
// every write after it.
var pastDeadline = time.Unix(1, 0)

// epoch is the origin of the monotonic timestamps a detached stream's writes
// record (time.Since reads the runtime clock; no wall clock, no allocation).
var epoch = time.Now()

// detachedWrites is what a detached stream's writes (celeris#855) carry on the
// std engine, from Context.Detach until the request's ServeHTTP returns.
//
// net/http arms one absolute write deadline for the whole response
// (WriteTimeout), and a stream that is detached has none of it: an SSE stream
// is meant to outlive any WriteTimeout. Without a deadline, though, nothing
// ends a stream whose client stays connected and reads nothing: its handler
// parks in a socket write for ever. Two things bound that, neither absolute:
//
//   - a watchdog: a write that has been in flight for WriteTimeout is failed
//     (cut). A stream that is idle between events is never cut, and a negative
//     WriteTimeout (no timeout) has no watchdog. The deadline is not set per
//     write: over h2c every SetWriteDeadline is a message to the connection's
//     one serve goroutine, shared by all its streams, and the HTTP/2 server
//     resets a stream whose write deadline passes whether or not a write is
//     pending. A write only records when it started, and the watchdog looks
//     at it, about once per WriteTimeout and only while a write has been
//     seen;
//   - the drain budget: when Shutdown's budget runs out the engine cancels the
//     base context, and poke then fails the write the stream is parked in and
//     every later one. A context cannot interrupt a socket write, and std
//     never closes the connection of a handler that is still running.
//
// A cut is a poke: the stream's write deadline is in the past for good
// (closing, set once), so every later write fails, and so do the last bytes
// net/http writes after the handler.
//
// Writes after Detach may come from more than one goroutine (Context.Detach is
// public). The detachedWriter that carries them serializes them (net/http's
// ResponseWriter does not allow two calls at once), so at most one write is in
// flight; the bookkeeping here stays atomics, and the bound is measured from
// the start of the latest write.
type detachedWrites struct {
	rc *http.ResponseController
	// wt is the longest a write may be parked, 0 for no limit.
	wt time.Duration
	// closing is set before the stream's writes are failed: once set the
	// write deadline is in the past and stays there.
	closing atomic.Bool
	// stopPoke stops the poke registered on the engine's base context.
	stopPoke func() bool

	// start is when the latest write began (nanoseconds since epoch). It is
	// stored before inflight is raised, and read after it, so a reader that
	// sees a write in flight sees that write's start or a later one.
	start atomic.Int64
	// inflight counts the writes that have begun and not returned.
	inflight atomic.Int32
	// watching is true while the watchdog timer is scheduled.
	watching atomic.Bool
	// hijacked is set when the handler took the connection over.
	hijacked atomic.Bool

	// mu orders the watchdog and poke against end: neither touches the
	// response once the request is over, where it would set a deadline for the
	// next request on a kept-alive connection (HTTP/1), or on a stream that
	// has gone back to its pool (HTTP/2). It also guards timer.
	mu    sync.Mutex
	ended bool
	timer *time.Timer

	// What an abort of the stream's owner adds (celeris#1759), all under mu and
	// none of it read by begin or done: succ is the machinery that took this one's
	// place (handOver), aborted is true for that successor, abortTimer is the 2 s
	// look at the write that was in flight at the abort (armAbort).
	succ       *detachedWrites
	aborted    bool
	abortTimer *time.Timer
}

// abortStallBound is how long the write in flight when the stream's owner ended
// it (a Close answer, celeris#1759) may stay in flight, and the watchdog bound of
// every write that begins after: the std engine's counterpart of the native
// engines' wait for a grant (stream.abortStallBound). A write that completes ends
// its own bound by completing. 2 s in production; a test can shorten it
// (SetAbortStallBoundForTest). It is read only when an abort replaces the
// machinery (handOver) and arms the look (abortWrite), never by begin, done or
// Write.
func abortStallBound() time.Duration { return time.Duration(abortStallNs.Load()) }

// abortStallNs is abortStallBound in nanoseconds, atomic so that a test's change
// of it is ordered against the aborts that read it.
var abortStallNs atomic.Int64

func init() { abortStallNs.Store(int64(2 * time.Second)) }

// SetAbortStallBoundForTest sets, until the returned function is called, the bound
// of an aborted stream's writes, so that a test of the rule does not spend 2 s on
// every cell. The production value is 2 s, and it is what ships: nothing but a
// test calls this setter (the end-to-end tests of celeris#1759,
// middleware/sse/internal/h2cclose1759test). The bound is read ONLY when an abort
// replaces the machinery (handOver, which gives the new machinery its write bound,
// and through it armAbort's delay in abortWrite): never by begin, done or Write,
// nor on a write that does not wait.
func SetAbortStallBoundForTest(d time.Duration) (restore func()) {
	old := abortStallNs.Swap(int64(d))
	return func() { abortStallNs.Store(old) }
}

// handOver ends this machinery's watchdog and returns the machinery that takes
// its place for an aborted stream: the same response and poke registration, a
// write bound of min(WriteTimeout, abortStallBound) (WriteTimeout off counts as
// abortStallBound), so that the existing watchdog bounds every write that begins
// after the abort. It returns nil when there is nothing to do: the stream's
// writes are already cut or over, or it has been handed over. begin and done are
// unchanged: they read the writer's pointer to the machinery, which the caller
// replaces, and a write already in flight finishes against this one (done is
// given what begin used).
func (d *detachedWrites) handOver() *detachedWrites {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ended || d.aborted || d.succ != nil || d.closing.Load() || d.hijacked.Load() {
		return nil
	}
	wt := d.wt
	if b := abortStallBound(); wt <= 0 || wt > b {
		wt = b
	}
	nd := &detachedWrites{rc: d.rc, wt: wt, stopPoke: d.stopPoke, aborted: true}
	d.succ = nd
	d.ended = true // its watchdog stands down; poke is forwarded (see poke)
	d.watching.Store(false)
	if d.timer != nil {
		d.timer.Stop()
	}
	return nd
}

// armAbort starts the look at the write that was in flight at the abort (the
// caller arms it only when the writer was held then: see detachedWriter.abortWrite),
// after is how long from now: the bound of the new machinery (min(WriteTimeout,
// abortStallBound), WriteTimeout off counting as abortStallBound), or less when
// the old watchdog would have cut the write sooner (see abortWrite), so that an
// answer never loosens a WriteTimeout below abortStallBound. At the look, if no
// write has begun since (any write that begins is bound by this machinery's own
// watchdog, and the in-flight one has then completed, as calls are serialized) and
// a call still holds the writer, that call is taken for the one the abort found,
// and it is cut (lookAtHeldWriter). A write that completed ends the bound by
// completing: the writer is free, or a write began.
func (d *detachedWrites) armAbort(w *detachedWriter, after time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ended {
		return
	}
	d.abortTimer = time.AfterFunc(after, func() { d.lookAtHeldWriter(w, abortLookEvery, abortLookFor) })
}

// lookAtHeldWriter is the look of armAbort. A call that is not a write holds the
// writer too, for a moment (closed(), the headers, Header, markOver) and does not
// begin a write: one of those at the instant of the look must not be taken for a
// stalled write. So a held writer is looked at again every `every` for `forD`, and
// only a hold that lasts the whole of it is cut; a stalled write holds it for as
// long as the client stalls. It returns whether it cut.
func (d *detachedWrites) lookAtHeldWriter(w *detachedWriter, every, forD time.Duration) bool {
	for i := 0; i < int(forD/every); i++ {
		if d.start.Load() != 0 {
			return false
		}
		if w.wmu.TryLock() {
			w.wmu.Unlock()
			return false
		}
		time.Sleep(every)
	}
	if d.start.Load() != 0 {
		return false
	}
	w.cutWrite()
	return true
}

// abortLookFor and abortLookEvery are how long a held writer is watched at the
// look of armAbort before the hold is taken for a stalled write, and how often.
const (
	abortLookFor   = 100 * time.Millisecond
	abortLookEvery = 10 * time.Millisecond
)

// begin records that a write is starting, and wakes the watchdog if it stood
// down. Two atomic stores, one add and one clock read: nothing that waits.
func (d *detachedWrites) begin() {
	if d.wt <= 0 {
		return
	}
	d.start.Store(int64(time.Since(epoch)))
	d.inflight.Add(1)
	if !d.watching.Load() && !d.closing.Load() {
		d.wake()
	}
}

// done records that the write has returned.
func (d *detachedWrites) done() {
	if d.wt > 0 {
		d.inflight.Add(-1)
	}
}

// wake schedules the watchdog for a write that has just begun.
func (d *detachedWrites) wake() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ended || d.closing.Load() || !d.watching.CompareAndSwap(false, true) {
		return
	}
	if d.timer == nil {
		d.timer = time.AfterFunc(d.wt, d.watch)
		return
	}
	d.timer.Reset(d.wt)
}

// watch is the watchdog's timer: it cuts the stream if a write has been in
// flight for WriteTimeout, looks again when the write it found is due, and
// stands down when there is none (the next write wakes it).
func (d *detachedWrites) watch() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ended || d.closing.Load() {
		d.watching.Store(false)
		return
	}
	if d.inflight.Load() == 0 {
		d.watching.Store(false)
		// A write may have begun after the load and found watching still set:
		// look again, now that it is not. inflight is raised before begin
		// reads watching, so either that write is seen here, or it saw
		// watching false and wakes the watchdog itself (blocked on mu).
		if d.inflight.Load() == 0 {
			return
		}
		d.watching.Store(true)
	}
	// The write is in flight: start was stored before it was counted.
	if left := d.wt - (time.Since(epoch) - time.Duration(d.start.Load())); left > 0 {
		d.timer.Reset(left)
		return
	}
	d.watching.Store(false)
	d.cutLocked()
}

// cutLocked fails the stream's writes; mu is held and the request is not over.
// A stream is cut once: over h2c every deadline in the past is a message to the
// connection's serve goroutine that queues an RST_STREAM for the stream, and a
// stream that is closing has been reset already.
func (d *detachedWrites) cutLocked() {
	if d.closing.Swap(true) {
		return
	}
	_ = d.rc.SetWriteDeadline(pastDeadline)
}

// poke fails the writes of the stream: the drain budget has run out. The
// connection is not kept alive after it: net/http does not keep one whose
// handler's write failed, and the response's last write fails with it.
func (d *detachedWrites) poke() {
	d.mu.Lock()
	if s := d.succ; s != nil {
		d.mu.Unlock() // handed over: the registration on the base context is ours still
		s.poke()
		return
	}
	defer d.mu.Unlock()
	if d.ended {
		return
	}
	d.cutLocked()
}

// stop ends the watchdog and the poke: after it neither touches the response.
func (d *detachedWrites) stop() {
	d.mu.Lock()
	d.ended = true
	if d.timer != nil {
		d.timer.Stop()
	}
	if d.abortTimer != nil {
		d.abortTimer.Stop()
	}
	succ := d.succ
	d.mu.Unlock()
	if d.stopPoke != nil {
		d.stopPoke()
	}
	if succ != nil {
		// Handed over (an abort replaced this machinery): the request's end that
		// reached this one, because it read the writer's pointer before the abort
		// stored the successor, ends the successor's timers too. armAbort checks
		// ended under mu, so a timer it has not yet armed is not armed (celeris#1759).
		succ.stop()
	}
}

// end is called when the request's ServeHTTP is about to return, with the
// handler done. The response still has bytes to write (the end of a chunked
// body, the end of an HTTP/2 stream), and it is the last write net/http makes
// with this deadline: bound it as the others, unless the stream was cut or
// poked, when it fails.
//
// On HTTP/2 the deadline is a message to the serve goroutine, which may be
// handled after the stream is closed; the timer it starts then can reset the
// closed stream once more, WriteTimeout later. net/http's server allows that
// (a duplicate RST_STREAM, which the client ignores).
func (d *detachedWrites) end() {
	d.stop()
	// Not for the machinery an abort made, nor for one an abort has replaced
	// (celeris#1759): the bound of an aborted stream is for the writes of a
	// client that may have stopped, and its job ends at the request's end. The
	// deadline armed here would, on HTTP/2, come to the serve goroutine after the
	// stream has closed and send a second reset, some seconds after a graceful end.
	// The abort may have replaced this machinery after the end loaded it (stop,
	// above, makes any later hand-over refuse), so the check is of succ, under mu.
	d.mu.Lock()
	handed := d.succ != nil
	d.mu.Unlock()
	if d.wt > 0 && !d.aborted && !handed && !d.closing.Load() && !d.hijacked.Load() {
		_ = d.rc.SetWriteDeadline(time.Now().Add(d.wt))
	}
}

// abandon is end for a response that was hijacked: the connection is the
// caller's, and no deadline of ours is set on it.
func (d *detachedWrites) abandon() {
	d.hijacked.Store(true)
	d.stop()
}

// detachedWriter is the http.ResponseWriter that the writes of a StreamWriter
// go through on std. It guards net/http's writer, which does not allow two
// calls at once and none at all after ServeHTTP has returned: HTTP/1 has put
// the response's buffered writer back in its pool by then (a Write that does
// not fit the buffer dereferences nil, one that does lands in a buffer that
// another connection's response may hold) and HTTP/2 panics ("Write called
// after Handler finished"). A handler that takes a StreamWriter and returns
// while a goroutine still writes (a Detach on std without the
// Context.EngineSupportsAsyncDetach check, or no Detach at all) must get an
// error, never a crash and never a byte in another response.
//
// It is installed when the handler takes its StreamWriter (StreamTaken) or
// detaches (StreamDetached), so a request that never streams pays nothing. wmu
// orders every call with each other and with the end of the handler: the bridge
// sets over under wmu right after HandleStream returns (before the bridge's own
// answers), so a call either completes before that or is refused with
// stream.ErrStreamEnded and touches nothing. A call parked in a socket write
// holds wmu; the handler's return cuts that write first (see markOver).
//
// d, the deadline machinery of a detached stream (watchdog, poke, see
// detachedWrites), is nil until StreamDetached sets it. It is an atomic
// pointer, not guarded by wmu: Detach never waits for a write that a goroutine
// of the handler is parked in (it clears the write deadline and installs d at
// once, as it did before the guard; a write that began earlier is not timed by
// the watchdog and ends when the socket takes it, the deadline is cut, or the
// handler returns). A stream that took its writer and never detached has none:
// its writes are not timed, as before.
type detachedWriter struct {
	http.ResponseWriter
	d atomic.Pointer[detachedWrites]

	// wmu guards over, and is held across each call into net/http.
	wmu  sync.Mutex
	over bool
	// final is set under wmu once a StreamWriter's final head (200 and up) was
	// given to net/http, ended once its Close returned nil. failed and wrote are
	// the handler's failure (stdResponseWriter.FailAtReturn), on the handler's
	// goroutine only (celeris#1787).
	final, ended  bool
	failed, wrote bool
	// interim is set under wmu once a StreamWriter sent a 1xx head.
	interim bool
	// early is set once stdResponseWriter.AnswerEmptyAtReturn has refused the
	// later calls, ahead of returned; the handler's goroutine only.
	early bool
	// hijacked is set by Hijack, under wmu, and read without it by cutWrite:
	// a hijacked connection is never cut.
	hijacked atomic.Bool
	// abortPending is set by an abort that came before the stream detached
	// (abortWrite); StreamDetached applies it. Never read by a write.
	abortPending atomic.Bool
}

// begin notes a write for the watchdog of a detached stream and returns what
// done needs: the deadline machinery as it was when the write began (a Detach
// during the write must not make done count a write that begin did not).
func (w *detachedWriter) begin() *detachedWrites {
	d := w.d.Load()
	if d != nil {
		d.begin()
	}
	return d
}

func (w *detachedWriter) done(d *detachedWrites) {
	if d != nil {
		d.done()
	}
}

// markOver refuses every later call of the writer. cut is the handler's return
// (not the deferred end after a panic): a call that is inside net/http then is
// misuse by definition, so its write is cut at once (a deadline in the past)
// instead of waited for, and the return and the shutdown never wait for a
// client that reads nothing. The cut also fails the last bytes net/http writes
// for the response, so that client sees a truncated body. The legitimate path
// finds wmu free. A hijacked connection is the caller's: nothing is cut.
func (w *detachedWriter) markOver(cut bool) {
	if cut && !w.wmu.TryLock() {
		w.cutWrite()
		w.wmu.Lock()
	} else if !cut {
		w.wmu.Lock()
	}
	w.over = true
	w.wmu.Unlock()
}

// cutWrite fails the write a goroutine is parked in. Not under wmu, which that
// write holds: d.poke takes d.mu, and nothing takes d.mu then wmu. Without d
// (never detached) the connection's write deadline is set in the past, as poke
// does.
func (w *detachedWriter) cutWrite() {
	if w.hijacked.Load() {
		return
	}
	if d := w.d.Load(); d != nil {
		d.poke()
		return
	}
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(pastDeadline)
}

// abortWrite is the std engine's end of a Close answer (celeris#1759): not a cut
// at once, which would drop what a client that reads is still taking. The write
// in flight gets abortStallBound from now (armAbort) and the writes that begin
// after get the watchdog at that bound (handOver), so a client that has stopped
// is cut within abortStallBound of its last progress, at every WriteTimeout,
// the negative one included, and one that reads is not. A hijacked stream is left
// alone. A stream that has not detached yet has no machinery to replace: the abort
// is remembered (abortPending) and StreamDetached applies it. The look at the
// write in flight is armed only if the writer is held right after the swap (a
// call is in flight; a write that begins after the swap is the new machinery's);
// a writer that is free has no write to bound, and the new machinery's own bound
// covers the writes that come. Nothing is added to Write, begin or done: the
// machinery is replaced behind the pointer they already load.
func (w *detachedWriter) abortWrite() {
	if w.hijacked.Load() {
		return
	}
	old := w.d.Load()
	if old == nil {
		// Not detached yet (a Close answer given while the Client is starting, in
		// OnConnect): remember it, and StreamDetached applies it when the machinery
		// is installed. The store comes before this second load and the install
		// before StreamDetached's read of the flag, so one of them sees the other;
		// both may, and the second handOver finds the first done.
		w.abortPending.Store(true)
		if old = w.d.Load(); old == nil {
			return
		}
	}
	nd := old.handOver()
	if nd == nil {
		return
	}
	w.d.Store(nd)
	if w.wmu.TryLock() {
		w.wmu.Unlock()
		return // nothing in flight: the new machinery's bound covers the writes to come
	}
	// The look at the write in flight comes nd.wt from now. Where the old
	// machinery was watching it (a WriteTimeout) and would cut it sooner, at that
	// time: an answer does not loosen the bound a stalled write already had.
	after := nd.wt
	if old.wt > 0 && old.inflight.Load() > 0 {
		if rem := old.wt - (time.Since(epoch) - time.Duration(old.start.Load())); rem < after {
			after = max(rem, 0)
		}
	}
	nd.armAbort(w, after)
}

func (w *detachedWriter) Write(p []byte) (int, error) {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if w.over {
		return 0, stream.ErrStreamEnded
	}
	d := w.begin()
	n, err := w.ResponseWriter.Write(p)
	w.done(d)
	return n, err
}

// Header is net/http's header map while the request is running, and a map
// nobody reads once it is over. The caller edits the map after Header
// returns, outside wmu: it is the handler's own, or a call that a user's
// goroutines must not overlap (WriteHeader of a StreamWriter goes through
// streamHeader, which holds wmu).
func (w *detachedWriter) Header() http.Header {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if w.over {
		return http.Header{}
	}
	return w.ResponseWriter.Header()
}

// WriteHeader sends nothing once the request is over.
func (w *detachedWriter) WriteHeader(status int) {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if w.over {
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

// streamHeader is stdResponseWriter.WriteHeader for a guarded stream.
func (w *detachedWriter) streamHeader(s *stream.Stream, status int, headers [][2]string) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if w.over {
		return stream.ErrStreamEnded
	}
	headers = StreamHeadFields(status, headers)
	h := w.ResponseWriter.Header()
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
	w.ResponseWriter.WriteHeader(status)
	s.SetHeadersSent()
	w.final = w.final || status >= 200
	w.interim = w.interim || status < 200 && status != http.StatusSwitchingProtocols
	return nil
}

// returned is the handler's return for a guarded writer: every later call is
// refused (markOver). A handler that failed after only interim (1xx) heads,
// detached or not, is answered 500, as native HTTP/1 answers it. If it failed after its
// response began and did not Close, it then panics with http.ErrAbortHandler,
// on which net/http closes
// an HTTP/1.1 connection without the last chunk and resets an HTTP/2 stream, so
// a cut body is not taken for a whole one (celeris#1787). What was written is
// flushed first, as the native engines send it: net/http drops what it still
// buffers when a handler aborts.
//
// After an early refusal (AnswerEmptyAtReturn) it does not cut again: a call
// holding wmu now is only being refused, and a cut here would take the answer
// just written with it.
//
//go:noinline
func (w *detachedWriter) returned() {
	w.markOver(!w.early)
	if w.failedInterim() {
		w.ResponseWriter.WriteHeader(http.StatusInternalServerError)
		_, _ = w.ResponseWriter.Write([]byte("Internal Server Error"))
		return
	}
	if w.failed && !w.ended && (w.final || w.wrote) && !w.hijacked.Load() {
		if f, ok := w.ResponseWriter.(http.Flusher); ok {
			// Bounded as every write of a detached stream is (the watchdog):
			// its own write deadline is cleared.
			d := w.begin()
			f.Flush()
			w.done(d)
		}
		panic(http.ErrAbortHandler)
	}
}

// failedInterim reports a handler that failed with only interim (1xx) heads on
// the wire, detached or not, so that the 500 is still owed.
func (w *detachedWriter) failedInterim() bool {
	return w.failed && w.interim && !w.final && !w.wrote && !w.ended && !w.hijacked.Load()
}

// flush is Flush with the error: stream.ErrStreamEnded once the request is
// over.
func (w *detachedWriter) flush() error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if w.over {
		return stream.ErrStreamEnded
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		d := w.begin()
		f.Flush()
		w.done(d)
	}
	return nil
}

func (w *detachedWriter) Flush() { _ = w.flush() }

// closed is Close of a StreamWriter: nothing to send on std, an error once the
// request is over.
func (w *detachedWriter) closed() error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if w.over {
		return stream.ErrStreamEnded
	}
	w.ended = true
	return nil
}

// Unwrap lets http.NewResponseController reach net/http's writer.
func (w *detachedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack hands the connection over, and ends the watchdog and the poke for it.
func (w *detachedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if w.over {
		return nil, nil, stream.ErrStreamEnded
	}
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, stream.ErrHijackNotSupported
	}
	conn, brw, err := h.Hijack()
	if err == nil {
		w.hijacked.Store(true)
		if d := w.d.Load(); d != nil {
			d.abandon()
		}
	}
	return conn, brw, err
}
