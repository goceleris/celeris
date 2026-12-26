//go:build linux

// Package epoll implements the epoll-based I/O engine for Linux.
package epoll

import (
	"context"
	"math"
	"sync"
	"sync/atomic"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/engine"
)

// maxPendingBytes is the per-connection back-pressure limit for pending
// writes on H1 connections. Intentionally small (4 MiB) so a stalled
// peer cannot fill server memory with un-ACKed responses. It is held per
// request, not per write (celeris#761): a request that finds more than this
// unsent is not served and the conn is closed (conn.H1State.WriteBacklogged),
// while a response, however large, is staged whole.
//
// maxPendingBytesDetached is the per-connection limit once the
// connection is detached (WebSocket / SSE). Detached middleware owns
// its own flow control — ReadLimit + backpressure — and may legitimately
// echo payloads larger than 4 MiB (RFC 6455 allows frames up to 2^63,
// Autobahn 9.1.6 sends 16 MiB). 64 MiB matches the WS default ReadLimit.
const (
	maxPendingBytes         = 4 << 20  // 4 MiB (H1)
	maxPendingBytesDetached = 64 << 20 // 64 MiB (WS/SSE)
	// maxPendingBytesH2 is the limit for an HTTP/2 connection. Its DATA is
	// already bounded by the flow-control windows the peer grants (what the
	// windows refuse waits in the streams' buffers, bounded per connection by
	// stream.OutboundBudget, celeris#893; a StreamWriter on the worker pool
	// waits for the window instead of queueing past it, and one on the event
	// loop buffers what the window refuses on its stream, charged to that
	// budget but not refused by it, celeris#904), and a
	// peer that reads keeps up to a window of frames queued behind the
	// socket as a matter of course (net/http's client grants 4 MiB per
	// stream, browsers more per connection), so the H1 limit refused, and
	// closed, healthy HTTP/2 connections (celeris#761). 64 MiB, as for a
	// detached connection, still bounds a peer that grants large windows
	// and stops reading.
	maxPendingBytesH2 = 64 << 20
	// maxPendingInputBytes caps the async dispatch input buffer
	// (cs.asyncInBuf) so a client pipelining requests faster than
	// the dispatch goroutine drains them cannot balloon per-conn
	// memory. Same ceiling as the output side (4 MiB) — a full
	// saturated buffer pair is 8 MiB per conn.
	maxPendingInputBytes = 4 << 20
	// pooledBufCap is the largest backing-array capacity a per-conn
	// buffer may retain when its connState returns to connStatePool.
	// asyncInBuf / asyncOutBuf / writeBuf all grow via append to hold a
	// burst (up to writeCap = 4–64 MiB); a single multi-MB request would
	// otherwise pin that oversized array in the pool forever, inflating
	// pooled connState memory (the epoll-h1-async peak-RSS outlier). On
	// release a buffer whose cap exceeds this bound is dropped (set nil)
	// so the GC reclaims it; acquireConnState / append lazily re-grow a
	// fresh small backing array. Buffers at or below the bound keep their
	// capacity, so the zero-alloc steady state (small responses, sub-64 K
	// pipelines) is unchanged. cs.buf is intentionally excluded: it is
	// fixed at resource.BufferSize and never grows past it.
	pooledBufCap = 64 << 10
)

// trimPooledBuf returns b reset to zero length if its capacity is within the
// pooled bound, or nil if it grew past pooledBufCap. Dropping the oversized
// backing array on release keeps a connState that handled one large burst
// from permanently inflating connStatePool; the common small-buffer path
// keeps its capacity and stays allocation-free.
func trimPooledBuf(b []byte) []byte {
	if cap(b) > pooledBufCap {
		return nil
	}
	return b[:0]
}

// writeCap returns the per-write back-pressure limit for cs: a write is
// refused when the bytes still queued before it (cs.pendingBytes) are over
// it. An HTTP/2 conn has maxPendingBytesH2 and a truly-detached one (WS/SSE)
// maxPendingBytesDetached. An HTTP/1 conn has none: its writes are its
// handlers' responses, and a limit per write cut a response off mid-body, a
// large body or the chunks of a StreamWriter (celeris#761). Its limit,
// maxPendingBytes, is held per request instead (overBacklogH1), before the
// handler runs. Async-mode HTTP1 conns set detachMu up front without being
// truly detached; they are HTTP/1 conns here.
func (cs *connState) writeCap() int {
	if cs.h2State != nil {
		return maxPendingBytesH2
	}
	if cs.detachMu != nil && cs.h1State != nil && cs.h1State.Detached.Load() {
		return maxPendingBytesDetached
	}
	return math.MaxInt
}

// overBacklogH1 is the HTTP/1 back-pressure limit (conn.H1State.WriteBacklogged,
// celeris#761): whether the responses cs still has unsent, which the write
// hooks count in pendingBytes, are over maxPendingBytes, i.e. its client
// stopped reading while it kept sending requests. The next request is then
// not served, and the conn is closed once what is queued has gone out.
func (cs *connState) overBacklogH1() bool {
	return cs.pendingBytes > maxPendingBytes
}

// StreamWriteErr is the write-error query of an HTTP/1 conn that is not
// detached (conn.WriteErrQuery, installed by conn.H1State.SetWriteErrQuery),
// asked by a StreamWriter's WriteHeader, Write and Close: with n the
// size of the head, chunk or last chunk about to be staged, and with 0 after
// the write hook (a Flush before Detach does not ask it). It is nil
// while the conn can take the response, conn.ErrConnClosed once the engine has
// torn it down, and conn.ErrWriteRefused once bytes were refused or the
// response unsent plus n is over maxPendingBytesDetached. The last is the cap
// on a response held whole in memory before Detach, the limit a detached or
// HTTP/2 conn has (an HTTP/1 response, however large, is staged whole,
// celeris#761; this bounds it): the write hook only appends for an HTTP/1 conn
// (writeCap), and nothing sends while the handler runs, so a stream of any size
// was staged (celeris#884 item 45, #885 item 30). Asked before the chunk is
// staged, it keeps the chunk that would cross the limit out of the send buffer,
// so what is held is at most the limit, not the limit plus a chunk. It marks
// the refusal as the hook does (writeRefused), so the conn is closed once what
// is staged has gone out. No lock: it runs on the goroutine that runs the
// handler, the loop thread or the dispatch goroutine holding detachMu, as the
// write hook does.
func (cs *connState) StreamWriteErr(n int) error {
	if cs.writeRefused {
		return conn.ErrWriteRefused
	}
	if cs.detachClosed || cs.asyncClosed.Load() {
		return conn.ErrConnClosed
	}
	if cs.pendingBytes+n > maxPendingBytesDetached {
		cs.writeRefused = true
		return conn.ErrWriteRefused
	}
	return nil
}

// Unsent is conn.DrainQuery for a conn that is not detached: the response
// bytes staged and not sent, the figure StreamWriteErr measures the limit
// against. Nothing is sent while the handler runs, so a StreamWriter that
// asks sees what it has written since the handler began (and any response
// before it that the client has not read). No lock, as StreamWriteErr's.
func (cs *connState) Unsent() int { return cs.pendingBytes }

// WaitDrain is conn.DrainQuery for a conn that is not detached: waiting cannot
// make progress, because the response is sent after the handler returns, so it
// returns at once with conn.ErrWaitBeforeDetach.
func (cs *connState) WaitDrain(context.Context, int) error { return conn.ErrWaitBeforeDetach }

// detachedStreamErr is the write-error query of a detached conn
// (conn.WriteErrQuery, swapped in by OnDetach with the guarded write hook),
// whose handler goroutine writes without the loop's lock. What it reports is
// ended by a close or by the guarded hook finding the write refused, and both
// store asyncClosed first (closeConn and shutdown before they set detachClosed
// under mu; the guarded hook under mu, when it finds writeRefused): while it is
// clear the answer is nil and no lock is taken, so a Write and its Flush do not
// take detachMu a second and third time (celeris#884 item 45, #885 item 30).
// Once it is set, writeRefused is read under mu, which the guarded hook holds
// when it sets it, to tell a refusal from a close. The limit is the write
// hook's own (maxPendingBytesDetached): a refusal there is what writeRefused
// records, and the write that took the backlog past it was staged, so n is not
// asked for.
type detachedStreamErr struct {
	cs *connState
	mu *sync.Mutex
}

func (d *detachedStreamErr) StreamWriteErr(int) error {
	cs := d.cs
	if !cs.asyncClosed.Load() {
		return nil
	}
	d.mu.Lock()
	refused := cs.writeRefused
	d.mu.Unlock()
	if refused {
		return conn.ErrWriteRefused
	}
	return conn.ErrConnClosed
}

// Unsent is conn.DrainQuery for a detached conn: the bytes queued for the
// kernel, read under detachMu. It may be asked on the event loop (it is a read).
func (d *detachedStreamErr) Unsent() int {
	d.mu.Lock()
	n := csPendingBytes(d.cs)
	d.mu.Unlock()
	return n
}

// WaitDrain is conn.DrainQuery for a detached conn: it blocks the calling
// goroutine until at most maxUnsent bytes are unsent, the conn ends
// (conn.ErrConnClosed, or conn.ErrWriteRefused when the engine cut the
// response) or ctx is done. It polls the conn under detachMu at a short backoff
// (conn.PollDrain), so the send paths of the engine carry nothing for it. On an
// event loop's thread it returns conn.ErrWaitOnLoop at once, queued or not: that
// thread is the one that sends the bytes, and a wait there would stall every
// conn of the loop until ctx ended.
func (d *detachedStreamErr) WaitDrain(ctx context.Context, maxUnsent int) error {
	if conn.OnLoopThread() {
		return conn.ErrWaitOnLoop
	}
	return conn.PollDrain(ctx, maxUnsent, d.mu, d)
}

// DrainState is conn.DrainHost: the queued bytes and the error that ends a
// wait, under detachMu.
func (d *detachedStreamErr) DrainState() (int, error) {
	cs := d.cs
	if cs.writeRefused {
		return 0, conn.ErrWriteRefused
	}
	if cs.detachClosed || cs.asyncClosed.Load() {
		return 0, conn.ErrConnClosed
	}
	return csPendingBytes(cs), nil
}

// connState holds per-connection state for the epoll engine.
// Fields are ordered for cache line optimization (P4): hot fields first.
type connState struct {
	// Hot path — first cache line:
	fd       int             // 8 bytes
	protocol engine.Protocol // 1 byte
	detected bool            // 1 byte
	dirty    bool            // 1 byte: true when writeBuf has data to flush
	epollOut bool            // 1 byte: true while EPOLLOUT is armed (write backpressure; edge-triggered, like EPOLLIN)
	detectN  uint8           // 1 byte: bytes at the head of buf received but too few to detect on, under detect.PrefaceLen (celeris#870); 0 once detected
	goMoved  bool            // 1 byte: the dispatch goroutine's flush took bytes of a response (left the rest queued, or emptied the queue; resyncPending); under detachMu, consumed by noteWriteProgress (celeris#885 items 35 and 45)
	gateRead bool            // 1 byte: the pool wait's gate found a request in the kernel's receive queue (holdUnreadAtGate, celeris#1104): refusesRecv lets it be read
	linger   uint8           // 1 byte: the lingering close (celeris#1695): lingerNone, lingerOwed, lingerActive. Loop thread; read on close paths only. In what was padding: no field moved
	buf      []byte          // 24 bytes
	writeBuf []byte          // 24 bytes: single append buffer for pending writes
	bodyBuf  []byte          // 24 bytes: zero-copy body slice for writev scatter-gather

	// sendfile holds an in-progress zero-copy sendfile(2) response. Set by
	// the H1 response adapter's SetSendFileFn hook (non-async mode only).
	// flushWrites drives it AFTER writeBuf/bodyBuf drain (preserving
	// ordering with any prior pipelined bytes); on completion or conn close
	// the engine closes the dup'd file it owns. Mutually exclusive with
	// bodyBuf for a given response (the body comes from a file, not a
	// slice). nil when no sendfile is pending.
	sendfile *sendfileState

	// Warm — second cache line:
	pendingBytes int        // 8 bytes
	writePos     int        // 8 bytes: offset into writeBuf for next write(2) call
	dirtyNext    *connState // 8 bytes: intrusive doubly-linked dirty list
	dirtyPrev    *connState // 8 bytes

	// Warm — timeout tracking:
	lastActivity int64 // nanosecond timestamp of last I/O activity (for timeout checks)

	// detectDeadline is the absolute time (UnixNano) by which the protocol
	// must be detected: accept time + ReadHeaderTimeout, 0 for none (the
	// protocol is fixed at accept, the conn was adopted, or ReadHeaderTimeout
	// is off). It is not extended by a read, so a client that dribbles "GE" or
	// the HTTP/2 preface cannot move it. checkTimeouts closes an undetected
	// conn past it; initProtocol hands what is left of it to the H1 header
	// deadline, so detection does not restart the budget. Loop thread only.
	detectDeadline int64

	// writeSince is the clock of a response the kernel has not taken whole
	// (celeris#885 items 35 and 45): the time, in nanoseconds (wall clock), at
	// which the peer last took some of it, or at which the first partial flush
	// left it queued. armEpollOut starts it (the first partial flush of a
	// response: the conn is parked on EPOLLOUT), handleWritable and flushDirty
	// restart it from their partial branches when a flush took bytes of what
	// was queued (noteWriteProgress, never from flushWrites), and endWrite
	// clears it once nothing is queued. checkTimeouts measures WriteTimeout
	// from it for a conn that has it, and IdleTimeout and ReadTimeout from the
	// later of it and lastActivity: lastActivity is the last READ, and a
	// keep-alive conn that is still taking a large response has not been read
	// for as long as the response takes (ReadTimeout cut it), while one that
	// takes nothing is not stalled by lastActivity's measure at all
	// (WriteTimeout never fired for a conn that EPOLLOUT had taken off the dirty
	// list). 0 when nothing is queued. Loop thread; reset on release. (Declared
	// beside lastActivity, which the sweep reads for every conn.)
	writeSince int64

	// Cold — third cache line:
	h1State      *conn.H1State
	h2State      *conn.H2State
	ctx          context.Context
	remoteAddr   string
	writeFn      func([]byte) // cached write function
	detachMu     *sync.Mutex  // non-nil after Detach(); guards writeBuf from event loop + goroutine
	detachClosed bool         // true after closeConn on a detached conn; writeFn becomes no-op

	// peerClosed is set when EPOLLRDHUP reports the peer half-closed (FIN) while
	// a response was still flushing (write backpressure). The conn is closed once
	// its pending write drains, so the response is not truncated. Reset on release.
	// closeWhenFlushed sets it too, when the engine itself ends a conn whose
	// response the kernel has not all taken (Connection: close, a request
	// error, a refused write; celeris#761): the close it defers is the same.
	peerClosed bool

	// closeAckedKnown (see closeSince, below) and writeRefused (see its
	// comment, below) are declared here, beside the other flag, and not with
	// the fields they belong to: next to the 8-byte clocks they leave six
	// bytes of padding each, which put connState across a Go size class
	// (448 to 480 bytes) once detectDeadline was added, and the sweep of
	// 4096 conns cost 7 to 12 percent more (RULE 74, BenchmarkCheckTimeouts865).
	closeAckedKnown bool
	writeRefused    bool

	// gen is the generation of this conn's registration with the loop's epoll
	// set: unique on the loop among the HTTP conns it registered, never 0, and
	// with bit 31 set (httpGenBit), which no driver conn's has. Every
	// epoll_event of the conn (the ADD and every MOD) carries it in Pad, and
	// the run loop drops an event whose generation is not that of the conn in
	// the slot of its descriptor: the event was collected for a conn that has
	// since gone, and its number is another conn's (celeris#885 item 18, the
	// HTTP twin of celeris#771). Drawn by the loop from httpGen on every accept
	// and every adoption, and not counted up on the pooled connState: the same
	// pointer comes back on the reused number, which is the case the check is
	// for. Loop thread; reset on release. (Declared with the flags above, in
	// the 4-byte hole before closeSince: see TestConnStateStaysInItsSizeClass.)
	gen uint32

	// closeAcked, closeAckedKnown and closeSampled have a third user, a live
	// conn's parked response (parkedBelowRate, write_rate_885.go, celeris#885
	// item 51): the baseline of the rate rule's window, sampled by the
	// sweep while writeSince is set and closeSince is 0, forgotten where the
	// response's clock ends (endWriteSlow, the sweep's empty-queue case) and by
	// markClosing, which hands them to the drain below. A conn is in one of the
	// three states at a time.
	//
	// closeSince, closePending and closeAcked are the clock of that deferred
	// close (celeris#876): closeSince is when the engine last saw the close
	// move forward, in nanoseconds, from the request that deferred it
	// (markClosing), then from each flush that took some of the response
	// (noteClosingProgress), then from each sample of the socket that finds
	// the peer has acknowledged more bytes (noteClosingAcked); closePending is
	// how many bytes were queued at the last flush, closeAcked the peer's
	// acknowledged byte count at the last sample (closeAckedKnown: whether
	// there is one) and closeSampled when that was. checkTimeouts reaps a conn
	// whose closeSince is older than closingDrainBound, and measures nothing
	// else on it: lastActivity is the last READ, and a conn that is closing is
	// no longer read. 0 when no deferred close is under way. A truly-detached
	// conn (WS/SSE) is never in that state (closeWhenFlushed closes it at
	// once), and uses the same fields as the clock of a stall: how long its peer
	// has taken none of the bytes queued for it, bounded by WriteTimeout
	// (detachedStalled, celeris#888 items 38 and 39), started by the sweep that
	// finds bytes queued and cleared by the one that finds none. Worker-thread-
	// only; reset on release.
	closeSince   int64
	closePending int
	closeAcked   uint64
	closeSampled int64

	// writeRefused records that response bytes were lost (celeris#761): a
	// write hook refused them because the conn's backlog was already over
	// writeCap, or the write the zero-copy body hook made failed, or a
	// staged file could not be read. It is never silent: the site that ran
	// the handler closes the conn (closeWhenFlushed) instead of leaving the
	// client waiting for bytes that will not come. Sticky until release.
	// Written under detachMu when the conn has one, like the buffers it
	// guards. (Declared with peerClosed, above.)

	// drainDeadline bounds how long checkTimeouts defers the idle-deadline
	// reap of a truly-detached conn whose terminal bytes (SSE last event, WS
	// close echo) are still queued: stamped now+detachDrainGrace on the first
	// deferred sweep, cleared whenever the middleware pushes the idle deadline
	// back out. 0 when no drain is being waited on. Worker-thread-only;
	// reset on release.
	drainDeadline int64

	// WebSocket recv backpressure (detached conns only):
	recvPaused bool // engine-side current state (single-threaded write)
	// halfCloseOwed (loop thread only) records an EPOLLRDHUP that
	// onPeerHalfClose could not act on because the conn's dispatch goroutine
	// held detachMu across a handler: the event is edge-triggered and will
	// not come again, so the goroutine's hand-back (drainDetachQueue) runs
	// onPeerHalfClose once more (celeris#885 items 27 and 36). Reset on
	// release. (Declared here for the padding before recvPauseDesired.)
	halfCloseOwed bool
	// relinkOwed (guarded by asyncInMu) is set by the dirty pass or the
	// EPOLLOUT resume when they give the conn up because its dispatch
	// goroutine holds detachMu across a handler (celeris#669). The goroutine
	// hands cs back through the detach queue at its next park, and
	// drainDetachQueue puts it on the dirty list again. relinkPending
	// (loop-thread-only) is the loop's side of the same debt: while it is
	// set the conn is not offered to a transplant, because the loop has not
	// yet seen it as the handler left it. Any entry that puts cs back on the
	// dirty list clears it, the goroutine's own partial-flush entry included.
	// A deferred hand-off does not rely on it for memory safety: that
	// finishes only after the goroutine's exit and never pools cs. (Declared
	// with halfCloseOwed, in the two bytes of padding before recvPauseDesired:
	// TestConnStateStaysInItsSizeClass.)
	relinkOwed       bool
	relinkPending    bool
	recvPauseDesired atomic.Bool // requested state from middleware goroutine

	// Async handler dispatch (Config.AsyncHandlers=true, HTTP1 only):
	// Incoming bytes are appended to asyncInBuf under asyncInMu by the
	// worker. A single dispatch goroutine per conn drains asyncInBuf
	// via a double-buffer swap with asyncOutBuf (zero-alloc on the hot
	// path) and runs ProcessH1 over the pulled data. The goroutine
	// stays alive across requests — after draining, it blocks on
	// asyncCond.Wait rather than exiting, so a subsequent read from
	// the same keep-alive conn reuses the goroutine instead of paying
	// the spawn cost each request. Matches net/http's goroutine-per-
	// conn model while preserving HTTP/1.1 pipelining order (ProcessH1
	// handles pipelined requests in one shot via its internal offset
	// loop).
	asyncInBuf  []byte
	asyncOutBuf []byte
	asyncInMu   sync.Mutex
	asyncCond   sync.Cond   // L = &asyncInMu; signaled by worker on new data or close
	asyncRun    bool        // true while the dispatch goroutine is alive
	asyncParked bool        // true while the dispatch goroutine is parked in asyncCond.Wait (idle between requests); guarded by asyncInMu. #383 transplant only moves a promoted conn caught parked (not mid-ProcessH1, since the double-buffer swap empties asyncInBuf during processing).
	asyncClosed atomic.Bool // set by worker's close path; goroutine exits next iter
	// asyncQuiesce (#383) asks a promoted conn's dispatch goroutine to exit
	// cleanly (NOT close the conn) so the fd can be transplanted to io_uring.
	// Set by tryTransplant on the loop thread after detaching the fd from epoll;
	// the goroutine, on its next park, sees it, exits, and enqueues cs on
	// detachQueue for the loop to finish the handoff.
	asyncQuiesce atomic.Bool
	// xferAsked (celeris#657 P8) is set by this conn's dispatch goroutine,
	// by CAS, when it queues a park-boundary examination request on its
	// loop, and cleared by the loop when it drains or withdraws the ask. It
	// deduplicates the queue to one entry per park.
	xferAsked atomic.Bool
	// transplantPending (#383, loop-thread-only) marks a conn detached for
	// transplant whose dispatch goroutine must drain+exit first; drainDetachQueue
	// completes the handoff at the first entry it drains after that exit.
	transplantPending bool
	// transplanted (loop-thread-only) is set by finishTransplantHandoff once
	// the fd is handed over. Such a connState is never returned to the pool —
	// the goroutine's exit entry may still be queued behind the entry the
	// hand-off finished on — so every later entry finds this set and does
	// nothing (celeris#669).
	transplanted bool
	// h2Switched is set by switchToH2Local, under asyncInMu, after it has
	// written cs.h1State, cs.h2State and cs.protocol, and is what the loop
	// thread reads of them for a promoted conn (drainRead's async gate, under
	// the same lock): a true read orders every later read of the three after
	// those writes, which the dispatch goroutine makes holding cs.detachMu and
	// the loop thread does not take. A conn that is not switched is HTTP/1 by
	// construction (a promoted conn started as one), so the gate never reads
	// cs.protocol while the goroutine may be writing it (celeris#885 item 28).
	// Reset on release.
	h2Switched bool
	// dispatched (loop thread only) is set at every spawn of this conn's
	// dispatch goroutine, and stays set until release: the conn has had a
	// goroutine, so a detach-queue entry the goroutine made can still name cs
	// after the goroutine is gone, and after a revert (asyncPromoted below) the
	// conn is inline again, where the two sites that pool a connState for a
	// conn with no goroutine (an inline Hijack, an immediate transplant) would
	// pool it under that entry (celeris#654, #668, #669). Both leave a
	// dispatched conn to the garbage collector instead. (Declared with
	// h2Switched, in the byte of padding before the atomic that follows:
	// TestConnStateStaysInItsSizeClass.) Reset on release.
	dispatched bool
	// asyncPromoted: once an async-marked route is observed on this conn
	// while it ran inline on the event loop (per-handler async, celeris
	// #300), the conn is promoted: every subsequent recv goes straight to the
	// dispatch goroutine instead of retrying the inline fast path. It is
	// reversible (celeris#364): the dispatch goroutine, at a park with nothing
	// queued, clears it when the route that promoted the conn has de-promoted,
	// and the conn is inline again (serveAsync). Atomic because the goroutine
	// writes it while the loop thread reads it without a lock (drainRead's
	// gate, the shutdown gates); the goroutine's last access to cs is the
	// clear, under asyncInMu, so a loop that reads false owns every field the
	// goroutine wrote. The loop sets it at promotion and at partial-state
	// promotion, which has no route and never reverts. Reset on release.
	asyncPromoted atomic.Bool
	// asyncH2Promoted signals that runAsyncHandler observed ErrUpgradeH2C
	// and completed the cs-local H1→H2 swap under detachMu. The worker
	// must finish the promotion in drainDetachQueue (append fd to
	// l.h2Conns — the only worker-thread-owned piece) and keep the conn
	// alive instead of closing it.
	asyncH2Promoted atomic.Bool

	// asyncDetachUnlocked is set by OnDetach when it releases detachMu
	// on behalf of the dispatch goroutine. runAsyncHandler observes it
	// after ProcessH1 returns and skips the symmetric final Unlock
	// (otherwise it would unlock an already-released mutex). Cleared by
	// releaseConnState. See internal/engine/iouring/conn.go for the full rationale
	// (celeris#273) — pre-fix, /ws and /events would TIMEOUT on
	// iouring+async or epoll+async because the dispatch goroutine
	// deadlocked on its own re-entrant Lock attempt when the middleware
	// emitted the 101 / SSE headers right after Detach.
	asyncDetachUnlocked bool

	// asyncDetachPending defers worker-private OnDetach mutations
	// (detachedCount++ and eventfd allocation + EPOLL_CTL_ADD) to
	// drainDetachQueue, which runs on the event-loop thread. In
	// async mode the dispatch goroutine fires OnDetach and cannot
	// safely mutate l.detachedCount (race with the event-loop's
	// adaptiveTimeout read) or the eventFD slot (race with the event
	// loop's epoll_wait set). The flag is set by OnDetach and
	// cleared by drainDetachQueue once the bookkeeping runs.
	asyncDetachPending bool

	// detachCounted: this conn is in l.detachedCount. Loop thread only: set
	// where the count is raised (OnDetach in sync mode, drainDetachQueue in
	// async mode), cleared where it is lowered (closeConn). A conn closed
	// between the async OnDetach and the drain's increment, which is where a
	// panic inside OnDetach's window leaves it (celeris#844), was never
	// counted, and lowering the count for it would take another detached
	// conn's place (the io_uring twin is its detachCounted, celeris#549).
	detachCounted bool

	// hijacked is set by hijackConn (Context.Hijack) once the fd has been
	// detached from the engine and handed to the caller as a net.Conn. In
	// async mode hijackConn runs ON the dispatch goroutine (inside
	// ProcessH1 → ErrHijacked), which still touches cs after ProcessH1
	// returns — so the connState MUST NOT be released by hijackConn (#3.1),
	// and since celeris#668 it is never returned to the pool at all.
	//
	// Off-thread, hijackConn also enqueues cs at once, and the loop's
	// drainDetachQueue takes the conn out of l.liveConns and l.connCount,
	// which are the loop's and which the dispatch goroutine must not touch
	// (celeris#668). Until that runs, the conn's entry stays in the live set
	// with its descriptor already closed, so the live-set walkers and the
	// dirty pass skip a conn with this flag set. They read it without any
	// lock the goroutine holds, hence atomic; hijackConn stores it before it
	// releases the descriptor number.
	hijacked atomic.Bool

	// hijackSettled (loop-thread-only) records that drainDetachQueue has
	// taken an off-thread-hijacked conn out of the loop's state. Such a
	// connState is never returned to the pool — queue entries made before
	// or after the hijack may still name it — so every later entry finds
	// this set and does nothing (celeris#668).
	hijackSettled bool

	// h2GoAwaySent records that a graceful shutdown has sent this HTTP/2
	// conn its GOAWAY (celeris#759; Loop.h2PoolSettled). Loop thread; reset
	// on release.
	h2GoAwaySent bool

	// closeOwed (guarded by asyncInMu) is set by closeConn when it finds
	// detachMu held by this conn's RUNNING dispatch goroutine — i.e. held
	// across a user handler — and leaves the close to that goroutine
	// instead of parking the loop on the lock for the rest of the handler
	// (celeris#669). asyncClosed is already set, so the goroutine exits at
	// its next check; the exit path that finds closeOwed hands cs back
	// through the detach queue, whose asyncClosed branch runs closeConn
	// again, on the loop thread, with the lock free.
	closeOwed bool

	// readEnded (guarded by asyncInMu) records that the read side ended (a
	// read returned 0) while the dispatch goroutine still had a request to
	// serve: it closes the conn once it has served what arrived
	// (celeris#1855). Reset on release.
	readEnded bool

	// closeErr (loop-thread-only) is the I/O error a drainRead branch met
	// while a running handler held detachMu. That branch used to flush and
	// deliver it to OnError under the lock before closing; it now leaves
	// both to closeConn, which does them under the lock when the close
	// actually runs (celeris#669).
	closeErr error

	// liveIdx is this conn's index into l.liveConns (the dense slice of
	// live connStates iterated by checkTimeouts, the sweep and shutdown).
	// -1 when not present. Maintained by addLiveConn/removeLiveConn for O(1)
	// removal (#318). Loop-thread-only, like liveConns itself (celeris#668).
	// (Declared last: an 8-byte field among the flags above leaves a five-byte
	// hole, which is the room writeSince needed to stay in the size class,
	// TestConnStateStaysInItsSizeClass.)
	liveIdx int
}

var connStatePool = sync.Pool{
	New: func() any {
		return &connState{
			writeBuf: make([]byte, 0, 4096),
		}
	},
}

func acquireConnState(ctx context.Context, fd int, bufSize int, async bool) *connState {
	cs := connStatePool.Get().(*connState)
	cs.fd = fd
	cs.ctx = ctx
	cs.liveIdx = -1
	cs.detectDeadline = 0
	cs.writeBuf = cs.writeBuf[:0]
	cs.writePos = 0
	if cap(cs.buf) >= bufSize {
		cs.buf = cs.buf[:bufSize]
	} else {
		cs.buf = make([]byte, bufSize)
	}
	// Async handler dispatch: allocate detachMu so handler goroutine and
	// worker serialize writeBuf access. Harmless when unused.
	if async {
		cs.detachMu = &sync.Mutex{}
		cs.asyncCond.L = &cs.asyncInMu
	}
	return cs
}

// h2OwedAt is the time (UnixNano) of the last sweep that found this HTTP/2 conn
// with a stream the server owes an answer for (H2State.ServerOwes), 0 if none
// yet. checkTimeouts exempts such a conn from ReadTimeout and IdleTimeout, whose
// clock is the client's last frame, and when the stream ends the idle period
// starts there, within a sweep, as net/http starts its idle timer when the last
// stream closes (celeris#889). Not lastActivity: that is the sweep's write
// clock too (sweepWriteClock). It lives in detectDeadline, which is free once
// the protocol is detected (initProtocol hands what is left of it to the H1
// header deadline and the deciding read zeroes it; a conn that is fixed at
// accept or adopted never had one) and which connState has no room beside:
// TestConnStateStaysInItsSizeClass. Valid for a detected conn only; loop thread;
// zeroed on release with detectDeadline.
func (cs *connState) h2OwedAt() int64 {
	if !cs.detected {
		return 0
	}
	return cs.detectDeadline
}

// noteH2Owed records a sweep that found cs, a detected HTTP/2 conn, owing a
// stream's answer (h2OwedAt).
func (cs *connState) noteH2Owed(now int64) { cs.detectDeadline = now }

// clearH2Owed forgets the last sweep that found a stream owed (h2OwedAt): a
// request deadline reset the stream, and the conn's idle period is not kept for
// it.
func (cs *connState) clearH2Owed() {
	if cs.detected {
		cs.detectDeadline = 0
	}
}

func releaseConnState(cs *connState) {
	cs.h1State = nil
	cs.h2State = nil
	cs.ctx = nil
	cs.writeFn = nil
	cs.remoteAddr = ""
	cs.dirtyNext = nil
	cs.dirtyPrev = nil
	cs.protocol = 0
	cs.h2Switched = false
	cs.detected = false
	cs.detectN = 0
	cs.gateRead = false
	cs.detectDeadline = 0
	cs.dirty = false
	cs.epollOut = false
	cs.goMoved = false
	cs.pendingBytes = 0
	cs.writePos = 0
	cs.lastActivity = 0
	cs.detachMu = nil
	cs.detachClosed = false
	cs.recvPaused = false
	cs.recvPauseDesired.Store(false)
	cs.bodyBuf = nil
	if cs.sendfile != nil {
		cs.sendfile.close()
		cs.sendfile = nil
	}
	cs.asyncInBuf = trimPooledBuf(cs.asyncInBuf)
	cs.asyncOutBuf = trimPooledBuf(cs.asyncOutBuf)
	cs.writeBuf = trimPooledBuf(cs.writeBuf)
	cs.peerClosed = false
	cs.linger = lingerNone
	cs.closeSince = 0
	cs.writeSince = 0
	cs.closePending = 0
	cs.closeAcked = 0
	cs.closeAckedKnown = false
	cs.closeSampled = 0
	cs.writeRefused = false
	cs.drainDeadline = 0
	cs.asyncRun = false
	cs.asyncParked = false
	cs.asyncClosed.Store(false)
	cs.asyncQuiesce.Store(false)
	cs.xferAsked.Store(false)
	cs.transplantPending = false
	cs.transplanted = false
	cs.asyncPromoted.Store(false)
	cs.dispatched = false
	cs.asyncDetachUnlocked = false
	cs.asyncDetachPending = false
	cs.detachCounted = false
	cs.liveIdx = -1
	cs.hijacked.Store(false)
	cs.hijackSettled = false
	cs.h2GoAwaySent = false
	cs.closeOwed = false
	cs.closeErr = nil
	cs.relinkOwed = false
	cs.readEnded = false
	cs.relinkPending = false
	cs.halfCloseOwed = false
	cs.gen = 0
	cs.fd = 0
	connStatePool.Put(cs)
}
