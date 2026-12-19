package postgres

import (
	"context"
	"crypto/rand"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/goceleris/celeris/driver/internal/async"
	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
	"github.com/goceleris/celeris/internal/engine"
)

// maxDirectResultBytes is the default of the per-query result buffer cap (the
// setting is [Connector.WithMaxResultBytes] and [WithMaxResultBytes]), on the
// payload of the DataRows, wherever a reply is buffered whole: direct mode, which pins
// syncMode=true (lazy streaming cannot activate because the caller goroutine IS
// the dispatcher: a blocking channel send would deadlock), and the sync fast
// path of a non-direct pool while its poll has not returned. A row that would
// take the buffer past it is not appended: the request fails with
// ErrResultTooBig, the rows buffered up to then are what the caller reads before
// the error, and the rest of the reply is read and discarded. 64 MiB matches the
// WebSocket detach-limit on the engine side and gives typical result sets a
// wide margin.
const maxDirectResultBytes = 64 << 20

// syncRoundTripper is the optional interface for event-loop workers that
// support a combined write+read fast path. On Linux, the standalone eventloop
// worker implements this; on other platforms it's nil.
type syncRoundTripper interface {
	WriteAndPoll(fd int, data []byte, rbuf []byte, onRecv func([]byte)) (ok bool, err error)
}

// syncBusyRoundTripper is the no-yield variant used by drivers opened
// WithEngine (caller is a LockOSThread'd celeris HTTP engine worker).
type syncBusyRoundTripper interface {
	WriteAndPollBusy(fd int, data []byte, rbuf []byte, onRecv func([]byte)) (ok bool, err error)
}

// pgSyncLoop adapts the mini-loop's two sync variants behind a single
// WriteAndPoll method. Opened-WithEngine conns set busy=<impl> to route
// through WriteAndPollBusy (skips runtime.Gosched — locked-M-safe);
// standalone conns set busy=nil and route through the yielding variant.
type pgSyncLoop struct {
	sync syncRoundTripper
	busy syncBusyRoundTripper
}

func (s *pgSyncLoop) WriteAndPoll(fd int, data []byte, rbuf []byte, onRecv func([]byte)) (bool, error) {
	if s.busy != nil {
		return s.busy.WriteAndPollBusy(fd, data, rbuf, onRecv)
	}
	return s.sync.WriteAndPoll(fd, data, rbuf, onRecv)
}

// useBusySync enables the no-yield busy-poll variant when the driver was
// opened WithEngine. The handler that invokes us will run on the celeris
// HTTP engine's LockOSThread'd worker, where runtime.Gosched triggers
// stoplockedm+startlockedm futex storms.
func (c *pgConn) useBusySync(enable bool) {
	if !enable || c.syncLoop == nil {
		return
	}
	if sb, ok := c.loop.(syncBusyRoundTripper); ok {
		c.syncLoop.busy = sb
	}
}

// requestKind tags the in-flight pgRequest so the event loop's recv handler
// can pick the right protocol state machine.
type requestKind int

const (
	reqSimple requestKind = iota
	reqExtended
	reqStartup
	reqPrepare
	reqCopyIn
	reqCopyOut
)

// pgRequest represents a single round trip on a pgConn. Fields are filled on
// the event-loop goroutine and read on the goroutine that called
// QueryContext / ExecContext / Ping after doneCh closes.
//
// pgRequest is pooled (see pgRequestPool) so the per-op struct / channel /
// slice allocations amortize across queries. Callers must obtain a fresh
// instance via acquirePgRequest and release via releasePgRequest after
// consuming its result — the pool owns the underlying slab buffers that back
// rows/rowFields/rowSlab so they must not be retained by the caller.
type pgRequest struct {
	ctx      context.Context
	kind     requestKind
	simple   protocol.SimpleQueryState
	extended protocol.ExtendedQueryState
	startup  *protocol.StartupState
	prep     *prepareState
	copyIn   *protocol.CopyInState
	copyOut  *protocol.CopyOutState
	// copyReady fires (exactly once) when a CopyInResponse arrives; the
	// driver goroutine waits on it before streaming CopyData frames. We use
	// a dedicated channel so the goroutine that called CopyFrom can block
	// without consuming doneCh (which still signals terminal completion).
	copyReady     chan struct{}
	copyReadyOnce sync.Once
	// onCopyRow is invoked on the event-loop goroutine for each CopyData
	// payload that arrives during COPY OUT. The slice aliases the Reader's
	// buffer, so callers must copy if they want to retain bytes.
	onCopyRow func([]byte) error
	columns   []protocol.ColumnDesc
	// rows holds copies (not aliases) of every DataRow payload; the event
	// loop hands us slices into the Reader's internal buffer, so we must
	// copy before the next Feed.
	//
	// Storage layout to amortize allocations for small result sets:
	//   rowFields — a single backing [][]byte that we carve into one
	//               row-view per DataRow. Each row-view is row-slice
	//               into rowFields.
	//   rowSlab   — a single []byte slab we append to for every
	//               non-nil field. Each field-slice into rows[n][k]
	//               is rowSlab[start:end].
	// Both are owned by the pool; Reset truncates (cap retained).
	rows      [][][]byte
	rowFields [][]byte
	rowSlab   []byte
	tag       string
	err       error
	doneCh    chan struct{}
	// streaming fields: when rowCh is non-nil, dispatch sends each DataRow
	// to rowCh instead of buffering into rows/rowFields/rowSlab. colsCh is
	// signaled once RowDescription is parsed so the caller can return a
	// streamRows before all data arrives.
	rowCh     chan [][]byte
	colsCh    chan struct{}
	streamErr atomic.Pointer[error] // set before closeRowCh so readers see the error race-free
	// srvErr is the last ErrorResponse dispatch read for this request. A server
	// that ends the connection sends its error first (FATAL 57P01 after
	// pg_terminate_backend) and no ReadyForQuery after it, so the state machine
	// never returns it; failAll gives it to the caller in place of a bare
	// close. Set only on an ErrorResponse; atomic because failAll can run on
	// another goroutine than dispatch.
	srvErr atomic.Pointer[protocol.PGError]
	// The streaming channels are closed from two goroutines: dispatch (a
	// request that finishes, an error) and failAll (the conn closes), while
	// OnRow may be sending on rowCh from dispatch. They are closed only
	// through closeRowCh and closeColsCh, never with close() (celeris#887).
	//
	//   chMu     guards rowCh's publication, rowChClosing, abortCh and colsChClosed
	//   sendMu   OnRow holds it for reading across its send; closeRowCh takes
	//            it for writing to close rowCh, so no send is in flight at the close
	//   abortCh  closed by closeRowCh before it takes sendMu, to release an
	//            OnRow blocked on a full rowCh; created by that OnRow, or by
	//            closeRowCh if none is blocked
	//
	// Lock order: sendMu (read), then chMu. closeRowCh never holds chMu
	// while it waits for sendMu.
	chMu         sync.Mutex
	rowChClosing bool
	colsChClosed bool
	// rowChClosed is guarded by sendMu, and fromPool is set once; both sit here,
	// with the other bools, so that the conn field below does not take the
	// struct over a size class (576 to 640 bytes), which every request that is
	// not pooled would pay on each call.
	rowChClosed bool
	fromPool    bool
	abortCh     chan struct{}
	sendMu      sync.RWMutex
	// failPins counts the failAll sweeps that took r off the pending queue and
	// have not finished with it yet. failAll runs on the loop (or the closing)
	// goroutine, while the caller that r's fail() woke can already be
	// releasing r: releasePgRequest resets r's fields and recycles it, so a
	// failAll still inside closeRowCh / closeColsCh / fail would race that
	// reset, and one that comes in after the pool handed r to a new query would
	// close that query's channels and fail it with the old error. failAll pins
	// under pendingMu (the same lock failReq takes to find r, so a failReq that
	// misses r sees the pin), and unpins as its last act on r;
	// releasePgRequest drops a pinned request instead of pooling it.
	failPins atomic.Int32
	// syncMode suppresses the lazy streaming promotion (promoteToStreaming)
	// when the request is being handled on the sync fast path
	// (WriteAndPoll). The sync path runs dispatch on the calling goroutine,
	// so a blocking channel send would deadlock. When syncMode is true,
	// dispatch buffers all rows in req.rows regardless of count. The sync
	// fast path clears this flag before falling through to the async wait
	// so that subsequent dispatches can promote to streaming if needed.
	// Atomic because the caller goroutine clears it while the event-loop
	// goroutine may concurrently read it in dispatch.
	syncMode atomic.Bool
	// conn is the conn the request is queued on, set by enqueue and dropped on
	// release. promoteToStreaming, which runs on the loop with only the request
	// in hand, marks the conn busy through it (pgConn.streaming).
	conn *pgConn
	// doneFlag / doneMu guard close(doneCh) so concurrent completion sites —
	// the event loop's dispatch (onRecv), failAll (onClose), and failReq
	// (Write error) — cannot double-close. We use a (mu, bool) pair rather
	// than sync.Once because the pgRequest is pooled and reused; sync.Once's
	// internal state cannot be reset in-place (it embeds a mutex whose
	// runtime lock chain would be corrupted by a zero-value overwrite).
	doneMu   sync.Mutex
	doneFlag bool
	// abandoned is set under doneMu by a caller whose context ended while it
	// waited for the reply (waitForQueryRows): the rows that still arrive are
	// dropped, not buffered, so a cancel the server did not act on does not
	// buffer the rest of the result.
	abandoned bool
	// doneAtom is the lockless mirror of doneFlag. The spin-wait fast path
	// checks it without acquiring doneMu. Set to 1 by finish()/fail()
	// immediately before signaling doneCh; reset to 0 in acquirePgRequest.
	doneAtom atomic.Uint32
	// finished is set atomically as the very last action in finish()/fail(),
	// AFTER the mutex is released and the channel is signaled. It guards
	// pool-put: releasePgRequest only returns the request to the pool when
	// finished is true, preventing a race where a new acquirePgRequest
	// reuses the request while finish()/fail() is still reading its fields.
	finished atomic.Bool
	// slabBytes is the payload bytes buffered in total, over every slab chunk
	// (rowSlab is the current one): what maxDirectResultBytes bounds.
	slabBytes int
	// maxBytes is the result buffer cap of this request, set by enqueue from the
	// connection's setting; 0 is the default, maxDirectResultBytes.
	maxBytes int
}

// finish signals completion of the request exactly once. Safe for
// concurrent callers.
//
// Semantics are slightly unusual because the pgRequest is pooled: for
// pooled instances we send on a buffered (cap=1) channel and the wait()
// path does a single recv, so the channel is reusable across life-cycles
// without close. For non-pooled instances (legacy code paths and tests)
// the channel is unbuffered and we fall back to close-broadcast — wait()
// works the same whether it receives a value or sees a closed channel.
func (r *pgRequest) finish() {
	r.endStream()
	r.doneMu.Lock()
	if r.doneFlag {
		r.doneMu.Unlock()
		return
	}
	r.doneFlag = true
	r.doneAtom.Store(1)
	ch := r.doneCh
	fromPool := r.fromPool
	r.doneMu.Unlock()
	if fromPool {
		// Non-blocking send — buffer size 1, flag-guarded against re-entry.
		select {
		case ch <- struct{}{}:
		default:
		}
		r.finished.Store(true)
		return
	}
	close(ch)
	r.finished.Store(true)
}

// fail records err on r and signals completion exactly once. Only the first
// caller's err wins — subsequent failers (e.g. failReq racing with onClose's
// failAll on the same request) are no-ops. Safe for concurrent callers.
//
// Callers that already hold exclusive access (e.g. the event-loop dispatch
// goroutine, which serializes all dispatch and all onClose callbacks) may
// continue to set r.err directly and call r.finish(); fail() is for the
// two-goroutine paths where failReq (caller) races failAll (event loop).
func (r *pgRequest) fail(err error) {
	r.endStream()
	r.doneMu.Lock()
	if r.doneFlag {
		r.doneMu.Unlock()
		return
	}
	r.doneFlag = true
	r.err = err
	r.doneAtom.Store(1)
	ch := r.doneCh
	fromPool := r.fromPool
	r.doneMu.Unlock()
	if fromPool {
		select {
		case ch <- struct{}{}:
		default:
		}
		r.finished.Store(true)
		return
	}
	close(ch)
	r.finished.Store(true)
}

// pollFinished reports whether the request a sync poll ran finished with its
// ReadyForQuery before the poll's error (the end of the connection, read after
// the reply) was returned. Such a request is a complete result, not a failed one:
// it was popped and finished by dispatch (doneFlag, no error; a failAll sets the
// error), so the caller keeps its result. The connection is marked closed so the
// pool discards it and the next call gets the connection-loss error.
func (c *pgConn) pollFinished(req *pgRequest) bool {
	req.doneMu.Lock()
	ok := req.doneFlag && req.err == nil
	req.doneMu.Unlock()
	if ok {
		c.closed.Store(true)
	}
	return ok
}

// failedErr returns the error a sync poll's caller gives back for a request the
// poll failed: the error r was failed with (the first fail's: a failAll that the
// same poll triggered, because the loop's onClose runs inside WriteAndPoll, sets
// it before the caller's failReq) or, when none is, the poll's own error. It is
// the connection-loss error either way (lostError): when the caller's failReq
// stored the raw poll error first (ErrUnknownFD after the worker tore the fd
// down, ECONNRESET) the failAll that follows finds the request done and changes
// nothing, and the caller would return that raw error, which matches neither
// ErrClosed nor io.ErrUnexpectedEOF.
func (r *pgRequest) failedErr(fallback error) error {
	r.doneMu.Lock()
	err := r.err
	r.doneMu.Unlock()
	if err == nil {
		err = fallback
	}
	if errors.Is(err, engine.ErrQueueFull) {
		return err // nothing was sent, the conn is alive (see writeRaw)
	}
	return lostError(err)
}

// pgRequestPool amortizes pgRequest + its embedded state machines + its
// doneCh + rows/rowFields/rowSlab across queries on the hot path. We do NOT
// pool the copy machinery (copyReady/copyIn/copyOut/onCopyRow): those rare
// paths rebuild their own pgRequest directly.
var pgRequestPool = sync.Pool{
	New: func() any {
		return &pgRequest{
			// Pre-sized for the common "single column, single row" result
			// so SELECT 1 / SELECT id FROM t WHERE ... never re-grows.
			rows:      make([][][]byte, 0, 4),
			rowFields: make([][]byte, 0, 8),
			rowSlab:   make([]byte, 0, 128),
			// Buffered size-1 channel so finish() performs a non-blocking
			// send and wait() a recv. Reusable across life-cycles (drained
			// on acquire), unlike close(chan) which is one-shot.
			doneCh: make(chan struct{}, 1),
		}
	},
}

// acquirePgRequest returns a reset pgRequest ready for reqSimple or
// reqExtended use. Callers must set ctx/kind and either .simple/.extended
// state via the embedded value fields before enqueuing.
func acquirePgRequest() *pgRequest {
	r := pgRequestPool.Get().(*pgRequest)
	// Guard against the pool returning a request whose previous finish()
	// or fail() call has not yet fully returned (the event-loop goroutine
	// may still be reading fields after the handler goroutine called
	// releasePgRequest). If finished is not set, discard and allocate new.
	if !r.finished.Load() {
		r = pgRequestPool.New().(*pgRequest)
	}
	r.finished.Store(false)
	r.fromPool = true
	// Drain any stale signal left on the buffered doneCh (e.g. if the
	// previous life-cycle completed but wait()'s ctx fired first and it
	// returned before consuming the signal). The channel stays reusable:
	// no allocation on the hot path.
	select {
	case <-r.doneCh:
	default:
	}
	// Reset the completion flags so finish() can signal the (now-drained)
	// channel. doneMu is NOT reset — its zero value is always a valid
	// unlocked mutex, and a prior life cycle always left it unlocked.
	r.doneFlag = false
	r.abandoned = false
	r.doneAtom.Store(0)
	return r
}

// releasePgRequest returns r to the pool. The caller must have already
// consumed any row/columns data before calling — the slabs are truncated
// in place and subsequent Gets will overwrite them.
func releasePgRequest(r *pgRequest) {
	if r == nil || !r.fromPool {
		return
	}
	// Only return to the pool if finish()/fail() has fully completed.
	// If the event-loop goroutine is still inside finish(), drop the
	// request and let GC reclaim it — acquirePgRequest will allocate
	// a fresh one instead.
	if !r.finished.Load() {
		return
	}
	// A failAll sweep that holds r is still closing its channels and failing
	// it (see failPins): recycling r now would reset those fields under it, or
	// hand a request it is about to close to the next query. Drop r the way
	// the unfinished case above does; the sweep's last act on r is the unpin.
	if r.failPins.Load() != 0 {
		return
	}
	r.ctx = nil
	r.conn = nil
	r.kind = 0
	// Preserve the scratch slices inside each state machine so subsequent
	// life cycles reuse the backing arrays.
	r.simple.Reset()
	r.extended.Reset()
	r.startup = nil
	r.prep = nil
	r.copyIn = nil
	r.copyOut = nil
	r.copyReady = nil
	r.copyReadyOnce = sync.Once{}
	r.onCopyRow = nil
	r.columns = nil
	// Clear refs in the carved rows so we don't pin old alias targets.
	for i := range r.rows {
		r.rows[i] = nil
	}
	r.rows = r.rows[:0]
	for i := range r.rowFields {
		r.rowFields[i] = nil
	}
	r.rowFields = r.rowFields[:0]
	r.rowSlab = r.rowSlab[:0]
	r.slabBytes = 0
	r.tag = ""
	r.err = nil
	r.rowCh = nil
	r.rowChClosing, r.rowChClosed, r.colsChClosed = false, false, false
	r.abortCh = nil
	r.syncMode.Store(false)
	r.colsCh = nil
	r.streamErr.Store(nil)
	r.srvErr.Store(nil)
	pgRequestPool.Put(r)
}

// appendRowFromAlias copies fields (which alias the Reader's recv buffer)
// into the pgRequest's row slab and appends a row-view into r.rows. It
// preserves the nil-vs-empty distinction for PG NULLs (nil) vs zero-length
// text (non-nil empty slice).
//
// Aliasing correctness: a row-view points into the slab and the row fields
// that were current when it was carved. When one is full, a NEW chunk is
// started and the old one is not copied: the earlier views keep pointing into
// the old array, which stays valid for as long as a row references it, and no
// view is ever carved across a chunk (a row's fields are made to fit first).
// Growing by copy left every earlier generation reachable through the views
// already handed out: with 1.25x growth that is 5 times the data held, for a
// reply of 2M rows 1.1 GB of live heap (celeris#1104). Chunked, the live heap
// is the data plus 24 bytes of field view and of row view per row, plus at most one
// row's worth of unused tail per chunk (the tail a row did not fit in is left;
// worst case about twice the data, for rows just over half a chunk).
func (r *pgRequest) appendRowFromAlias(fields [][]byte, totalBytes int) {
	// Ensure the slab has stable storage for every non-nil field. We do
	// this in one shot so later sub-slices (view[i]) can point into the
	// same backing array and stay valid.
	if totalBytes > 0 {
		if cap(r.rowSlab)-len(r.rowSlab) < totalBytes {
			// The current chunk is full: start the next, not a copy of this one.
			r.rowSlab = make([]byte, 0, chunkCap(cap(r.rowSlab), totalBytes))
		}
		r.slabBytes += totalBytes
	}
	// Ensure rowFields has stable storage for the row-view. One grow if
	// needed, then a no-realloc append for the row itself.
	if cap(r.rowFields)-len(r.rowFields) < len(fields) {
		r.rowFields = make([][]byte, 0, chunkCap(cap(r.rowFields), len(fields)))
	}
	start := len(r.rowFields)
	r.rowFields = r.rowFields[:start+len(fields)]
	view := r.rowFields[start : start+len(fields)]
	for i, f := range fields {
		if f == nil {
			view[i] = nil
			continue
		}
		if len(f) == 0 {
			view[i] = r.rowSlab[len(r.rowSlab):len(r.rowSlab)]
			continue
		}
		slabStart := len(r.rowSlab)
		r.rowSlab = append(r.rowSlab, f...)
		view[i] = r.rowSlab[slabStart : slabStart+len(f)]
	}
	r.rows = append(r.rows, view)
}

// maxChunk is the largest chunk of slab (bytes) or row fields (elements) a
// request starts without being asked for more: past it chunks stop doubling, so
// the unused tail of the last one stays small however large the reply is.
const maxChunk = 1 << 16

// chunkCap is the capacity of the next chunk after one of capacity old, for at
// least need: double, then a fixed maxChunk.
func chunkCap(old, need int) int {
	n := min(max(old, 32)*2, maxChunk)
	return max(n, need)
}

// Ctx implements async.PendingRequest.
func (r *pgRequest) Ctx() context.Context { return r.ctx }

// OnRowDesc implements protocol.SimpleQueryObserver. Called once per
// RowDescription frame on simple-query requests. Stashes the column
// list and unblocks any caller waiting on colsCh for early streamRows
// return.
func (r *pgRequest) OnRowDesc(cols []protocol.ColumnDesc) {
	r.setColumnsIfLive(cols)
	if r.rowCh != nil && r.colsCh != nil {
		r.closeColsCh()
	}
}

// OnRow implements protocol.SimpleQueryObserver and
// protocol.ExtendedQueryObserver. Called once per DataRow.
//
// Direct-mode (sync syncMode) buffers everything into rowSlab/rows;
// streaming mode forwards through rowCh. The simple and extended
// dispatch branches share this method — the only difference between
// them is whether onRowDesc fires (extended takes columns from the
// Describe step, not from a per-DataRow signal).
func (r *pgRequest) OnRow(fields [][]byte) {
	if r.rowCh != nil {
		r.sendRow(copyRow(fields))
		return
	}
	// The append runs under doneMu, and not once the request is done: a
	// failAll or failReq on another goroutine wakes the caller through doneCh
	// (its fail() took doneMu after the last append that finished, so that
	// append is ordered before the caller's read) and the caller reads r.rows
	// and r.columns at once. A frame dispatch is still parsing then must not
	// write them: it drops the row (celeris#887).
	nrows, syncMode, ok := r.appendBuffered(fields)
	if !ok {
		return
	}
	// Skip streaming promotion when colsCh is nil (Exec paths don't
	// allocate one; promoting would panic on close(nil colsCh)).
	if !syncMode && r.colsCh != nil && nrows >= streamThreshold {
		promoteToStreaming(r)
	}
}

// abandon marks r as one whose caller's context ended: appendBuffered drops the
// rows that still arrive instead of buffering them. The ctx branch of
// waitForQueryRows (event loop) and cancelDrainDirect (direct mode) set it
// before they read the cancelled statement's reply.
func (r *pgRequest) abandon() {
	r.doneMu.Lock()
	r.abandoned = true
	r.doneMu.Unlock()
}

// appendBuffered appends one DataRow to the buffered result under doneMu, with
// a deferred unlock: a panic in the append on the sync path unwinds through
// pollSync's failAll, whose fail() takes doneMu again. ok is false when the row
// was dropped (the request is done) or the direct-mode result cap failed the
// request; nrows is the buffered row count and syncMode the request's mode.
func (r *pgRequest) appendBuffered(fields [][]byte) (nrows int, syncMode, ok bool) {
	r.doneMu.Lock()
	defer r.doneMu.Unlock()
	if r.doneFlag || r.abandoned {
		return 0, false, false
	}
	// Direct-mode result-buffer cap. In direct mode, and on the sync fast
	// path, syncMode is pinned so lazy streaming never fires (the caller's
	// goroutine is the dispatcher), and the poll cannot be stopped from here:
	// it reads the rest of the reply whatever this returns. So the cap is a
	// bound on the BUFFER: a row that would take it past maxDirectResultBytes is
	// not appended, the request fails with ErrResultTooBig (the caller sees it
	// after the rows already buffered, as before) and the rest of the reply is
	// read and dropped to keep the wire aligned. Checked after the append, as it
	// was, it bounded nothing: a reply of 240 MB was buffered whole, 1.1 to
	// 1.2 GB of heap, before the error (celeris#1104).
	syncMode = r.syncMode.Load()
	// Once the cap has tripped no row is buffered, in any mode: the sync fast
	// path clears syncMode when its poll returns before the reply is done, and
	// the event loop then dispatches the rest of the reply with it false. A row
	// appended there would be promoted to streaming behind the rows already
	// buffered, with the dropped ones missing in between and the error lost.
	// Returning false also keeps promoteToStreaming from running, so the caller
	// wakes on doneCh with the buffered rows and ErrResultTooBig.
	if r.err == ErrResultTooBig {
		return 0, syncMode, false
	}
	size := 0
	for _, f := range fields {
		size += len(f)
	}
	limit := r.maxBytes
	if limit <= 0 {
		limit = maxDirectResultBytes
	}
	if syncMode && r.slabBytes+size > limit {
		r.err = ErrResultTooBig
		return 0, syncMode, false
	}
	r.appendRowFromAlias(fields, size)
	return len(r.rows), syncMode, true
}

// setColumnsIfLive stores the column list unless the request is done: failAll
// (or failReq) completed it, its caller reads r.columns now, and a late frame
// must not write it (celeris#887). The unlock is deferred like
// appendBuffered's.
func (r *pgRequest) setColumnsIfLive(cols []protocol.ColumnDesc) {
	r.doneMu.Lock()
	defer r.doneMu.Unlock()
	if !r.doneFlag {
		r.columns = cols
	}
}

// dropBufferedRows discards the rows buffered so far, unless the request is
// done (see setColumnsIfLive): a failAll that completed it woke its caller,
// who reads r.rows now. Dispatch runs it for a buffered request that is about
// to fail with errMultiResultSets, whose caller must get the error and no rows.
func (r *pgRequest) dropBufferedRows() {
	r.doneMu.Lock()
	defer r.doneMu.Unlock()
	if r.doneFlag {
		return
	}
	for i := range r.rows {
		r.rows[i] = nil
	}
	r.rows = r.rows[:0]
}

// setResultIfLive stores the extended query's command tag and, when none is set
// yet, its columns, unless the request is done (see setColumnsIfLive).
func (r *pgRequest) setResultIfLive(tag string, cols []protocol.ColumnDesc) {
	r.doneMu.Lock()
	defer r.doneMu.Unlock()
	if r.doneFlag {
		return
	}
	r.tag = tag
	if r.columns == nil {
		r.columns = cols
	}
}

// closedAbort is the abortCh of a request whose rowCh was closed before any
// OnRow had to block: already closed, so a late OnRow takes the abort at once.
var closedAbort = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// sendRow sends one row to the streaming consumer, blocking while rowCh is
// full, and drops the row once closeRowCh has run or starts to run while it
// waits. It is the only send on rowCh after promoteToStreaming's first fill.
func (r *pgRequest) sendRow(row [][]byte) {
	r.sendMu.RLock()
	if r.rowChClosed {
		r.sendMu.RUnlock()
		return
	}
	ch := r.rowCh
	select {
	case ch <- row:
		r.sendMu.RUnlock()
		return
	default:
	}
	// rowCh is full: wait for the consumer, or for closeRowCh to let go of us.
	r.chMu.Lock()
	if r.abortCh == nil {
		r.abortCh = make(chan struct{})
	}
	abort := r.abortCh
	r.chMu.Unlock()
	select {
	case ch <- row:
	case <-abort:
	}
	r.sendMu.RUnlock()
}

// closeRowCh closes the streaming channel once, whoever calls it. A sender
// blocked in sendRow is released first (abortCh), and rowCh is closed only
// when none is in flight, so a Close racing a delivery cannot make OnRow send
// on a closed channel (celeris#887). It does nothing when it has run before.
// It also marks a request that is not streaming yet, so that a promotion
// that comes after (dispatch is still running) does not publish a channel
// nothing will close.
//
// It reports whether the request had published a rowCh, which is when a caller
// parked on colsCh is owed a wake-up (closeColsCh); a request that never
// promoted wakes its caller through doneCh.
func (r *pgRequest) closeRowCh() (streaming bool) {
	r.chMu.Lock()
	if r.rowChClosing {
		streaming = r.rowCh != nil
		r.chMu.Unlock()
		return streaming
	}
	r.rowChClosing = true
	if r.abortCh == nil {
		r.abortCh = closedAbort
	} else {
		close(r.abortCh)
	}
	ch := r.rowCh
	r.chMu.Unlock()
	if ch == nil {
		return false
	}
	r.sendMu.Lock()
	r.rowChClosed = true
	close(ch)
	r.sendMu.Unlock()
	return true
}

// closeColsCh closes colsCh once, whoever calls it (OnRowDesc,
// promoteToStreaming, dispatch, failAll), and does nothing when the request
// has no colsCh. A closed colsCh means rowCh is published: waitForQueryRows
// builds a streamRows over rowCh when it wakes on colsCh, and a nil rowCh
// blocks that streamRows' Next and Close for good. Every caller closes it only
// for a request that is streaming.
func (r *pgRequest) closeColsCh() {
	r.chMu.Lock()
	if r.colsCh != nil && !r.colsChClosed {
		r.colsChClosed = true
		close(r.colsCh)
	}
	r.chMu.Unlock()
}

// prepareState drives a Parse + Describe S + Sync exchange, or, with closing
// set, a Close S + Sync exchange. Unlike ExtendedQueryState, it does not expect
// a Bind or Execute.
type prepareState struct {
	name    string
	query   string
	params  []uint32
	cols    []protocol.ColumnDesc
	err     *protocol.PGError
	closing bool
	// phase:
	//   0: expecting ParseComplete (CloseComplete when closing)
	//   1: expecting ParameterDescription
	//   2: expecting RowDescription / NoData
	//   3: expecting ReadyForQuery
	phase int
}

// handlePrepare processes a single server message for a prepare exchange.
// It returns done=true, with the server's error if there was one, on
// ReadyForQuery. A message the exchange does not expect at this point, or a
// ReadyForQuery before the reply is complete, returns (false, err): the reply
// stream no longer matches the queue and the caller fails the conn
// (failDesync). After an ErrorResponse the server skips to Sync and sends only
// the ReadyForQuery.
func (p *prepareState) handlePrepare(msgType byte, payload []byte) (bool, error) {
	switch msgType {
	case protocol.BackendNoticeResponse, protocol.BackendParameterStatus, protocol.BackendNotification:
		return false, nil
	case protocol.BackendErrorResponse:
		if p.err == nil { // a FATAL after an ERROR: the first error is the one the caller gets
			p.err = protocol.ParseErrorResponse(payload)
		}
		return false, nil
	case protocol.BackendReadyForQuery:
		if p.err != nil {
			return true, p.err
		}
		if p.phase != 3 {
			return false, fmt.Errorf("celeris-postgres: unexpected ReadyForQuery in prepare (phase=%d)", p.phase)
		}
		return true, nil
	}
	if p.err != nil {
		// After an ErrorResponse the server skips to Sync and sends nothing but
		// ReadyForQuery.
		return false, fmt.Errorf("celeris-postgres: unexpected message %q in prepare after an ErrorResponse", msgType)
	}
	switch msgType {
	case protocol.BackendParseComplete:
		if p.closing || p.phase != 0 {
			break
		}
		p.phase = 1
		return false, nil
	case protocol.BackendCloseComplete:
		if !p.closing || p.phase != 0 {
			break
		}
		p.phase = 3
		return false, nil
	case protocol.BackendParameterDesc:
		if p.phase != 1 {
			break
		}
		oids, err := protocol.ParseParameterDescription(payload)
		if err != nil {
			return false, err
		}
		p.params = oids
		p.phase = 2
		return false, nil
	case protocol.BackendRowDescription:
		if p.phase != 2 {
			break
		}
		cols, err := protocol.ParseRowDescription(payload)
		if err != nil {
			return false, err
		}
		p.cols = cols
		p.phase = 3
		return false, nil
	case protocol.BackendNoData:
		if p.phase != 2 {
			break
		}
		p.cols = nil
		p.phase = 3
		return false, nil
	}
	return false, fmt.Errorf("celeris-postgres: unexpected message %q in prepare (phase=%d)", msgType, p.phase)
}

// pgConn is a single PostgreSQL connection driven by an event loop.
type pgConn struct {
	fd int
	// fdFile keeps the *os.File returned by net.TCPConn.File() reachable for
	// the lifetime of the pgConn. Without this reference, GC can finalize
	// the file and close our dup'd fd out from under the event loop (observed
	// as sporadic EBADF / hangs under GC pressure).
	fdFile    *os.File
	loop      engine.WorkerLoop
	syncLoop  *pgSyncLoop // nil on non-Linux or no sync support
	workerID  int
	closeLoop func()
	syncBuf   []byte // read buffer for syncLoop.WriteAndPoll

	// onRecvFn / onCloseFn cache the method-value closures bound to this
	// pgConn. The hot sync path (WriteAndPoll on every Query/Exec) would
	// otherwise re-create `c.onRecv` per call — Go's compiler heap-allocates
	// the closure when it escapes into a func argument.
	onRecvFn  func([]byte)
	onCloseFn func(error)

	// Direct mode: used when the caller runs on an unlocked G (standalone
	// or Config.AsyncHandlers=true). All I/O goes through c.tcp (which is
	// backed by Go's netpoll) instead of the mini-loop — no LockOSThread'd
	// worker in the picture, so net.Conn.Read parks the G cleanly without
	// the futex storm that Gosched would cause on a locked M.
	//
	// In direct mode, loop is nil, syncLoop is nil, and every write goes
	// through writeRaw → tcp.Write; every wait drives tcp.Read → onRecv
	// on the caller goroutine.
	useDirect bool
	tcp       *net.TCPConn
	tcpFd     sockFD     // cached fd for MSG_DONTWAIT peek; 0 if unavailable
	directMu  sync.Mutex // serializes tcp.Write
	directBuf []byte     // read buffer for driveDirect
	cw        ctxWatch   // the wake of driveDirect's read on its context's end (cancel.go)

	addr   *net.TCPAddr
	opts   Options
	dsn    DSN
	pid    int32
	secret int32

	reader *protocol.Reader

	// writerMu guards writer. All message-building sites (simpleQuery /
	// simpleExec / extendedQuery / extendedExec / prepareStatement /
	// closePreparedServer / Close's Terminate / startup Handle) reuse the
	// same Writer buffer for allocation-free encoding. Because Close can
	// run concurrently with any of those from the caller goroutine, the
	// buffer must be serialized — otherwise one goroutine's Reset can land
	// between another's StartMessage/FinishMessage and corrupt the bytes.
	writerMu sync.Mutex
	writer   *protocol.Writer

	bridge *async.Bridge

	// pending mirrors bridge — we need a typed reference to the current
	// request on recv to avoid repeated type assertions on the hot path.
	pendingMu sync.Mutex
	pending   []*pgRequest

	// streaming is the request whose Rows is streaming and still being received:
	// set by promoteToStreaming before the caller is woken with the Rows, and
	// cleared at its end: by dispatchHead before the request's rowCh is closed (a
	// consumer that sees the end of its rows must meet no stale mark), by failAll
	// after it (a promotion racing it must not set the mark again; the conn is
	// marked closed by then, so no statement sees ErrRowsOpen from it), and, as a
	// backstop, by finish and fail. While it is set the conn is busy: the loop worker is delivering
	// that request's rows to a consumer that is not reading them yet, and a
	// second statement would wait for it with locks held and no way out
	// (rowsOpenErr). nil when no stream is in flight, which is every conn but one
	// serving a result larger than the streaming threshold that its consumer has
	// not taken to the end; a request the conn has received in full is not
	// streaming, even while its Rows is open.
	streaming atomic.Pointer[pgRequest]

	stmtCache *lru
	// autoCache, when true, routes cacheable SELECT-style QueryContext
	// calls through the per-conn stmtCache even when the caller did not
	// explicitly Prepare. Default-on at the [Pool.Open] / [NewConnector]
	// layer; opt out with the DSN parameter `auto_cache_statements=false`.
	// Lower-level entry points (raw [dialConn]) keep the field at its
	// zero-value for backwards compatibility with simple-query test
	// fixtures.
	autoCache bool

	createdAt  time.Time
	lastUsedAt atomic.Int64 // unix nanos
	// connectDeadline is when Options.ConnectTimeout, counted from the start of
	// the dial, runs out; the zero time if it is unset. doStartup ends at it.
	connectDeadline time.Time

	maxLifetime time.Duration
	maxIdleTime time.Duration

	closeOnce sync.Once
	closed    atomic.Bool
	// closeWG tracks background goroutines a conn may start, so Close can
	// join them and none outlives the conn. None starts one today (an evicted
	// statement is dropped on the caller's goroutine, see dropPreparedAsync);
	// it stays for the next one.
	closeWG sync.WaitGroup

	// fdReleased marks the release of fd's number. The event loop's
	// UnregisterConn does NOT close the fd — the engine.WorkerLoop
	// UnregisterConn contract: "The caller is responsible for closing the fd
	// itself" — so the driver retains fd ownership. Only Close releases the
	// number (closeFDOnce); onClose shuts the socket down and keeps it
	// (shutdownFD); onRecv's own writes skip a released number
	// (writeRawFromRecv) (celeris#859).
	// fdReleased is set with recvWriteMu and fdMu held, and read under
	// either; lock order recvWriteMu, then fdMu.
	recvWriteMu sync.Mutex
	fdMu        sync.Mutex
	fdReleased  bool

	// stmtPrefix is the per-connection part of every server-side statement
	// name this conn mints ("celst_" + 128 random bits), set once when the conn
	// is built and never changed; stmtCounter is the per-connection part after
	// it and only counts up, so a name is never minted twice by this conn (see
	// [newStmtNamePrefix]).
	stmtPrefix  string
	stmtCounter uint64

	// sessionDirty tracks whether the connection state has been modified in a
	// way that requires DISCARD ALL on return to the pool. Only set by
	// BeginTx (transactions change GUC/temp table state). PrepareContext and
	// extended queries do NOT set this flag — prepared statements are kept
	// alive across pool returns and re-prepared on miss (SQLSTATE 26000).
	sessionDirty atomic.Bool

	// txStatus is the transaction status byte of the last ReadyForQuery the
	// server sent: 'I' idle, 'T' in a transaction, 'E' in a failed
	// transaction; 0 before the first one (the startup's own ReadyForQuery
	// sets it). dispatch writes it, before it hands the message to the
	// request that the ReadyForQuery completes, so a caller that has seen its
	// statement finish reads the status of that statement. A conn whose status
	// is T or E is never handed to the next user (see [pgConn.inTransaction]).
	txStatus atomic.Uint32

	serverParamsMu sync.RWMutex
	serverParams   map[string]string

	// pre17 is set once, when the server reports a server_version older than
	// PostgreSQL 17: those servers have no interval infinity, so the codecs of a
	// result on this conn get the interval decoder that prints the maximum and
	// minimum bit patterns as the finite values they are there (see
	// pinPre17Codecs). It is read once per result, never per cell.
	pre17 atomic.Bool
}

// noteServerVersion records what the reported server_version means for the
// interval decoder. Only a version that starts with a number updates the
// reading: a report with no leading number (a pooler's own string such as
// "PgBouncer 1.24", an empty value) leaves the reading as it was, and a conn
// that has not yet had a parsable report has the PostgreSQL 17 reading. It is
// called wherever the conn stores a server_version ParameterStatus, so the flag
// and ServerParam read one value: the connection's own report. Behind PgBouncer
// that is the backend's version, which the pooler forwards at client login, not
// the pooler's; a backend that changes version mid-connection keeps the old
// reading until a new parsable ParameterStatus arrives (see
// [protocol.IntervalPre17Codec]).
func (c *pgConn) noteServerVersion(v string) {
	major := 0
	for i := 0; i < len(v) && v[i] >= '0' && v[i] <= '9'; i++ {
		major = major*10 + int(v[i]-'0')
	}
	if major == 0 {
		return
	}
	c.pre17.Store(major < 17)
}

// pinPre17Codecs swaps the interval codec of the columns of a result on a
// server older than PostgreSQL 17.
func pinPre17Codecs(codecs []*protocol.TypeCodec, cols []protocol.ColumnDesc) {
	for i := range cols {
		if cols[i].TypeOID == protocol.OIDInterval {
			codecs[i] = protocol.IntervalPre17Codec
		}
	}
}

// closeFDOnce closes c.fd exactly once, releasing its number. Only Close
// calls it, after the conn's last call on the number: once it is released,
// the next socket the process opens usually gets it, and a Write,
// WriteAndPoll or UnregisterConn on the number would act on that socket's
// registration (celeris#859). We close via c.fdFile.Close() so the *os.File
// finalizer is satisfied and cannot later run against an fd that may have
// been reused by the kernel.
//
// The number is marked released under the locks and closed after them: a
// shutdownFD or writeRawFromRecv that takes its lock later sees the mark,
// one that held it first is done with the number before the close, and
// neither ever waits on a close(2).
func (c *pgConn) closeFDOnce() {
	c.recvWriteMu.Lock()
	c.fdMu.Lock()
	released := c.fdReleased
	c.fdReleased = true
	c.fdMu.Unlock()
	c.recvWriteMu.Unlock()
	if released {
		return
	}
	if c.fdFile != nil {
		_ = c.fdFile.Close()
		return
	}
	if c.fd > 0 {
		closeRawFD(c.fd)
	}
}

// shutdownFD shuts c.fd's socket down without releasing its number, unless
// Close has released it already. onClose calls it: the server sees the
// client leave as soon as a loop drops the conn, as when onClose closed the
// fd, while the number stays the conn's until Close. onClose can fire after
// UnregisterConn has returned, and so after Close has released the number:
// on the io_uring engine and the non-Linux loop it always does, and on the
// standalone Linux loop and the epoll engine it does when their own
// teardown claimed the conn first. The check under fdMu leaves alone the
// socket that has taken the number since.
func (c *pgConn) shutdownFD() {
	c.fdMu.Lock()
	defer c.fdMu.Unlock()
	if c.fdReleased || c.fd <= 0 {
		return
	}
	shutdownRawFD(c.fd)
}

// writeRawFromRecv is writeRaw for onRecv, which writes the startup
// exchange's responses. A loop can still deliver an onRecv after
// UnregisterConn has returned, while or after Close releases the number
// (driver/internal/eventloop UnregisterConn); the write is dropped once the
// number is released (celeris#859).
func (c *pgConn) writeRawFromRecv(data []byte) error {
	c.recvWriteMu.Lock()
	defer c.recvWriteMu.Unlock()
	if c.fdReleased {
		return ErrClosed
	}
	return c.writeRaw(data)
}

// errSyncAborted is the close cause of a conn whose sync round trip ended in a
// panic or a runtime.Goexit.
var errSyncAborted = errors.New("celeris-postgres: sync round trip aborted by a panic or Goexit")

// pollSync writes payload and polls for the reply on the caller's goroutine
// (syncLoop.WriteAndPoll), and releases c.writerMu, which the caller holds on
// entry, however it ends. The poll runs onRecv on this goroutine. No user
// callback runs there on this driver's query paths (the CopyTo dest runs only
// for a COPY request), so a panic or runtime.Goexit leaving the poll is a
// driver or parser bug, not user code; it would otherwise leave writerMu
// locked, and the reader mid-frame with the request still queued, and
// Pool.ExecContext's deferred release would put that conn back in the pool for
// the next command to block on in writerMu.Lock, which has no ctx. When the poll does not return, the
// conn is failed (failAll marks it closed, so Pool.release discards it)
// after writerMu is released: Close takes writerMu, failAll does not.
func (c *pgConn) pollSync(payload []byte) (ok bool, err error) {
	returned := false
	defer func() {
		c.writerMu.Unlock()
		if !returned {
			c.failAll(errSyncAborted)
		}
	}()
	ok, err = c.syncLoop.WriteAndPoll(c.fd, payload, c.syncBuf, c.onRecvFn)
	returned = true
	return ok, err
}

// buildMessage serializes writer access. fn runs under writerMu and may use
// c.writer freely; the returned bytes are a freshly-owned copy that fn can
// safely hand off to the event loop after the lock is released.
func (c *pgConn) buildMessage(fn func(*protocol.Writer) []byte) []byte {
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	return fn(c.writer)
}

// writeRaw sends data to the server using whichever transport the conn was
// opened with. Direct-mode conns bypass the event loop entirely: they dial
// a *net.TCPConn whose Read/Write go through Go's netpoll. Loop-mode conns
// hand the bytes to the mini-loop (or the engine's loop for WithEngine,
// non-async mode).
func (c *pgConn) writeRaw(data []byte) error {
	// A write that fails ends the connection's use: the statement it belongs to
	// is cut off, so its error is the connection-loss error (lostError: matches
	// ErrClosed and io.ErrUnexpectedEOF and keeps the write error in its chain,
	// errors.Is on the errno or on ErrUnknownFD still holds), not the bare errno
	// or "file descriptor not registered" that a close landing while the frames
	// are written produces.
	if err := c.writeRawPlain(data); err != nil {
		if errors.Is(err, engine.ErrQueueFull) {
			// The write backlog is over its cap: nothing was sent and the
			// connection is alive, so this is not a lost connection.
			return err
		}
		return lostError(err)
	}
	return nil
}

// writeRawPlain is writeRaw with the transport's own error: Close uses it,
// whose write of Terminate on a conn the loop tore down is not a failure.
func (c *pgConn) writeRawPlain(data []byte) error {
	if c.useDirect {
		c.directMu.Lock()
		_, err := c.tcp.Write(data)
		c.directMu.Unlock()
		if err != nil && !c.closed.Load() {
			// A failed write leaves the conn unusable: the peer reset it (every
			// later write fails too, "broken pipe"), or a partial message left
			// the stream misaligned. Fail it as the read path does, so the pool
			// discards it instead of handing the same dead socket to the next
			// call. A Close in progress has marked c.closed and ends the socket
			// itself.
			c.failAll(err)
			_ = c.closeDirect()
		}
		return err
	}
	return c.loop.Write(c.fd, data)
}

// driveDirect is the direct-mode equivalent of mini-loop's WriteAndPoll
// read phase: it spins in a tight tcp.Read → c.onRecv loop on the caller
// goroutine until the request completes (req.doneAtom != 0) or the ctx
// is cancelled. The caller must have already issued writeRaw for the
// request's payload before invoking driveDirect.
//
// Concurrency: in direct mode the pool pins a conn to exactly one
// caller goroutine at a time, so we're the sole reader on c.tcp. That
// also means c.reader / c.onRecv state mutations are single-threaded
// (no event-loop goroutine reads here), matching loop mode's invariant
// that onRecv always runs on exactly one goroutine per conn.
func (c *pgConn) driveDirect(ctx context.Context, req *pgRequest) error {
	if c.directBuf == nil {
		c.directBuf = make([]byte, 16<<10)
	}
	// A direct conn waits in a socket read that does not look at the context, so
	// the end of the context is made to wake it. A statement that gets its reply
	// quickly pays nothing for that; one that waits longer than ctxWatchBound is
	// watched (cancel.go, armCtxWatch):
	//   - context.Background() itself: the socket carries no deadline. Every other
	//     context that can never end (context.TODO(), a value context over
	//     Background, WithoutCancel) takes the rolling deadline below and, once the
	//     statement is past the bound, gets one wake that watchPastBound then clears;
	//   - a context with a deadline inside the bound: the socket's read deadline is
	//     the context's deadline for this statement, exactly (prepareRead);
	//   - any other context: the socket carries a rolling read deadline, refreshed
	//     only when less than half the bound is left (prepareRead). A read that
	//     times out on it with the context still alive has waited past the bound:
	//     watchPastBound puts the context's own deadline on the socket (a stdlib
	//     timer context closes Done at its deadline, so it needs none) and arms a
	//     context.AfterFunc that sets a read deadline of "now" when the context
	//     ends, which covers a cancel with or without a deadline. From then on the
	//     statement is watched as it was before the bound existed.
	// A read woken by the context's end takes the cancel path below
	// (cancelDrainDirect). Either way, endCtxWatch, deferred here, waits for a
	// callback that has started and clears a deadline the statement set, so
	// nothing of this statement's context reaches the next statement on the conn;
	// the rolling deadline is left on the socket for the next statement. A timeout
	// is recognised by the clock against the context's deadline, not by ctx.Err(),
	// which a timer context may not have set yet. The startup is bounded by
	// startupBound and is left alone.
	// Where there is no tcpFd peek (Windows, or a conn whose tcpFd is 0) rolling() is false: no
	// rolling deadline is put on the socket, and prepareRead does at once what
	// watchPastBound does after the bound (#1673); the loop below is the same
	// (rollOn stays false).
	dl, hasDL := ctx.Deadline()
	if req.kind != reqStartup {
		c.prepareRead(ctx, dl, hasDL)
		defer c.endCtxWatch()
	} else {
		hasDL = false
	}
	for {
		if req.doneAtom.Load() != 0 {
			select {
			case <-req.doneCh:
			default:
			}
			return req.err
		}
		if err := ctx.Err(); err != nil {
			return c.cancelDrainDirect(req, err)
		}
		if c.tcpFd > 0 {
			if n, _, perr := syscall.Recvfrom(c.tcpFd, c.directBuf, msgDontWait); n > 0 {
				c.onRecv(c.directBuf[:n])
				continue
			} else if perr != nil && perr != syscall.EAGAIN && perr != syscall.EWOULDBLOCK {
				c.failAll(perr)
				_ = c.closeDirect()
				return connLost(req, perr)
			}
		}
		n, err := c.tcp.Read(c.directBuf)
		if n > 0 {
			c.onRecv(c.directBuf[:n])
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				if ctx.Err() != nil || (hasDL && !time.Now().Before(dl)) {
					// The end of the context, by its deadline or by the wake of its
					// cancel (nothing else sets a read deadline on this conn while
					// a statement runs; the clock test is the check for a context
					// whose Err is not set yet, and ctx.Err() covers a wall-clock
					// step backwards under a deadline without a monotonic reading):
					// the statement is cancelled and the caller gets the context's
					// error.
					cerr := ctx.Err()
					if cerr == nil {
						cerr = context.DeadlineExceeded
					}
					return c.cancelDrainDirect(req, cerr)
				}
				if c.cw.rollOn {
					// The read timed out on the rolling deadline with the context
					// alive: the statement has waited past the bound.
					c.watchPastBound(ctx, dl, hasDL)
					continue
				}
			}
			c.failAll(err)
			_ = c.closeDirect()
			return connLost(req, err)
		}
	}
}

// cancelDrainDirect is driveDirect's reaction to a context that ended while the
// statement ran: the cancel exchange (#1373), then a bounded wait for the
// cancelled statement's Error + ReadyForQuery so the wire stays aligned, and err
// (the context's error) to the caller. A conn whose cancel exchange did not
// finish, or whose drain ended without the reply, is failed: it is discarded.
func (c *pgConn) cancelDrainDirect(req *pgRequest, err error) error {
	// Before the drain sets its own read deadline: a context watcher that has
	// started (or is about to) would otherwise replace it with "now" in the
	// middle of the drain and fail a healthy conn. After this nothing of the
	// context touches the socket.
	c.settleCtxWatch()
	// The caller gets the context's error whatever the reply holds. The rows
	// that still arrive (the server may not act on the cancel at once, or at
	// all when the statement already ended) are read to keep the wire aligned
	// and dropped, not buffered (celeris#1466).
	req.abandon()
	// Returns once the cancel exchange finished; a conn whose exchange did not
	// is failed (discarded), nothing to drain.
	if !c.cancelRunning() {
		return err
	}
	// Bounded wait for the server's Error + RFQ response so we leave the wire
	// aligned. If the server doesn't drain within cancelDrainTimeout we fail the
	// conn to prevent a stuck reader.
	c.setReadDeadline(time.Now().Add(cancelDrainTimeout))
	for req.doneAtom.Load() == 0 {
		n, rerr := c.tcp.Read(c.directBuf)
		if n > 0 {
			c.onRecv(c.directBuf[:n])
		}
		if rerr != nil {
			break
		}
	}
	if req.doneAtom.Load() == 0 {
		// The drain ended without the reply (deadline or EOF): the request is
		// still pending, and a conn put back into the pool would hand the late
		// reply to the next statement. Fail it, as wait and
		// awaitDirectWithCancel do.
		c.failAll(errors.New("celeris-postgres: cancel timeout draining direct-mode req"))
		_ = c.closeDirect()
		return err
	}
	c.setReadDeadline(time.Time{})
	return err
}

// closeDirect tears down the direct-mode tcp connection exactly once.
func (c *pgConn) closeDirect() error {
	if c.tcp == nil {
		return nil
	}
	return c.tcp.Close()
}

// startDirectReader spawns a goroutine that pumps tcp.Read → onRecv for
// operations that need async server message delivery (COPY FROM/TO,
// potentially LISTEN). Direct-mode conns have no event-loop goroutine
// driving onRecv, so these flows would otherwise block on copyReady /
// doneCh forever. The returned stop func halts the reader and restores
// the connection's read deadline; callers must defer it.
//
// The reader uses a short read deadline (50ms) to periodically check
// the stop signal — this avoids needing a separate wakeup path while
// keeping worst-case shutdown latency bounded.
//
// Where rolling() is false (Windows, #1673; a conn with no tcpFd) the reader sets no read
// deadline at all: a read that timed out on a deadline set in the instants before
// the reply and the reset arrived can leave the reset undelivered by the Go net
// poller, and a loop that re-arms 50 ms for ever would then time out for ever, a
// COPY that waits for its end without one. It blocks in a plain read instead, which
// the reset ends. Nothing needs the deadline: the context is watched by the caller's
// own select (copyFrom, awaitDirectWithCancel), which fails the conn or runs the
// cancel exchange on its own, and the returned stop func sets the deadline to now
// to end the read.
func (c *pgConn) startDirectReader() func() {
	// The reader sets its own deadlines on the socket: the rolling one ends here.
	c.setReadDeadline(time.Time{})
	rolling := c.rolling()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 16<<10)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if rolling {
				setCtxReadDeadline(c.tcp, time.Now().Add(50*time.Millisecond))
			}
			n, err := c.tcp.Read(buf)
			if n > 0 {
				c.onRecv(buf[:n])
			}
			if err != nil {
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					// With the 50 ms loop: the period ended. Without it: the stop
					// func's deadline, which the check of stop above ends.
					continue
				}
				c.failAll(err)
				return
			}
		}
	}()
	return func() {
		close(stop)
		// Unstick any pending tcp.Read by setting the deadline to now,
		// then wait for the goroutine to observe stop and exit.
		c.setReadDeadline(time.Now())
		<-done
		c.setReadDeadline(time.Time{})
	}
}

func resolveAddr(host, port string) (*net.TCPAddr, error) {
	return net.ResolveTCPAddr("tcp", net.JoinHostPort(host, port))
}

// dialDirectConn opens a pgConn that bypasses the event loop entirely.
// All I/O goes through c.tcp (Go netpoll) on the caller goroutine; there
// is no worker M holding the conn, no LockOSThread involved, and no
// syncLoop. Used when the engine is absent (standalone) or when the
// engine dispatches HTTP handlers asynchronously (handler runs on an
// unlocked G, so net.Conn.Read parks cleanly without a futex storm).
func dialDirectConn(ctx context.Context, dsn DSN) (*pgConn, error) {
	if err := dsn.CheckSSL(); err != nil {
		return nil, err
	}
	addr, err := resolveAddr(dsn.Host, dsn.Port)
	if err != nil {
		return nil, err
	}
	dialer, dialStart := beginDial(dsn.Options)
	raw, err := dialer.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return nil, err
	}
	tcp, ok := raw.(*net.TCPConn)
	if !ok {
		_ = raw.Close()
		return nil, fmt.Errorf("celeris-postgres: expected *net.TCPConn, got %T", raw)
	}
	_ = tcp.SetNoDelay(true)

	// Cache the raw fd for MSG_DONTWAIT peek. Best-effort: if
	// SyscallConn fails we just fall through to plain tcp.Read.
	var rawFd sockFD
	if sc, scErr := tcp.SyscallConn(); scErr == nil {
		_ = sc.Control(func(fd uintptr) { rawFd = peekFD(fd) })
	}

	c := &pgConn{
		useDirect:    true,
		tcp:          tcp,
		tcpFd:        rawFd,
		addr:         addr,
		opts:         dsn.Options,
		dsn:          dsn,
		reader:       protocol.NewReader(),
		writer:       protocol.NewWriter(),
		bridge:       async.NewBridge(),
		stmtCache:    newLRU(dsn.Options.StatementCacheSize),
		stmtPrefix:   newStmtNamePrefix(),
		autoCache:    dsn.Options.AutoCacheStatements && dsn.Options.StatementCacheSize > 0,
		pending:      make([]*pgRequest, 0, 8),
		createdAt:    time.Now(),
		serverParams: map[string]string{},

		connectDeadline: connectDeadline(dialStart, dsn.Options),
	}
	c.lastUsedAt.Store(time.Now().UnixNano())

	if err := c.doStartup(ctx); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// testHookAfterDialStart, when set, runs right after the clock of ConnectTimeout
// started and before the TCP connect: a test makes the connect slow with it (a
// loopback connect takes no measurable time).
var testHookAfterDialStart atomic.Pointer[func()]

// beginDial starts the clock of o.ConnectTimeout, which counts the dial and the
// startup together, and returns the dialer for the TCP connect and the time the
// clock started. Every dial path calls it first, before the connect.
func beginDial(o Options) (net.Dialer, time.Time) {
	start := time.Now()
	if h := testHookAfterDialStart.Load(); h != nil {
		(*h)()
	}
	d, _ := o.effectiveConnectTimeout()
	return net.Dialer{Timeout: d}, start
}

// connectDeadline is when o.ConnectTimeout, counted from dialStart, runs out: the
// time the dial plus the startup have. The zero time if there is no timeout.
func connectDeadline(dialStart time.Time, o Options) time.Time {
	d, _ := o.effectiveConnectTimeout()
	if d <= 0 {
		return time.Time{}
	}
	return dialStart.Add(d)
}

// startupBound ends a startup that must not go on: the caller's context ended, or
// ConnectTimeout (counted from the start of the dial) ran out. The startup waits
// for the server, in a place that does not look at a context (a read on the
// socket in direct mode, the request's done channel on a loop), so the bound
// fails the request and, in direct mode, wakes the read.
type startupBound struct {
	c       *pgConn
	mu      sync.Mutex
	err     error // why the startup was ended; nil if it was not
	done    bool  // the startup is over: abort does nothing from here on
	stopCtx func() bool
	timer   *time.Timer
}

// abort ends the startup with err. It does nothing once finish has run, or if an
// earlier abort did.
func (b *startupBound) abort(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done || b.err != nil {
		return
	}
	b.err = err
	b.c.failAll(err)
	if b.c.useDirect && b.c.tcp != nil {
		// Wakes the blocked read of driveDirect (or a blocked write), which
		// then sees the request failed.
		_ = b.c.tcp.SetDeadline(time.Now())
	}
}

// finish disarms the bound and returns the error the startup was ended with, nil
// if it was not. An abort that is running is waited for, so a startup that
// completed at the instant the bound fired is reported as ended: the abort has
// failed the conn and (in direct mode) set a read deadline on its socket.
func (b *startupBound) finish() error {
	b.stopCtx()
	if b.timer != nil {
		b.timer.Stop()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done = true
	return b.err
}

// doStartup performs the full startup handshake synchronously: the optional
// authentication exchange, ParameterStatus and BackendKeyData, up to
// ReadyForQuery. The event loop delivers bytes to onRecv, which drives the
// StartupState machine via a dedicated pgRequest of kind reqStartup.
//
// The startup ends when the caller's context ends or when ConnectTimeout, counted
// from the start of the dial, runs out (celeris#1212), whichever comes first. The
// bound (startupBound) does it: wait's own handling of a cancelled context cannot,
// as it sends a CancelRequest, which needs the BackendKeyData the startup has not
// got yet, and then waits up to 30 s for a reply that is not coming (and direct
// mode does not look at the context while it is blocked in a read).
func (c *pgConn) doStartup(ctx context.Context) error {
	st := &protocol.StartupState{
		User:     c.dsn.User,
		Password: c.dsn.Password,
		Database: c.dsn.Database,
		Params:   c.dsn.Params,
	}
	initial := c.buildMessage(func(w *protocol.Writer) []byte { return st.Start(w) })
	req := &pgRequest{
		ctx:     ctx,
		kind:    reqStartup,
		startup: st,
		doneCh:  make(chan struct{}),
	}
	c.enqueue(req)
	// The bound is armed before the first message is written, so it covers the
	// write too (in direct mode a write to a peer that does not read can block).
	b := &startupBound{c: c}
	b.stopCtx = context.AfterFunc(ctx, func() { b.abort(ctx.Err()) })
	if !c.connectDeadline.IsZero() {
		d := time.Until(c.connectDeadline)
		budget, isDefault := c.dsn.Options.effectiveConnectTimeout()
		msg := fmt.Sprintf("connect_timeout %v", budget)
		if isDefault {
			msg = fmt.Sprintf("default connect_timeout %v; set connect_timeout=0 for none", budget)
		}
		b.timer = time.AfterFunc(d, func() {
			b.abort(fmt.Errorf("celeris-postgres: startup timed out (%s): %w", msg, context.DeadlineExceeded))
		})
	}
	if err := c.writeRaw(initial); err != nil {
		c.failReq(req, err)
		if aerr := b.finish(); aerr != nil {
			return aerr
		}
		return err
	}
	werr := c.wait(ctx, req)
	if aerr := b.finish(); aerr != nil {
		return aerr
	}
	if werr != nil {
		return werr
	}
	c.pid = st.PID
	c.secret = st.Secret
	// dispatch stores every ParameterStatus the server sends, the startup's own
	// included (it consumes them before the startup state sees them), so the
	// conn's map already holds the startup values: keep them. The startup state's
	// copy only fills what dispatch did not see. Replacing the map, as v1.5.11
	// did, dropped every value ParameterStatus had stored (ServerParam returned "").
	c.serverParamsMu.Lock()
	if c.serverParams == nil {
		c.serverParams = map[string]string{}
	}
	for k, v := range st.ServerParams {
		if _, ok := c.serverParams[k]; !ok {
			c.serverParams[k] = v
			if k == "server_version" {
				c.noteServerVersion(v)
			}
		}
	}
	c.serverParamsMu.Unlock()
	return nil
}

// enqueue appends req to both the typed pending slice and the bridge.
//
// Both pending queues amortize allocations by retaining capacity across
// Pop'd entries — steady-state depth is O(1) for serialized users
// (database/sql acquires a conn, runs a query, returns the conn), so the
// append path only allocates when a bursty caller drives queue depth past
// the current cap.
func (c *pgConn) enqueue(req *pgRequest) {
	req.conn = c
	req.maxBytes = c.opts.maxResultBytes
	c.pendingMu.Lock()
	c.pending = append(c.pending, req)
	c.pendingMu.Unlock()
	c.bridge.Enqueue(req)
}

// rowsOpenErr is the busy check: ErrRowsOpen when a streaming Rows is open on
// the conn, nil otherwise. Every call that starts a request on the conn makes it
// first, before it takes any lock or builds anything (see ErrRowsOpen). It is one
// atomic load.
func (c *pgConn) rowsOpenErr() error {
	if c.streaming.Load() != nil {
		return ErrRowsOpen
	}
	return nil
}

// streamEnded clears the busy mark of req, a request that has stopped
// streaming: its last row has been sent, or it failed, so nothing is waiting on
// its consumer any more. A no-op for a request that never streamed.
// dispatchHead and failAll call it before they close the rows channel, so that a
// consumer that sees the end of its rows meets no stale mark.
func (c *pgConn) streamEnded(req *pgRequest) {
	c.streaming.CompareAndSwap(req, nil)
}

// endStream is the backstop of streamEnded: finish and fail clear the mark too,
// so that no way of ending a request, a terminal branch added to dispatchHead
// later included, can leave a conn busy for good. One atomic load when the
// request is not the streaming one, which is nearly always.
func (r *pgRequest) endStream() {
	if c := r.conn; c != nil && c.streaming.Load() == r {
		c.streaming.CompareAndSwap(r, nil)
	}
}

// popHead removes the front-of-queue request.
//
// To keep the pending slice's backing capacity stable across the
// enqueue+pop lifecycle typical of serialized query use, we shift
// remaining entries down instead of re-slicing with [1:] (which sheds
// capacity one element at a time and forces the next Enqueue to realloc).
//
//nolint:unparam // callers sometimes ignore the return; kept symmetric
func (c *pgConn) popHead() *pgRequest {
	c.pendingMu.Lock()
	n := len(c.pending)
	if n == 0 {
		c.pendingMu.Unlock()
		return nil
	}
	r := c.pending[0]
	if n == 1 {
		c.pending[0] = nil
		c.pending = c.pending[:0]
	} else {
		copy(c.pending, c.pending[1:])
		c.pending[n-1] = nil
		c.pending = c.pending[:n-1]
	}
	c.pendingMu.Unlock()
	_ = c.bridge.Pop()
	return r
}

// failReq drops req from the queue and surfaces err to its waiting goroutine.
//
// IMPORTANT: failReq MUST only be called when no response bytes for req can
// possibly have reached the server — i.e. immediately after an enqueue+Write
// where Write returned an error (the bytes never left the buffer). Calling
// failReq after the server may have begun replying desynchronizes the
// PG wire: the reply would pop whatever request now sits at the head of the
// queue. If req is not the tail of pending, we panic — that state is
// unreachable under the intended contract and indicates a programming bug.
func (c *pgConn) failReq(req *pgRequest, err error) {
	c.pendingMu.Lock()
	idx := -1
	for i, r := range c.pending {
		if r == req {
			idx = i
			break
		}
	}
	if idx < 0 {
		c.pendingMu.Unlock()
		// Already removed (e.g. concurrent onClose drained the queue). Fall
		// through: fail() is idempotent and first-err-wins, so we cannot
		// stomp the err already set by failAll racing on another goroutine.
		req.fail(err)
		return
	}
	if idx != len(c.pending)-1 {
		c.pendingMu.Unlock()
		panic("celeris-postgres: failReq called for a non-tail request; PG responses are FIFO and would desync")
	}
	c.pending = c.pending[:idx]
	c.pendingMu.Unlock()
	// Keep the bridge in lock-step with pending; otherwise the bridge retains
	// a phantom tail entry that will steal a future reply.
	_ = c.bridge.PopTail()
	req.fail(err)
}

// wait blocks until req.doneCh closes or ctx is canceled. On cancel, we fire
// a side-channel CancelRequest and continue waiting for the server's response
// (which will be an Error + RFQ) — this avoids racing the event loop.
//
// Performance: we spin-check req.doneAtom (an atomic flag set by finish/fail
// immediately before signaling doneCh) for a brief window before parking on
// the channel. The spin avoids the futex park/wake round trip when the PG
// response arrives within the window (the common case for local queries).
// The atomic check is ~1ns per iteration; 128 iterations is ~0.1µs, which
// costs nothing but catches the already-done case.
func (c *pgConn) wait(ctx context.Context, req *pgRequest) error {
	if c.useDirect {
		return c.driveDirect(ctx, req)
	}
	// Phase 1: tight spin — atomic check only, ~1ns per iteration. Catches
	// the already-done case (response arrived during the sync poll or write).
	for range 64 {
		if req.doneAtom.Load() != 0 {
			select {
			case <-req.doneCh:
			default:
			}
			return req.err
		}
	}
	// Phase 2: yield-assisted spin — Gosched lets the event-loop worker
	// goroutine run and deliver the response. Catches localhost PG replies
	// that arrive within ~50-100µs without the ~2-5µs futex park/wake.
	for range 64 {
		runtime.Gosched()
		if req.doneAtom.Load() != 0 {
			select {
			case <-req.doneCh:
			default:
			}
			return req.err
		}
	}
	// Fall through to blocking select.
	select {
	case <-req.doneCh:
		return req.err
	case <-ctx.Done():
		if !c.cancelRunning() {
			return ctx.Err()
		}
		// Wait for the server to drain the query response (Error + RFQ),
		// but bound the wait so a network partition cannot block forever.
		cancelTimer := time.NewTimer(30 * time.Second)
		select {
		case <-req.doneCh:
			cancelTimer.Stop()
			if req.err != nil {
				return req.err
			}
			return ctx.Err()
		case <-cancelTimer.C:
			c.failAll(errors.New("celeris-postgres: cancel timeout"))
			return ctx.Err()
		}
	}
}

// onRecv is the event-loop callback. data aliases the worker's receive buffer
// and is valid only for the duration of this call.
func (c *pgConn) onRecv(data []byte) {
	c.reader.Feed(data)
	for {
		msgType, payload, err := c.reader.Next()
		if errors.Is(err, protocol.ErrIncomplete) {
			break
		}
		if err != nil {
			c.failAll(err)
			return
		}
		if err := c.dispatch(msgType, payload); err != nil {
			c.failAll(err)
			return
		}
	}
	c.reader.Compact()
}

// inTransaction reports whether the server's last ReadyForQuery said the session
// is in a transaction (status 'T') or in a failed one ('E'). Such a conn is
// released by closing it: a transaction left open would be the next user's,
// with its uncommitted rows and locks, or its failed state (SQLSTATE 25P02). A
// conn that has not seen a ReadyForQuery (status 0, which a conn that finished
// its startup does not have) is not in a transaction. It is a load and two
// comparisons, with no round trip.
func (c *pgConn) inTransaction() bool {
	s := c.txStatus.Load()
	return s == 'T' || s == 'E'
}

// lastTxDiscardLog is the time (Unix nanoseconds) of the last warning that a
// database/sql connection was discarded inside a transaction; zero before the
// first.
var lastTxDiscardLog atomic.Int64

// txDiscardedMsg is the Warn message of warnTxDiscarded. It covers both ways a
// connection comes back inside a transaction: a statement that left one open,
// and a one-shot transaction that failed (a duplicate key).
const txDiscardedMsg = "celeris-postgres: a connection returned to the database/sql pool inside a transaction " +
	"(open or failed) was discarded and the transaction rolled back; session state cannot be shared between calls; " +
	"use BeginTx for transactions"

// warnTxDiscarded logs, at Warn on slog's default logger, that database/sql
// returned a connection inside a transaction, open or failed (the statement
// left one open, or failed inside one), and that it was discarded.
// database/sql gives the driver no error to return there (a db.Exec("BEGIN") on
// a pooled connection cannot be told from the same statement on a dedicated
// *sql.Conn), so this is the only trace. It logs the first time and then at
// most once a minute.
func warnTxDiscarded() {
	now := time.Now().UnixNano()
	last := lastTxDiscardLog.Load()
	if last != 0 && now-last < int64(time.Minute) {
		return
	}
	if !lastTxDiscardLog.CompareAndSwap(last, now) {
		return
	}
	slog.Default().Warn(txDiscardedMsg, "path", "database/sql")
}

// dispatch feeds one message into the state machine of the current head
// request.
func (c *pgConn) dispatch(msgType byte, payload []byte) error {
	// Connection-level async messages are consumed without touching the
	// head request.
	switch msgType {
	case protocol.BackendParameterStatus:
		pos := 0
		k, err := protocol.ReadCString(payload, &pos)
		if err == nil {
			v, _ := protocol.ReadCString(payload, &pos)
			c.serverParamsMu.Lock()
			if c.serverParams == nil {
				c.serverParams = map[string]string{}
			}
			c.serverParams[k] = v
			c.serverParamsMu.Unlock()
			if k == "server_version" {
				c.noteServerVersion(v)
			}
		}
		return nil
	case protocol.BackendNoticeResponse, protocol.BackendNotification:
		return nil
	case protocol.BackendReadyForQuery:
		// Before dispatchHead, which completes the request and wakes its
		// caller: a caller that returns the conn right after must read this
		// status, not the previous one.
		if len(payload) > 0 {
			c.txStatus.Store(uint32(payload[0]))
		}
	}

	head := c.pinHead()
	if head == nil {
		return fmt.Errorf("celeris-postgres: unexpected server message %q with empty queue", msgType)
	}
	// The last act on head is the unpin, as in failAll; deferred so a panic in
	// dispatchHead (a CopyTo dest callback) does not keep the pin for good.
	defer head.failPins.Add(-1)
	if msgType == protocol.BackendErrorResponse {
		// Kept for failAll: a connection that closes before the ReadyForQuery
		// that would deliver this error must still return it (see srvErr).
		head.srvErr.Store(protocol.ParseErrorResponse(payload))
	}
	return c.dispatchHead(head, msgType, payload)
}

// pinHead returns the head of the pending queue with a failPins pin taken
// under pendingMu (a failAll sweeps the queue under the same lock), or nil when
// the queue is empty. The pin is the caller's to drop after its last touch of
// the request: a failAll on another goroutine (the cancel timeout, Close, the
// COPY and direct-drain timeouts) fails the head and wakes its caller, who
// releases it, and releasePgRequest drops a pinned request instead of pooling
// it. Unpinned, the pool could hand the head to the next query while dispatch
// still closes its channels and finishes it, a silent wrong result for that
// query (celeris#887).
func (c *pgConn) pinHead() *pgRequest {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if len(c.pending) == 0 {
		return nil
	}
	head := c.pending[0]
	head.failPins.Add(1)
	return head
}

// dispatchHead feeds one message into head, the request dispatch pinned.
func (c *pgConn) dispatchHead(head *pgRequest, msgType byte, payload []byte) error {
	switch head.kind {
	case reqStartup:
		var resp []byte
		var done bool
		var err error
		c.writerMu.Lock()
		resp, done, err = head.startup.Handle(msgType, payload, c.writer)
		c.writerMu.Unlock()
		// Accumulate error under doneMu so a concurrent failAll (from
		// onClose on another goroutine) cannot race on head.err.
		if err != nil {
			head.doneMu.Lock()
			head.err = err
			head.doneMu.Unlock()
		}
		if resp != nil {
			if werr := c.writeRawFromRecv(resp); werr != nil {
				head.doneMu.Lock()
				if head.err == nil {
					head.err = werr
				}
				head.doneMu.Unlock()
			}
		}
		if done || err != nil {
			c.popHead()
			head.finish()
		}
	case reqSimple:
		// pgRequest implements protocol.SimpleQueryObserver via OnRowDesc /
		// OnRow methods — passing head directly avoids the per-dispatch
		// closure-pair allocation the previous inline funcs paid (-2
		// allocs/op on the hot path; see PR description for full delta).
		done, err := head.simple.Handle(msgType, payload, head)
		if err != nil && !done {
			// The reply stopped matching the queue: the conn is dead.
			return c.failDesync(head, msgType, err)
		}
		if done && err == nil && head.simple.MultiSet {
			// More than one statement returned rows. The whole reply has been
			// read, up to this ReadyForQuery, so the conn is clean for the next
			// query. A server error from one of the statements, if there was
			// one, is err already and is reported as it always was.
			err = errMultiResultSets
			if head.rowCh == nil {
				// Buffered: the caller gets the error and no rows, not the first
				// set as if it were the answer.
				head.dropBufferedRows()
			}
		}
		if err != nil {
			if head.rowCh != nil {
				c.streamEnded(head)
				head.streamErr.Store(&err)
				head.closeRowCh()
				head.closeColsCh()
			}
			c.popHead()
			head.fail(err)
			return nil
		}
		if done {
			if head.rowCh != nil {
				// Cleared before the consumer can see the end of its rows: one that
				// goes on without Close must not meet a stale busy mark.
				c.streamEnded(head)
				head.closeRowCh()
			}
			c.popHead()
			head.finish()
		}
	case reqExtended:
		// pgRequest implements protocol.ExtendedQueryObserver via the
		// shared OnRow method — same allocation-free dispatch as the
		// simple-query branch.
		done, err := head.extended.Handle(msgType, payload, head)
		if err != nil && !done {
			head.setResultIfLive("", head.extended.Columns)
			return c.failDesync(head, msgType, err)
		}
		if err != nil {
			// A server error after some rows: those rows are returned with
			// the error, and they need the column description of the
			// Describe response (it is on extended.Columns until the done
			// branch copies it), or an unnamed statement's cells reach
			// Scan with no OID: raw wire bytes into a string.
			head.setResultIfLive("", head.extended.Columns)
			if head.rowCh != nil {
				c.streamEnded(head)
				head.streamErr.Store(&err)
				head.closeRowCh()
				head.closeColsCh()
			}
			c.popHead()
			head.fail(err)
			return nil
		}
		if done {
			head.setResultIfLive(head.extended.Tag, head.extended.Columns)
			if head.rowCh != nil {
				c.streamEnded(head)
				head.closeColsCh()
				head.closeRowCh()
			}
			c.popHead()
			head.finish()
		} else if head.columns == nil && len(head.extended.Columns) > 0 {
			// For extended queries, RowDescription comes from the Describe
			// response (before DataRow). Publish it to the request now, not
			// only when the statement ends: a statement that is not cached (an
			// INSERT/UPDATE/DELETE ... RETURNING with arguments; any query with
			// auto_cache_statements=false) describes its portal here, and a
			// request that failAll or driveDirect completes after its DataRows
			// otherwise has rows and no columns, which the caller reads as raw
			// binary cells with no error. A cached statement presets
			// req.columns, so this does not run for it. (len, not nil: a pooled
			// request's Columns is an empty, non-nil slice until the
			// RowDescription is parsed.)
			head.setColumnsIfLive(head.extended.Columns)
			if head.rowCh != nil && head.colsCh != nil {
				// Signal colsCh so the caller can return streamRows early.
				head.closeColsCh()
			}
		}
	case reqPrepare:
		done, err := head.prep.handlePrepare(msgType, payload)
		if err != nil && !done {
			return c.failDesync(head, msgType, err)
		}
		if err != nil {
			head.doneMu.Lock()
			head.err = err
			head.doneMu.Unlock()
		}
		if done {
			c.popHead()
			head.finish()
		}
	case reqCopyIn:
		done, err := head.copyIn.Handle(msgType, payload)
		if err != nil && !done {
			return c.failDesync(head, msgType, err)
		}
		if err != nil {
			c.popHead()
			head.fail(err)
			return nil
		}
		// Signal the driver goroutine as soon as the server is ready to
		// accept CopyData.
		if head.copyIn.Ready() {
			head.copyReadyOnce.Do(func() { close(head.copyReady) })
		}
		if done {
			head.doneMu.Lock()
			if head.copyIn.Err != nil && head.err == nil {
				head.err = head.copyIn.Err
			}
			head.doneMu.Unlock()
			if head.tag == "" {
				head.tag = head.copyIn.Tag
			}
			c.popHead()
			// Ensure a blocked driver goroutine waiting on copyReady is
			// unblocked if the server short-circuits without CopyInResponse
			// (e.g. ErrorResponse before CopyInResponse).
			head.copyReadyOnce.Do(func() { close(head.copyReady) })
			head.finish()
		}
	case reqCopyOut:
		done, err := head.copyOut.Handle(msgType, payload, func(row []byte) {
			if head.onCopyRow == nil {
				return
			}
			// Copy out of the Reader's buffer before handing to the user
			// callback — the slice aliases the worker's recv buffer.
			cp := make([]byte, len(row))
			copy(cp, row)
			if cbErr := head.onCopyRow(cp); cbErr != nil {
				head.doneMu.Lock()
				if head.err == nil {
					head.err = cbErr
				}
				head.doneMu.Unlock()
			}
		})
		if err != nil && !done {
			return c.failDesync(head, msgType, err)
		}
		if err != nil {
			c.popHead()
			head.fail(err)
			return nil
		}
		if done {
			head.doneMu.Lock()
			if head.copyOut.Err != nil && head.err == nil {
				head.err = head.copyOut.Err
			}
			head.doneMu.Unlock()
			if head.tag == "" {
				head.tag = head.copyOut.Tag
			}
			c.popHead()
			head.finish()
		}
	}
	return nil
}

// failDesync is the one place a request's reply stops matching the queue: a
// state machine met a message it does not expect for the request at the head
// (msgType, with cause saying why), or a ReadyForQuery that ends some other
// exchange. The conn can no longer tell whose reply is whose, so it is dead:
// it is marked closed, the head fails with an error that says why, and
// dispatchHead returns an error that onRecv hands to failAll, which fails every
// request still queued with a plain closed-connection error. The pool discards
// a closed conn on release and dials a replacement.
//
// closed is set before the head's caller is woken. head.fail wakes it, the
// caller releases the conn, and a release that still saw closed == false would
// put the conn back for the next query, whose request would then be handed what
// is left of this reply.
//
// A server error at ReadyForQuery (Handle returns done=true with the
// *PGError) is not this: the reply is complete and in step, and the conn lives.
func (c *pgConn) failDesync(head *pgRequest, msgType byte, cause error) error {
	c.closed.Store(true)
	var headErr error
	switch msgType {
	case protocol.BackendCopyOutResponse, protocol.BackendCopyInResponse, protocol.BackendCopyBothResponse:
		if head.kind == reqSimple || head.kind == reqExtended || head.kind == reqPrepare {
			headErr = &copyThroughQueryError{response: copyResponseName(msgType)}
		}
	}
	if headErr == nil {
		headErr = fmt.Errorf("%w: %w", ErrClosed, cause)
	}
	if head.rowCh != nil {
		head.streamErr.Store(&headErr)
		head.closeRowCh()
		head.closeColsCh()
	}
	c.popHead()
	head.fail(headErr)
	return errReplyDesync
}

// errReplyDesync is what every request queued behind the one whose reply
// stopped matching gets (failAll). It names no message: those callers did
// nothing wrong.
var errReplyDesync = fmt.Errorf("%w: its reply stream no longer matched its request queue", ErrClosed)

// copyThroughQueryError is the error of a COPY statement sent through Query,
// QueryRow, Exec or Prepare. The server answers a COPY with a CopyOutResponse,
// CopyInResponse or CopyBothResponse, a stream those paths do not read, so the
// conn is closed; the caller gets this to act on. It is unexported on purpose:
// the message is the contract, there is nothing a caller can do with the value
// but fix the call. Only the native Pool has COPY (Pool.CopyFrom, Pool.CopyTo),
// and the message says so.
type copyThroughQueryError struct{ response string }

// Unwrap makes errors.Is(err, ErrClosed) true, as for every other error of a
// connection failed because its reply stream stopped matching its queue.
func (e *copyThroughQueryError) Unwrap() error { return ErrClosed }

func (e *copyThroughQueryError) Error() string {
	return "celeris-postgres: the statement is a COPY (the server answered with " + e.response +
		"), which cannot run through Query, QueryRow, Exec or Prepare; use Pool.CopyTo for COPY ... TO STDOUT " +
		"and Pool.CopyFrom for COPY ... FROM STDIN (database/sql has no COPY path: use a Pool for it); " +
		"the connection was closed"
}

func copyResponseName(msgType byte) string {
	switch msgType {
	case protocol.BackendCopyOutResponse:
		return "CopyOutResponse"
	case protocol.BackendCopyInResponse:
		return "CopyInResponse"
	default:
		return "CopyBothResponse"
	}
}

func copyRow(fields [][]byte) [][]byte {
	row := make([][]byte, len(fields))
	for i, f := range fields {
		if f == nil {
			continue
		}
		cp := make([]byte, len(f))
		copy(cp, f)
		row[i] = cp
	}
	return row
}

// promoteToStreaming transitions a pgRequest from buffered mode to streaming
// mode. Called from dispatch (event-loop goroutine, single-threaded) when the
// accumulated row count hits streamThreshold. It allocates rowCh (the
// expensive ~2KB channel), drains the buffered rows into it, and signals
// colsCh so the waiting caller can begin consuming rows via streamRows.
//
// After this call, subsequent DataRows are sent directly to rowCh via
// copyRow. The buffered rows in req.rows are already slab-backed; we send
// them as-is into the channel (the slab memory transfers ownership).
func promoteToStreaming(req *pgRequest) {
	// Channel capacity must fit every buffered row without blocking — we hold
	// the dispatch goroutine here, and the caller is still selecting on colsCh
	// (which we close after this flush). Normally len(req.rows) == streamThreshold,
	// but the sync fast path (WriteAndPoll) suppresses promotion via
	// syncMode=true and may leave a large buffer behind when it falls through
	// to the async path. Sizing to len(req.rows) guarantees forward progress.
	chanCap := streamRowsChanSize
	if n := len(req.rows); n > chanCap {
		chanCap = n
	}
	ch := make(chan [][]byte, chanCap)
	for _, row := range req.rows {
		ch <- row
	}
	req.chMu.Lock()
	if req.rowChClosing {
		// failAll has been through and nothing would close ch. The request is
		// failing and stays as it is: the caller it woke through doneCh reads
		// req.rows and req.columns right now, so nothing here may write them,
		// and colsCh stays open (the caller must not take this for a streaming
		// request). ch is dropped; req.rows keeps the buffered rows, which the
		// caller returns with the error.
		req.chMu.Unlock()
		return
	}
	// Ensure columns are set before signaling the caller. For extended
	// queries, columns live on req.extended.Columns until the done branch
	// copies them to req.columns. We promote them now so the streamRows
	// returned by waitForQueryRows has valid column metadata.
	if req.columns == nil && req.kind == reqExtended {
		req.columns = req.extended.Columns
	}
	req.rowCh = ch // published under chMu: failAll's closeRowCh reads it from another goroutine
	// The conn is busy from here to the end of the stream, and before the caller
	// is woken (closeColsCh below) with the Rows: a statement it starts then must
	// see the mark. Under chMu, so that a failAll that has closed rowCh (and
	// cleared the mark after it) is never followed by this store.
	if req.conn != nil {
		req.conn.streaming.Store(req)
	}
	// Clear the buffer. We nil out the slice elements but retain the backing
	// capacity for reuse by releasePgRequest. Done under chMu, after the
	// decline check: a caller that failAll wakes through doneCh reads req.rows
	// only after failAll's closeRowCh took chMu, so it sees this clear and
	// cannot race it.
	for i := range req.rows {
		req.rows[i] = nil
	}
	req.rows = req.rows[:0]
	req.chMu.Unlock()
	// Signal colsCh so the caller (waitForQueryRows) can return a streamRows.
	// colsCh was pre-allocated by simpleQuery/doExtendedQuery; Exec paths
	// don't allocate one and the dispatch sites above guard on colsCh != nil
	// before calling promoteToStreaming. closeColsCh does nothing for a nil
	// colsCh (close(nil) would panic).
	req.closeColsCh()
}

// onClose is the event-loop callback for an fd-level shutdown. It shuts the
// socket down (shutdownFD) but does not release the fd's number: the conn's
// Close still writes Terminate and unregisters by number, and only Close
// releases it (celeris#859). It then fans the error out to any pending
// requests. Running concurrently with Close() is safe because both paths
// take fdMu for the fd and failAll is idempotent under closeOnce's covering
// atomic Store.
//
// err is nil on the peer's orderly shutdown (FIN). The request in flight is
// not complete then (it has no ReadyForQuery), so failAll gives it an error
// (lostError), never io.EOF: database/sql and Rows.Next read a bare io.EOF as
// the end of a result.
func (c *pgConn) onClose(err error) {
	c.shutdownFD()
	c.failAll(err)
}

// connLost is the error failAll gives req when the connection ends with cause:
// the server's ErrorResponse if one arrived for req and was not delivered yet,
// else lostError(cause).
func connLost(req *pgRequest, cause error) error {
	if srv := req.srvErr.Load(); srv != nil {
		return srv
	}
	return lostError(cause)
}

// failAll surfaces err to every pending request and marks the conn dead. A
// request is cut off, not complete, so what it gets is never a bare io.EOF:
// lostError(err), which matches ErrClosed and io.ErrUnexpectedEOF, or the
// server's own ErrorResponse when it sent one before the close.
func (c *pgConn) failAll(err error) {
	c.closed.Store(true)
	c.pendingMu.Lock()
	queue := c.pending
	c.pending = nil
	// Pin every request taken off the queue before the lock drops: from here
	// on a caller's failReq no longer finds it in pending, fails it on its own
	// and may release it while this sweep is still using it (failPins). The
	// pin has to stay inside this pendingMu critical section: failReq takes
	// the same lock to look for the request, so a pin moved below Unlock (or
	// into the sweep loop) can land after a release that already recycled it.
	for _, r := range queue {
		if r != nil {
			r.failPins.Add(1)
		}
	}
	c.pendingMu.Unlock()
	// A FATAL ErrorResponse of the head ends the connection, so it is the
	// answer of every request queued behind it as well.
	var fatal *protocol.PGError
	if len(queue) > 0 && queue[0] != nil {
		if srv := queue[0].srvErr.Load(); fatalServerError(srv) {
			fatal = srv
		}
	}
	lost := lostError(err)
	if fatal != nil {
		lost = fatal
	}
	c.bridge.DrainWithError(lost, nil)
	for _, r := range queue {
		if r == nil {
			continue
		}
		rerr := lost
		if fatal == nil {
			rerr = connLost(r, err)
		}
		// Close streaming channels so the consumer unblocks. dispatch may
		// have closed them already, and may be sending on rowCh right now:
		// closeRowCh and closeColsCh close each exactly once and release a
		// blocked OnRow first (celeris#887).
		// The error is stored whether or not r is streaming yet: dispatch can
		// promote it between a check and the close, and a consumer that sees
		// rowCh closed without it would read the cut-off result as complete.
		r.streamErr.Store(&rerr)
		if r.closeRowCh() {
			// Streaming: the caller may be parked on colsCh. A request that
			// has not promoted has no rowCh to hand over, and its caller wakes
			// on the doneCh that fail() signals below with the error.
			r.closeColsCh()
		}
		// Cleared after closeRowCh has marked the request closing (see
		// promoteToStreaming), so a promotion that comes after cannot set it again.
		c.streamEnded(r)
		// Use fail() so concurrent failReq (caller goroutine Write-error
		// path) and this failAll (event-loop onClose path) cannot race on
		// r.err. First winner's err is the one wait() observes.
		r.fail(rerr)
		// The last touch of r: after this a releasePgRequest may recycle it.
		r.failPins.Add(-1)
	}
}

// -------------------- driver.Conn methods -------------------------------

// Prepare implements driver.Conn using PrepareContext.
func (c *pgConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

// PrepareContext parses and describes a statement, caching the result.
// Note: PrepareContext does NOT set sessionDirty — prepared statements are
// tracked by the LRU cache and cleaned up via DEALLOCATE ALL (not DISCARD
// ALL) on pool return, avoiding the expensive full-session reset.
func (c *pgConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	if cached, ok := c.stmtCache.get(query); ok {
		return &pgStmt{conn: c, prep: cached, query: query, cached: true}, nil
	}
	name := c.mintStmtName()
	prep, err := c.prepareStatement(ctx, name, query)
	if err != nil {
		return nil, err
	}
	evicted := c.stmtCache.put(query, prep)
	for _, ev := range evicted {
		// Fire-and-forget. We intentionally do NOT tie the eviction Close to
		// the caller's ctx: if the caller's ctx is about to be cancelled,
		// the Close 'S' + Sync must still be flushed or the server-side
		// named statement leaks for the lifetime of the connection. If the
		// server response never arrives, the request sits on this conn's
		// pending queue until the conn is torn down — at which point
		// failAll releases it. This is bounded by the conn lifetime.
		_ = c.closePreparedServerAsync(ev.Name)
	}
	return &pgStmt{conn: c, prep: prep, query: query, cached: true}, nil
}

// stmtNameTag starts every named statement the driver prepares.
const stmtNameTag = "celst_"

// newStmtNamePrefix returns the per-connection prefix of the statement names a
// conn mints: "celst_" and 128 random bits (crypto/rand, 26 base32 characters),
// drawn once per connection when it is built. A named statement lives on the
// server connection, and a pooler that shares one server connection between
// client connections without tracking prepared statements (PgBouncer in
// transaction mode with max_prepared_statements=0) lets two clients Parse the
// same name with different SQL on it; a Bind of that name then runs the other
// client's statement. A prefix that no two connections share, across processes
// and restarts, keeps a Bind from ever naming a statement this connection did
// not Parse. The longest name is the prefix, "_" and a 20-digit counter: 53
// bytes, under PostgreSQL's 63-byte identifier limit.
func newStmtNamePrefix() string {
	return stmtNameTag + rand.Text()
}

// mintStmtName returns a new statement name: the connection's prefix and its
// counter. It runs when a statement is prepared, never when one is reused: the
// cached entry keeps the name.
func (c *pgConn) mintStmtName() string {
	n := atomic.AddUint64(&c.stmtCounter, 1)
	var buf [64]byte
	b := append(buf[:0], c.stmtPrefix...)
	b = append(b, '_')
	b = strconv.AppendUint(b, n, 10)
	return string(b)
}

// prepareStatement runs Parse + Describe 'S' + Sync and returns the post-
// describe metadata.
func (c *pgConn) prepareStatement(ctx context.Context, name, query string) (*protocol.PreparedStmt, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	if err := c.rowsOpenErr(); err != nil {
		return nil, err
	}
	ps := &prepareState{name: name, query: query}
	req := &pgRequest{ctx: ctx, kind: reqPrepare, prep: ps, doneCh: make(chan struct{})}
	c.enqueue(req)

	payload := c.buildMessage(func(w *protocol.Writer) []byte {
		parseB := protocol.WriteParse(w, name, query, nil)
		descB := protocol.WriteDescribe(w, 'S', name)
		syncB := protocol.WriteSync(w)
		return joinBytes(parseB, descB, syncB)
	})
	if err := c.writeRaw(payload); err != nil {
		c.failReq(req, err)
		return nil, err
	}
	if err := c.wait(ctx, req); err != nil {
		return nil, err
	}
	return &protocol.PreparedStmt{
		Name:      ps.name,
		Query:     ps.query,
		ParamOIDs: ps.params,
		Columns:   ps.cols,
		// Computed here, once per prepare and again on every re-prepare, so a
		// statement's result formats always follow the description its server-side
		// statement has: the executions reuse the slice.
		ResultFormats: resultFormatsFor(ps.cols),
	}, nil
}

// closePreparedServerAsync is the fire-and-forget variant used for cache
// eviction. It enqueues the Close 'S' + Sync but does NOT block on the
// doneCh — if the server's reply never arrives, the pending request is
// released when the conn is torn down. This avoids tying a cache eviction
// to the evicting caller's ctx (PG-8/PG-12) while still bounding worst-case
// leakage to the conn's lifetime.
func (c *pgConn) closePreparedServerAsync(name string) error {
	if c.closed.Load() || name == "" {
		return nil
	}
	ps := &prepareState{name: name, closing: true}
	// Use context.Background so the request is never cancelled by a caller.
	req := &pgRequest{ctx: context.Background(), kind: reqPrepare, prep: ps, doneCh: make(chan struct{})}
	c.enqueue(req)
	payload := c.buildMessage(func(w *protocol.Writer) []byte {
		closeB := protocol.WriteClose(w, 'S', name)
		syncB := protocol.WriteSync(w)
		return joinBytes(closeB, syncB)
	})
	if err := c.writeRaw(payload); err != nil {
		c.failReq(req, err)
		return err
	}
	return nil
}

// prepareEnded reports whether the failure of an auto-prepare (the Parse +
// Describe of a statement the cache has not seen) ends the call. It does when
// the context ended (ctx.Err() is set, or the prepare's own error is the
// context's: a deadline is recognised by the clock before the context's timer
// has set Err) or the conn is closed (the cancel exchange of the ended context
// failed the conn). Falling through to the unnamed path then would send the
// user's statement (Parse + Bind + Execute) under a context that had already
// ended, and a write could commit although the caller is told the context's
// error; on a closed conn it would report ErrClosed in place of that error. Any
// other prepare failure (a server error such as a syntax error) still falls
// through, as before: the unnamed path reports the server's error for the
// statement itself.
func (c *pgConn) prepareEnded(ctx context.Context, err error) bool {
	return ctx.Err() != nil || c.closed.Load() ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// ctxEndedErr returns the context's error when ctx has ended, nil otherwise. A
// deadline that has passed counts as ended before the context's timer has set
// Err (the clock decides, as in driveDirect). It runs on a successful
// auto-prepare, and on a successful re-prepare after the server lost a cached
// statement (SQLSTATE 26000), before the statement itself is sent: a context that ended while
// the statement was being prepared (the prepare can finish under a context that
// has already been cancelled, for instance when the cancel lands as the reply
// does) must not go on to send, and possibly commit, the statement.
func ctxEndedErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
		return context.DeadlineExceeded
	}
	return nil
}

// ExecContext satisfies driver.ExecerContext. An error does not prove that the
// statement was not applied: see Errors from writes in the package
// documentation.
func (c *pgConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) == 0 {
		tag, _, err := c.simpleExec(ctx, query)
		if err != nil {
			return nil, err
		}
		return newPGResult(tag), nil
	}
	// autoCache (symmetric with QueryContext): cacheable single-verb writes
	// (INSERT/UPDATE/DELETE) with args are auto-prepared on first use and
	// reused via Bind+Execute+Sync on subsequent calls, skipping the per-call
	// Parse + server-side re-plan. Without this an unnamed statement re-parses
	// every Exec — the gap behind pgx's QueryExecModeCacheStatement (which
	// caches Exec too) on a hot repeated INSERT. extendedExec with a cached
	// name sets SkipParse and carries the prepared-statement-not-found
	// re-prepare fallback, so a server-side statement loss self-heals.
	if c.autoCache && len(args) > 0 && isCacheableWrite(query) {
		if stmt, ok := c.stmtCache.get(query); ok {
			res, err := c.extendedExec(ctx, stmt.Name, query, args)
			if err != nil && isCachedPlanChanged(err) {
				c.dropChangedPlan(query, stmt)
			}
			return res, err
		}
		name := c.mintStmtName()
		prep, err := c.prepareStatement(ctx, name, query)
		if err == nil {
			evicted := c.stmtCache.put(query, prep)
			for _, ev := range evicted {
				c.dropPreparedAsync(ev)
			}
			if err := ctxEndedErr(ctx); err != nil {
				return nil, err // ended during the prepare: the statement is not sent
			}
			res, err := c.extendedExec(ctx, name, query, args)
			if err != nil && isCachedPlanChanged(err) {
				// A schema change committed between the Parse above and the Bind:
				// the statement just cached is already stale. Drop it as a cached
				// one is dropped, so the next call does not meet the error again.
				c.dropChangedPlan(query, prep)
			}
			return res, err
		}
		if errors.Is(err, ErrRowsOpen) {
			return nil, err
		}
		// Prepare failed. Not when the context ended or the conn is closed: then
		// the prepare error is the answer (see prepareEnded).
		if c.prepareEnded(ctx, err) {
			return nil, err
		}
		// Otherwise fall through to the unnamed path.
	}
	// Unnamed statement (stmtName="") is replaced on every Parse — no stale
	// state to clean up, so we don't mark the session dirty.
	return c.extendedExec(ctx, "", query, args)
}

// QueryContext satisfies driver.QueryerContext.
//
// When AutoCacheStatements is enabled — the default at the [Pool.Open]
// and [NewConnector] entry points; opt out per-DSN with
// `auto_cache_statements=false` — cacheable SELECT-style queries with
// arguments are transparently auto-prepared on first use and reused via
// Bind+Describe+Execute+Sync on subsequent invocations. This matches
// pgx's QueryExecModeCacheStatement at steady state. The first call
// pays Parse + Describe + Bind + Execute in one flight (same as pgx);
// subsequent calls skip Parse. Arg-less queries (no $N placeholders)
// take the simple-query path regardless.
func (c *pgConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	// autoCache only helps arg-bearing queries: extended-protocol caching
	// turns Parse+Bind+Describe+Execute+Sync (5 frames) into Bind+Execute
	// +Sync (3 frames). For arg-less literal SQL (e.g. SELECT 1), the
	// simple Q frame is already a single round-trip — caching adds the
	// prepared-statement overhead without saving anything, and routes
	// past simple-query test fixtures that only handle the Q frame.
	if c.autoCache && len(args) > 0 && isCacheableQuery(query) {
		if stmt, ok := c.stmtCache.get(query); ok {
			// Cached: skip the server-side Describe round-trip; we
			// already know the row description from the initial prep.
			rows, err := c.doExtendedQuery(ctx, stmt.Name, query, args, stmt.Columns, stmt.ResultFormats)
			if err != nil && isCachedPlanChanged(err) {
				// The server refuses the statement for good: the result type of its
				// plan changed (ALTER TABLE ... TYPE). Drop the cache entry and the
				// server's copy, so the next call prepares it again and takes the
				// columns and result formats of the new description. This call
				// returns the server's error, as before; it is not retried (inside a
				// transaction the error has aborted it).
				c.dropChangedPlan(query, stmt)
			}
			return rows, err
		}
		// Cache miss with autoCache on — prepare + cache + execute.
		name := c.mintStmtName()
		prep, err := c.prepareStatement(ctx, name, query)
		if err == nil {
			evicted := c.stmtCache.put(query, prep)
			for _, ev := range evicted {
				c.dropPreparedAsync(ev)
			}
			if err := ctxEndedErr(ctx); err != nil {
				return nil, err // ended during the prepare: the statement is not sent
			}
			rows, err := c.doExtendedQuery(ctx, name, query, args, prep.Columns, prep.ResultFormats)
			if err != nil && isCachedPlanChanged(err) {
				// A schema change committed between the Parse above and the Bind
				// (two requests): the statement just cached is already stale. Drop
				// it as the cache hit above does; the call returns the server's
				// error, not retried.
				c.dropChangedPlan(query, prep)
			}
			return rows, err
		}
		if errors.Is(err, ErrRowsOpen) {
			return nil, err
		}
		// Prepare failed. Not when the context ended or the conn is closed: then
		// the prepare error is the answer (see prepareEnded).
		if c.prepareEnded(ctx, err) {
			return nil, err
		}
		// Otherwise fall through to the legacy path.
	}
	if len(args) == 0 {
		return c.simpleQuery(ctx, query)
	}
	return c.extendedQuery(ctx, "", query, args, nil)
}

// isListenOrUnlisten reports whether q starts with LISTEN or UNLISTEN
// after skipping leading whitespace + comments. Direct-mode conns
// cannot support LISTEN because NotificationResponse messages arrive
// asynchronously between queries, and direct mode has no background
// reader between queries to consume them. Gating these statements
// with ErrDirectModeUnsupported prevents silently-dropped
// notifications (see #241 / #4 follow-up). NOTIFY is not gated: it only
// sends, and needs no reader (it was gated through v1.5.11 and main).
func isListenOrUnlisten(q string) bool {
	start := skipLeadingWSAndComments(q)
	rest := q[start:]
	for _, kw := range [...]string{"LISTEN", "UNLISTEN"} {
		if hasKeywordPrefix(rest, kw) {
			return true
		}
	}
	return false
}

// hasKeywordPrefix reports whether s starts with keyword followed
// by a non-identifier byte (whitespace, punctuation, end-of-string).
// This prevents false positives like "LISTENABLE" matching "LISTEN"
// or "SHOW_ME_THE_TABLES" matching "SHOW".
func hasKeywordPrefix(s, keyword string) bool {
	if !hasPrefixFold(s, keyword) {
		return false
	}
	if len(s) == len(keyword) {
		return true
	}
	c := s[len(keyword)]
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ';' || c == '(' || c == '-'
}

// skipLeadingWSAndComments returns the byte offset of the first
// non-whitespace, non-comment character in q.
func skipLeadingWSAndComments(q string) int {
	i := 0
	for i < len(q) {
		c := q[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if c == '-' && i+1 < len(q) && q[i+1] == '-' {
			for i < len(q) && q[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(q) && q[i+1] == '*' {
			i += 2
			for i+1 < len(q) && (q[i] != '*' || q[i+1] != '/') {
				i++
			}
			i += 2
			continue
		}
		break
	}
	return i
}

// isCacheableQuery returns true when the query is a read that can safely
// be prepared and cached per-conn. The check is intentionally permissive
// — single-statement SELECT / WITH / VALUES / SHOW / TABLE. Anything
// else (DDL, SET, LISTEN, multi-statement, etc.) is routed through the
// simple protocol to preserve full-fidelity behaviour.
func isCacheableQuery(q string) bool {
	// Skip leading whitespace and SQL comments.
	for i := 0; i < len(q); {
		c := q[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if c == '-' && i+1 < len(q) && q[i+1] == '-' {
			// Line comment — skip to newline.
			for i < len(q) && q[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(q) && q[i+1] == '*' {
			// Block comment — skip to */.
			i += 2
			for i+1 < len(q) && (q[i] != '*' || q[i+1] != '/') {
				i++
			}
			i += 2
			continue
		}
		// First non-whitespace, non-comment character: check keyword
		// with a word-boundary guard so we don't match statements
		// like "SHOW_TABLES" (procedure call) or "WITHDRAWAL" (a
		// table name).
		rest := q[i:]
		return hasKeywordPrefix(rest, "SELECT") ||
			hasKeywordPrefix(rest, "WITH") ||
			hasKeywordPrefix(rest, "VALUES") ||
			hasKeywordPrefix(rest, "SHOW") ||
			hasKeywordPrefix(rest, "TABLE")
	}
	return false
}

// isCacheableWrite returns true when the query is a single-verb data
// modification (INSERT / UPDATE / DELETE) that can safely be prepared and
// cached per-conn — the write-side counterpart to [isCacheableQuery]. The
// word-boundary keyword guard (hasKeywordPrefix) avoids matching identifiers
// like "UPDATELOG". Anything else (DDL, SET, COPY, TRUNCATE, CTE-wrapped
// writes via WITH, etc.) returns false and takes the unnamed-statement path,
// preserving today's behaviour. Multi-statement and RETURNING writes are NOT
// special-cased because the unnamed path already routes them through the same
// extended protocol — caching only changes whether Parse is re-sent.
func isCacheableWrite(q string) bool {
	for i := 0; i < len(q); {
		c := q[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if c == '-' && i+1 < len(q) && q[i+1] == '-' {
			// Line comment — skip to newline.
			for i < len(q) && q[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(q) && q[i+1] == '*' {
			// Block comment — skip to */.
			i += 2
			for i+1 < len(q) && (q[i] != '*' || q[i+1] != '/') {
				i++
			}
			i += 2
			continue
		}
		rest := q[i:]
		return hasKeywordPrefix(rest, "INSERT") ||
			hasKeywordPrefix(rest, "UPDATE") ||
			hasKeywordPrefix(rest, "DELETE")
	}
	return false
}

// hasPrefixFold reports whether s starts with prefix, ASCII case-insensitive.
// prefix must be uppercase.
func hasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		ch := s[i]
		if ch >= 'a' && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		if ch != prefix[i] {
			return false
		}
	}
	return true
}

// dropChangedPlan drops a statement the server refused with SQLSTATE 0A000 (its
// result type changed): the cache entry of query and the server's copy. The
// next call prepares the query again and takes the columns and result formats of
// the new description. Callers have checked isCachedPlanChanged.
func (c *pgConn) dropChangedPlan(query string, prep *protocol.PreparedStmt) {
	c.stmtCache.remove(query)
	c.dropPreparedAsync(prep)
}

// dropPreparedAsync drops an evicted prepared statement on the server with a
// protocol-level Close('S') + Sync, written on the caller's goroutine ahead of
// the query that caused the eviction. The caller holds the conn and is the only
// goroutine that may drive it: a goroutine of its own issuing a request on the
// same conn raced the caller's next request (in direct mode both read the
// socket and the caller could block in Read for ever once the other reader
// consumed its reply; on the event loop both enqueued and wrote, and replies
// went to the wrong request: "unexpected CommandComplete in extended query").
//
// Nothing waits for the reply: it is read, in order, by the next read of the
// conn, before the evicting query's own reply, so there is no extra round trip,
// no context and no cancel request. A Close of a statement the server no longer
// has (DEALLOCATE ALL or DISCARD ALL ran, a pooler renamed it) is not an error
// to Postgres, so it never aborts an open transaction, which an SQL DEALLOCATE
// of the same name would. Errors are ignored (the name is minted by the driver
// and the statement is unreachable once it left the cache).
func (c *pgConn) dropPreparedAsync(prep *protocol.PreparedStmt) {
	if prep == nil || prep.Name == "" {
		return
	}
	if c.closed.Load() {
		return
	}
	_ = c.closePreparedServerAsync(prep.Name)
}

// simpleQuery runs a no-arg Query via the simple protocol.
//
// Lazy streaming: rows are accumulated in a slab-backed buffer (req.rows)
// by default. If the result exceeds streamThreshold rows, dispatch lazily
// allocates a bounded channel and switches to streaming mode. Small queries
// (the vast majority) never allocate a channel — zero regression vs the
// pre-streaming baseline.
//
// Sync fast path: if WriteAndPoll completes the entire response in one
// shot, we return a buffered pgRows directly from req.rows.
func (c *pgConn) simpleQuery(ctx context.Context, query string) (driver.Rows, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	if err := c.rowsOpenErr(); err != nil {
		return nil, err
	}
	if c.useDirect && isListenOrUnlisten(query) {
		return nil, ErrDirectModeUnsupported
	}
	req := acquirePgRequest()
	req.ctx = ctx
	req.kind = reqSimple
	// A query that returns rows returns one result set: a second RowDescription
	// is not parsed (it would rewrite the columns the caller holds) and the
	// request fails at ReadyForQuery with errMultiResultSets. Exec leaves it
	// off and keeps accepting any number of statements.
	req.simple.RejectMultiSet = true
	// Lazy streaming: colsCh fires when promoteToStreaming activates
	// rowCh mid-dispatch, letting the caller goroutine switch to
	// streaming mode instead of waiting for the full result set.
	//
	// The alloc (~96 bytes for the chan header) is unneeded on three
	// paths:
	//   - useDirect: driveDirect owns the caller's read loop, no select
	//     on colsCh ever happens.
	//   - syncLoop fast path succeeds: simpleQuery returns directly
	//     from the buffered-rows branch without entering
	//     waitForQueryRows' select.
	//   - syncLoop fast path falls through to async wait: we allocate
	//     colsCh just before clearing syncMode (the fall-through site
	//     below) so dispatch can promote to streaming if needed.
	// Async path (no syncLoop) still pre-allocates upfront because
	// dispatch on the event-loop goroutine may run before
	// waitForQueryRows reaches the select and needs colsCh to be set.
	if !c.useDirect && c.syncLoop == nil {
		req.colsCh = make(chan struct{})
	}
	// Direct mode drives onRecv on the caller goroutine; streaming
	// would deadlock the same way the sync fast path does, so pin
	// syncMode=true so dispatch never promotes.
	if c.useDirect {
		req.syncMode.Store(true)
	}
	c.enqueue(req)

	// Sync fast path: write the query and poll for the response on the
	// calling goroutine. If the entire response fits in one poll, return
	// a buffered pgRows directly from req.rows — zero channel overhead.
	// syncMode suppresses streaming promotion (which would deadlock: the
	// calling goroutine is the dispatch goroutine, so a blocking channel
	// send would never unblock).
	if c.syncLoop != nil {
		req.syncMode.Store(true)
		c.writerMu.Lock()
		payload := protocol.WriteQueryInto(c.writer, query)
		ok, err := c.pollSync(payload)
		if err != nil {
			if !c.pollFinished(req) {
				c.failReq(req, err)
				err = req.failedErr(err)
				releasePgRequest(req)
				return nil, err
			}
			// The reply was complete when the poll then read the end of the
			// connection: the result stands, and the closed conn is discarded.
			ok = true
		}
		if ok && req.doneAtom.Load() != 0 {
			select {
			case <-req.doneCh:
			default:
			}
			if req.err != nil {
				// Deferred mid-stream error with buffered rows.
				if len(req.rows) > 0 {
					c.touch()
					return acquirePGRows(req.columns, req.rows, true, req, req.err), nil
				}
				reqErr := req.err
				releasePgRequest(req)
				return nil, reqErr
			}
			c.touch()
			return acquirePGRows(req.columns, req.rows, true, req, nil), nil
		}
		// Partial or EAGAIN: allocate colsCh now (dispatch hasn't taken
		// over yet — WriteAndPoll has returned and the event-loop worker
		// is still parked on epoll for this fd) and clear syncMode so
		// async dispatch can promote to streaming if the result grows
		// past the threshold.
		req.colsCh = make(chan struct{})
		req.syncMode.Store(false)
	} else {
		// Async path: standard event-loop write.
		c.writerMu.Lock()
		payload := protocol.WriteQueryInto(c.writer, query)
		err := c.writeRaw(payload)
		c.writerMu.Unlock()
		if err != nil {
			c.failReq(req, err)
			releasePgRequest(req)
			return nil, err
		}
	}

	// Wait for completion or streaming activation.
	return c.waitForQueryRows(ctx, req, true)
}

// waitForQueryRows blocks until the request completes (buffered mode) or
// streaming is activated (lazy streaming). Shared by simpleQuery and
// doExtendedQuery.
//
// Two outcomes:
//   - Buffered (doneCh fires, rowCh == nil): returns a pgRows backed by req.rows.
//   - Streaming (colsCh fires first): returns a streamRows reading from rowCh.
//     colsCh fires when promoteToStreaming allocates rowCh on the Nth DataRow.
func (c *pgConn) waitForQueryRows(ctx context.Context, req *pgRequest, textFormat bool) (driver.Rows, error) {
	if c.useDirect {
		// Direct mode: no event-loop goroutine drives onRecv, so we drive
		// the read loop here until the request completes. Streaming mode
		// never activates (req.syncMode prevents promoteToStreaming) —
		// rows accumulate in req.rows and we return a buffered pgRows.
		if err := c.driveDirect(ctx, req); err != nil {
			if len(req.rows) > 0 {
				c.touch()
				return acquirePGRows(req.columns, req.rows, textFormat, req, err), nil
			}
			releasePgRequest(req)
			return nil, err
		}
		c.touch()
		return acquirePGRows(req.columns, req.rows, textFormat, req, nil), nil
	}
	select {
	case <-req.colsCh:
		// Streaming activated — promoteToStreaming allocated rowCh and
		// closed colsCh. Rows will continue streaming through rowCh.
		sr := &streamRows{
			columns:    req.columns,
			textFormat: textFormat,
			rowCh:      req.rowCh,
			doneCh:     req.doneCh,
			req:        req,
			errVal:     &req.streamErr,
		}
		sr.codecs = make([]*protocol.TypeCodec, len(req.columns))
		for i, col := range req.columns {
			sr.codecs[i] = protocol.LookupOID(col.TypeOID)
		}
		if c.pre17.Load() {
			pinPre17Codecs(sr.codecs, req.columns)
		}
		return sr, nil
	case <-req.doneCh:
		// Request fully completed. Drain the buffered doneCh signal.
		select {
		case <-req.doneCh:
		default:
		}
		if req.err == errMultiResultSets && req.rowCh != nil {
			// The first set streamed and the whole reply, the error included,
			// arrived before this select ran (a set of exactly streamThreshold
			// rows): colsCh and doneCh are both ready and the select may pick
			// this one. The rows are in rowCh, which is closed: deliver them
			// and the error after them, as the colsCh branch does.
			return drainStreamToPGRows(req, textFormat, req.err), nil
		}
		if req.err != nil {
			// If rows were buffered before the error arrived (e.g.
			// mid-stream ErrorResponse), return them with the error
			// deferred to the end of iteration. If no rows, fail fast.
			if len(req.rows) > 0 {
				c.touch()
				return acquirePGRows(req.columns, req.rows, textFormat, req, req.err), nil
			}
			reqErr := req.err
			releasePgRequest(req)
			return nil, reqErr
		}
		c.touch()
		if req.rowCh != nil {
			// Streaming was activated and the request completed before we
			// entered this select. The rowCh is closed; drain it into pgRows.
			return drainStreamToPGRows(req, textFormat, nil), nil
		}
		// Buffered fast path — no channel was ever allocated.
		return acquirePGRows(req.columns, req.rows, textFormat, req, nil), nil
	case <-ctx.Done():
		// The request is abandoned: nobody will read its rows. The select may
		// take ctx.Done although colsCh is ready too (rowCh published), and a
		// stream can be promoted after the select, while the cancel is sent.
		// Left alone, the event-loop worker blocks in sendRow on the full rowCh,
		// cannot read the server's cancel reply, and doneCh never fires; a
		// worker serves every conn registered on it, so they all stall.
		//
		// So, before the cancel: abandoned makes the worker drop the rows that
		// still arrive instead of buffering them (the server may not act on the
		// cancel at once, or at all when it reaches an idle backend, and the
		// rest of the result would pile up in req.rows), and closeRowCh releases
		// a worker already blocked in sendRow and keeps a promotion from
		// publishing a stream. The worker then reads on to ReadyForQuery. The
		// rows buffered so far are dropped with the request.
		req.abandon()
		req.closeRowCh()
		confirmed := c.cancelRunning()
		// A conn that cancelRunning failed completes req at once (failAll). The
		// wait is bounded as wait()'s is: a server that never answers the cancel
		// fails the conn (the pool discards it) and the call returns anyway.
		timer := time.NewTimer(cancelDrainTimeout)
		select {
		case <-req.doneCh:
			timer.Stop()
		case <-timer.C:
			c.failAll(errors.New("celeris-postgres: cancel timeout"))
			releasePgRequest(req)
			return nil, ctx.Err()
		}
		reqErr := req.err
		releasePgRequest(req)
		if !confirmed {
			return nil, ctx.Err()
		}
		if reqErr != nil {
			return nil, reqErr
		}
		return nil, ctx.Err()
	}
}

// drainStreamToPGRows drains all rows from req.rowCh (which must be closed)
// into a buffered pgRows. Used by the sync fast path when the entire response
// completed during WriteAndPoll — avoids the per-Next channel recv overhead
// for small result sets.
func drainStreamToPGRows(req *pgRequest, textFormat bool, deferredErr error) *pgRows {
	var rows [][][]byte
	for row := range req.rowCh {
		rows = append(rows, row)
	}
	return acquirePGRows(req.columns, rows, textFormat, req, deferredErr)
}

// simpleExec returns the command tag and rows-affected count. Callers may
// ignore the int64, which remains here for future rows-affected consumers.
//
//nolint:unparam // rows-affected return retained for future callers
func (c *pgConn) simpleExec(ctx context.Context, query string) (string, int64, error) {
	if c.closed.Load() {
		return "", 0, ErrClosed
	}
	if err := c.rowsOpenErr(); err != nil {
		return "", 0, err
	}
	if c.useDirect && isListenOrUnlisten(query) {
		return "", 0, ErrDirectModeUnsupported
	}
	req := acquirePgRequest()
	req.ctx = ctx
	req.kind = reqSimple
	c.enqueue(req)

	// Sync fast path: write + poll on the calling goroutine.
	if c.syncLoop != nil {
		c.writerMu.Lock()
		payload := protocol.WriteQueryInto(c.writer, query)
		ok, err := c.pollSync(payload)
		if err != nil {
			if !c.pollFinished(req) {
				c.failReq(req, err)
				err = req.failedErr(err)
				releasePgRequest(req)
				return "", 0, err
			}
			// The reply was complete when the poll then read the end of the
			// connection: the result stands, and the closed conn is discarded.
			ok = true
		}
		if ok && req.doneAtom.Load() != 0 {
			select {
			case <-req.doneCh:
			default:
			}
			if req.err != nil {
				reqErr := req.err
				releasePgRequest(req)
				return "", 0, reqErr
			}
			c.touch()
			tagBytes := req.simple.TagBytes()
			n, _ := protocol.RowsAffectedBytes(tagBytes)
			tag := string(tagBytes)
			releasePgRequest(req)
			return tag, n, nil
		}
		// EAGAIN or partial: fall through to blocking wait.
		if err := c.wait(ctx, req); err != nil {
			releasePgRequest(req)
			return "", 0, err
		}
		c.touch()
		tagBytes := req.simple.TagBytes()
		n, _ := protocol.RowsAffectedBytes(tagBytes)
		tag := string(tagBytes)
		releasePgRequest(req)
		return tag, n, nil
	}

	// Async path.
	c.writerMu.Lock()
	payload := protocol.WriteQueryInto(c.writer, query)
	err := c.writeRaw(payload)
	c.writerMu.Unlock()
	if err != nil {
		c.failReq(req, err)
		releasePgRequest(req)
		return "", 0, err
	}
	if err := c.wait(ctx, req); err != nil {
		releasePgRequest(req)
		return "", 0, err
	}
	c.touch()
	tagBytes := req.simple.TagBytes()
	n, _ := protocol.RowsAffectedBytes(tagBytes)
	tag := string(tagBytes)
	releasePgRequest(req)
	return tag, n, nil
}

// simpleExecNoTag is a lightweight variant of simpleExec for commands like
// BEGIN/COMMIT/ROLLBACK where the caller only needs the error. It skips
// tag extraction and rows-affected parsing, saving one string allocation.
func (c *pgConn) simpleExecNoTag(ctx context.Context, query string) error {
	_, err := c.simpleExecCmd(ctx, query, false)
	return err
}

// simpleExecCmd is simpleExecNoTag, and with wantRollback also reports whether
// the server answered with the command tag ROLLBACK (a COMMIT of a transaction in
// the aborted state is answered that way, with no error). The tag is compared in
// place: no string is made, so asking costs a few bytes compared and nothing
// else, and a caller that does not ask pays nothing.
func (c *pgConn) simpleExecCmd(ctx context.Context, query string, wantRollback bool) (bool, error) {
	if c.closed.Load() {
		return false, ErrClosed
	}
	if err := c.rowsOpenErr(); err != nil {
		return false, err
	}
	if c.useDirect && isListenOrUnlisten(query) {
		return false, ErrDirectModeUnsupported
	}
	req := acquirePgRequest()
	req.ctx = ctx
	req.kind = reqSimple
	c.enqueue(req)

	if c.syncLoop != nil {
		c.writerMu.Lock()
		payload := protocol.WriteQueryInto(c.writer, query)
		ok, err := c.pollSync(payload)
		if err != nil {
			if !c.pollFinished(req) {
				c.failReq(req, err)
				err = req.failedErr(err)
				releasePgRequest(req)
				return false, err
			}
			// The reply was complete when the poll then read the end of the
			// connection: the result stands, and the closed conn is discarded.
			ok = true
		}
		if ok && req.doneAtom.Load() != 0 {
			select {
			case <-req.doneCh:
			default:
			}
			err = req.err
			rb := wantRollback && err == nil && string(req.simple.TagBytes()) == "ROLLBACK"
			releasePgRequest(req)
			if err != nil {
				return false, err
			}
			c.touch()
			return rb, nil
		}
		if err = c.wait(ctx, req); err != nil {
			releasePgRequest(req)
			return false, err
		}
		rb := wantRollback && string(req.simple.TagBytes()) == "ROLLBACK"
		releasePgRequest(req)
		c.touch()
		return rb, nil
	}

	c.writerMu.Lock()
	payload := protocol.WriteQueryInto(c.writer, query)
	err := c.writeRaw(payload)
	c.writerMu.Unlock()
	if err != nil {
		c.failReq(req, err)
		releasePgRequest(req)
		return false, err
	}
	if err = c.wait(ctx, req); err != nil {
		releasePgRequest(req)
		return false, err
	}
	rb := wantRollback && string(req.simple.TagBytes()) == "ROLLBACK"
	releasePgRequest(req)
	c.touch()
	return rb, nil
}

// extendedQuery issues Parse(stmtName) + Bind + Describe P + Execute + Sync.
// When stmtName is empty, Parse uses the unnamed statement; when non-empty,
// a Parse for an already-server-known name is still valid (PG accepts
// re-Parse of the same query with the same OIDs). prep is the named statement's
// prepared description, nil for the unnamed statement: its result formats go in
// the Bind, and a re-prepare after a lost statement replaces them.
func (c *pgConn) extendedQuery(ctx context.Context, stmtName, query string, args []driver.NamedValue, prep *protocol.PreparedStmt) (driver.Rows, error) {
	var formats []int16
	if prep != nil {
		formats = prep.ResultFormats
	}
	rows, err := c.doExtendedQuery(ctx, stmtName, query, args, nil, formats)
	if stmtName != "" && isPreparedStatementNotFound(err) {
		c.stmtCache.remove(query)
		fresh, prepErr := c.prepareStatement(ctx, stmtName, query)
		if prepErr != nil {
			return nil, prepErr
		}
		c.stmtCache.put(query, fresh)
		if prep != nil {
			// The caller's statement handle keeps using its own prep: it gets
			// the formats of the description the server now has.
			prep.ResultFormats = fresh.ResultFormats
		}
		if err := ctxEndedErr(ctx); err != nil {
			return nil, err // ended during the re-prepare: the statement is not sent
		}
		rows, err = c.doExtendedQuery(ctx, stmtName, query, args, fresh.Columns, fresh.ResultFormats)
		if err != nil && isCachedPlanChanged(err) {
			// The statement cached just above is already stale (a schema change
			// between its Parse and this Bind): drop it, as the cached path does.
			c.dropChangedPlan(query, fresh)
		}
	}
	return rows, err
}

// doExtendedQuery sends Bind(+Describe)+Execute+Sync. resultFormats is the
// Bind result-format vector of a named statement (see resultFormatsFor); nil
// asks for binary in every column, as the unnamed statement does, whose columns
// are not known before the Bind.
func (c *pgConn) doExtendedQuery(ctx context.Context, stmtName, query string, args []driver.NamedValue, cachedCols []protocol.ColumnDesc, resultFormats []int16) (driver.Rows, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	if err := c.rowsOpenErr(); err != nil {
		return nil, err
	}
	if len(resultFormats) == 0 {
		resultFormats = binaryResultFormats
	}
	values, formats, encSlot, err := encodeArgs(args)
	if err != nil {
		return nil, err
	}
	defer releaseEncodedArgs(encSlot)
	req := acquirePgRequest()
	req.ctx = ctx
	req.kind = reqExtended
	// With cached column descriptions we drop the server-side Describe
	// round trip (~+3-5% RPS on the MSR1 PG cell).
	//
	// Check is == nil, NOT len == 0: a prepared statement returning
	// zero columns (VALUES (), no-projection) caches as a non-nil
	// zero-length slice; treating that as "no cache" would re-issue
	// Describe every call.
	hasDescribe := cachedCols == nil
	req.extended.HasDescribe = hasDescribe
	if !hasDescribe {
		// Prepare-time Describe returns FormatCode=0 (text) because
		// Postgres doesn't decide the output encoding until Execute,
		// which carries the resultFormats vector. Reflect that vector on
		// the cached column slice, so decode follows what the Bind asked
		// for. Use a shallow copy so the cached slice in stmtCache isn't
		// mutated.
		cols := make([]protocol.ColumnDesc, len(cachedCols))
		copy(cols, cachedCols)
		if len(resultFormats) == 1 {
			// The common case, one code for every column: the loop it always was.
			f := resultFormats[0]
			for i := range cols {
				cols[i].FormatCode = f
			}
		} else {
			for i := range cols {
				cols[i].FormatCode = resultFormatAt(resultFormats, i)
			}
		}
		req.columns = cols
		req.extended.Columns = cols
	}
	// Lazy streaming: colsCh only needed when waitForQueryRows enters
	// the select. Skip the alloc on the sync fast path success branch
	// (re-allocated below before falling through to async wait) and on
	// useDirect (driveDirect never selects on colsCh). See simpleQuery
	// for the detailed rationale.
	if !c.useDirect && c.syncLoop == nil {
		req.colsCh = make(chan struct{})
	}
	// Direct mode drives reads on the caller goroutine; streaming would
	// deadlock. Pin syncMode=true so dispatch never promotes.
	if c.useDirect {
		req.syncMode.Store(true)
	}
	// SkipParse is part of the request's initial state: ExtendedQueryState.Handle
	// reads it on the first message, on the event loop, and a message can reach
	// a request the moment it is queued. Written after the
	// enqueue it raced with that read.
	req.extended.SkipParse = stmtName != ""
	c.enqueue(req)

	// Sync fast path for extended query. See simpleQuery for syncMode rationale.
	if c.syncLoop != nil {
		req.syncMode.Store(true)
		c.writerMu.Lock()
		c.writer.Reset()
		if stmtName == "" {
			protocol.AppendParse(c.writer, "", query, nil)
		}
		protocol.AppendBind(c.writer, "", stmtName, formats, values, resultFormats)
		if hasDescribe {
			protocol.AppendDescribe(c.writer, 'P', "")
		}
		protocol.AppendExecute(c.writer, "", 0)
		protocol.AppendSync(c.writer)
		ok, werr := c.pollSync(c.writer.Bytes())
		if werr != nil {
			if !c.pollFinished(req) {
				c.failReq(req, werr)
				werr = req.failedErr(werr)
				releasePgRequest(req)
				return nil, werr
			}
			// The reply was complete when the poll then read the end of the
			// connection: the result stands, and the closed conn is discarded.
			ok = true
		}
		if ok && req.doneAtom.Load() != 0 {
			select {
			case <-req.doneCh:
			default:
			}
			if req.err != nil {
				if len(req.rows) > 0 {
					c.touch()
					return acquirePGRows(req.columns, req.rows, false, req, req.err), nil
				}
				reqErr := req.err
				releasePgRequest(req)
				return nil, reqErr
			}
			c.touch()
			return acquirePGRows(req.columns, req.rows, false, req, nil), nil
		}
		// Allocate colsCh now so async dispatch can signal streaming
		// promotion, then clear syncMode.
		req.colsCh = make(chan struct{})
		req.syncMode.Store(false)
	} else {
		// Direct-mode extended query. Build the Parse+Bind+[Describe]+
		// Execute+Sync sequence in-place on c.writer to avoid the per-
		// message snapshot copies the Write* helpers return and the
		// joinBytes fusion slice. One owned copy at the end so callers
		// can release writerMu before hitting the wire.
		c.writerMu.Lock()
		c.writer.Reset()
		if stmtName == "" {
			protocol.AppendParse(c.writer, "", query, nil)
		}
		protocol.AppendBind(c.writer, "", stmtName, formats, values, resultFormats)
		if hasDescribe {
			protocol.AppendDescribe(c.writer, 'P', "")
		}
		protocol.AppendExecute(c.writer, "", 0)
		protocol.AppendSync(c.writer)
		buf := c.writer.Bytes()
		pslot := acquirePayloadBuf(len(buf))
		pslot.buf = append(pslot.buf, buf...)
		c.writerMu.Unlock()
		err := c.writeRaw(pslot.buf)
		releasePayloadBuf(pslot)
		if err != nil {
			c.failReq(req, err)
			releasePgRequest(req)
			return nil, err
		}
	}

	return c.waitForQueryRows(ctx, req, false)
}

func (c *pgConn) extendedExec(ctx context.Context, stmtName, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.doExtendedExec(ctx, stmtName, query, args)
	if stmtName != "" && isPreparedStatementNotFound(err) {
		c.stmtCache.remove(query)
		prep, prepErr := c.prepareStatement(ctx, stmtName, query)
		if prepErr != nil {
			return nil, prepErr
		}
		c.stmtCache.put(query, prep)
		if err := ctxEndedErr(ctx); err != nil {
			return nil, err // ended during the re-prepare: the statement is not sent
		}
		result, err = c.doExtendedExec(ctx, stmtName, query, args)
		if err != nil && isCachedPlanChanged(err) {
			c.dropChangedPlan(query, prep)
		}
	}
	return result, err
}

func (c *pgConn) doExtendedExec(ctx context.Context, stmtName, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	if err := c.rowsOpenErr(); err != nil {
		return nil, err
	}
	values, formats, encSlot, err := encodeArgs(args)
	if err != nil {
		return nil, err
	}
	defer releaseEncodedArgs(encSlot)
	req := acquirePgRequest()
	req.ctx = ctx
	req.kind = reqExtended
	// HasDescribe left false (Exec does not request a row description).
	// SkipParse is set before the enqueue, see doExtendedQuery.
	req.extended.SkipParse = stmtName != ""
	c.enqueue(req)

	// Sync fast path for extended exec — build the message using Append
	// variants directly into the writer's buffer, eliminating per-message
	// snapshot + joinBytes allocations. writerMu is held across the
	// WriteAndPoll call so the aliased buffer stays valid.
	if c.syncLoop != nil {
		c.writerMu.Lock()
		c.writer.Reset()
		if stmtName == "" {
			protocol.AppendParse(c.writer, "", query, nil)
		}
		protocol.AppendBind(c.writer, "", stmtName, formats, values, nil)
		protocol.AppendExecute(c.writer, "", 0)
		protocol.AppendSync(c.writer)
		ok, werr := c.pollSync(c.writer.Bytes())
		if werr != nil {
			if !c.pollFinished(req) {
				c.failReq(req, werr)
				werr = req.failedErr(werr)
				releasePgRequest(req)
				return nil, werr
			}
			// The reply was complete when the poll then read the end of the
			// connection: the result stands, and the closed conn is discarded.
			ok = true
		}
		if ok && req.doneAtom.Load() != 0 {
			select {
			case <-req.doneCh:
			default:
			}
			if req.err != nil {
				reqErr := req.err
				releasePgRequest(req)
				return nil, reqErr
			}
			c.touch()
			tagBytes := req.extended.TagBytes()
			n, _ := protocol.RowsAffectedBytes(tagBytes)
			res := newPGResultFromCount(n)
			releasePgRequest(req)
			return res, nil
		}
	} else {
		// Direct-mode extended exec — same in-place Append strategy as
		// doExtendedQuery to eliminate intermediate snapshot allocs.
		c.writerMu.Lock()
		c.writer.Reset()
		if stmtName == "" {
			protocol.AppendParse(c.writer, "", query, nil)
		}
		protocol.AppendBind(c.writer, "", stmtName, formats, values, nil)
		protocol.AppendExecute(c.writer, "", 0)
		protocol.AppendSync(c.writer)
		buf := c.writer.Bytes()
		pslot := acquirePayloadBuf(len(buf))
		pslot.buf = append(pslot.buf, buf...)
		c.writerMu.Unlock()
		err := c.writeRaw(pslot.buf)
		releasePayloadBuf(pslot)
		if err != nil {
			c.failReq(req, err)
			releasePgRequest(req)
			return nil, err
		}
	}
	if err := c.wait(ctx, req); err != nil {
		releasePgRequest(req)
		return nil, err
	}
	c.touch()
	tagBytes := req.extended.TagBytes()
	n, _ := protocol.RowsAffectedBytes(tagBytes)
	res := newPGResultFromCount(n)
	releasePgRequest(req)
	return res, nil
}

// encodeArgs converts a NamedValue list into Bind-ready ([][]byte, []int16).
// encodedArgsSlot holds the paired []byte+int16 slices that encodeArgs
// returns to protocol.AppendBind. Both are sized to the same length, so
// a single pooled struct amortises two allocations per query.
type encodedArgsSlot struct {
	values  [][]byte
	formats []int16
}

var encodedArgsPool = sync.Pool{
	New: func() any {
		return &encodedArgsSlot{
			values:  make([][]byte, 0, 8),
			formats: make([]int16, 0, 8),
		}
	},
}

// releaseEncodedArgs returns slot to the pool. Callers MUST invoke this
// once protocol.AppendBind has consumed values+formats (synchronously,
// inside the write path).
func releaseEncodedArgs(slot *encodedArgsSlot) {
	if slot == nil {
		return
	}
	// Zero []byte references so encoded payloads aren't pinned in the
	// pool.
	for i := range slot.values {
		slot.values[i] = nil
	}
	slot.values = slot.values[:0]
	slot.formats = slot.formats[:0]
	encodedArgsPool.Put(slot)
}

// payloadBufSlot recycles the []byte snapshot of c.writer.Bytes() taken
// on the direct-mode write path. The slab header lives on the heap once
// (in the pool's New); subsequent Get/Put round-trips reuse the same
// *payloadBufSlot pointer so there is no per-call slice-header alloc.
type payloadBufSlot struct {
	buf []byte
}

var payloadBufPool = sync.Pool{
	New: func() any {
		return &payloadBufSlot{buf: make([]byte, 0, 256)}
	},
}

func acquirePayloadBuf(size int) *payloadBufSlot {
	slot := payloadBufPool.Get().(*payloadBufSlot)
	slot.buf = slot.buf[:0]
	if cap(slot.buf) < size {
		slot.buf = make([]byte, 0, size)
	}
	return slot
}

func releasePayloadBuf(slot *payloadBufSlot) {
	if slot == nil {
		return
	}
	slot.buf = slot.buf[:0]
	payloadBufPool.Put(slot)
}

func encodeArgs(args []driver.NamedValue) ([][]byte, []int16, *encodedArgsSlot, error) {
	if len(args) == 0 {
		return nil, nil, nil, nil
	}
	slot := encodedArgsPool.Get().(*encodedArgsSlot)
	if cap(slot.values) < len(args) {
		slot.values = make([][]byte, len(args))
	} else {
		slot.values = slot.values[:len(args)]
	}
	if cap(slot.formats) < len(args) {
		slot.formats = make([]int16, len(args))
	} else {
		slot.formats = slot.formats[:len(args)]
	}
	for i, a := range args {
		b, fmtCode, err := encodeOne(a.Value)
		if err != nil {
			releaseEncodedArgs(slot)
			return nil, nil, nil, fmt.Errorf("celeris-postgres: encode arg %d: %w", i+1, err)
		}
		slot.values[i] = b
		slot.formats[i] = fmtCode
	}
	return slot.values, slot.formats, slot, nil
}

// encodeOne picks a binary encoding for common Go types and falls back to
// text for the rest. PG accepts per-parameter format codes in Bind.
func encodeOne(v any) ([]byte, int16, error) {
	if v == nil {
		return nil, protocol.FormatBinary, nil
	}
	switch x := v.(type) {
	case bool:
		return []byte{boolByte(x)}, protocol.FormatBinary, nil
	case int:
		// Text format so PG coerces to the parameter's actual integer type
		// (int2/int4/int8). Binary requires the exact byte width to match
		// the server-side OID, which we don't know in encodeOne.
		return strconv.AppendInt(nil, int64(x), 10), protocol.FormatText, nil
	case int32:
		return strconv.AppendInt(nil, int64(x), 10), protocol.FormatText, nil
	case int64:
		return strconv.AppendInt(nil, x, 10), protocol.FormatText, nil
	case float32:
		return strconv.AppendFloat(nil, float64(x), 'f', -1, 32), protocol.FormatText, nil
	case float64:
		return strconv.AppendFloat(nil, x, 'f', -1, 64), protocol.FormatText, nil
	case string:
		return []byte(x), protocol.FormatText, nil
	case []byte:
		return x, protocol.FormatBinary, nil
	case time.Time:
		// Text format handles timestamptz, timestamp, and date columns
		// without requiring knowledge of the server-side parameter OID.
		return []byte(x.Format(time.RFC3339Nano)), protocol.FormatText, nil
	default:
		// Reject explicitly. A generic fmt.Sprint fallback silently
		// produces non-PG-literal text for unsupported types (e.g.
		// "{1 2}" for struct values), which the server rejects far
		// from the call site.
		return nil, 0, fmt.Errorf("celeris-postgres: unsupported argument type %T; convert to bool/int64/float64/string/[]byte/time.Time or register a codec", v)
	}
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// -------------------- driver.Conn misc ----------------------------------

// Close releases the conn's FD and (if it owns the event loop) releases it.
//
// FD-close contract: the event loop's UnregisterConn does NOT close the fd;
// the driver owns it. Close is the only path that releases the fd's number
// (closeFDOnce), and it does so last: after its own Terminate write and
// UnregisterConn, which find the conn by number, and after the conn's
// background goroutines, which may still write by number. If the number
// were released earlier, by onClose after a loop teardown or before those
// goroutines are done, the next socket the process opens could take it, and
// these calls would reach that socket and its registration (celeris#859).
//
// A conn that a loop has already torn down (the server hung up) closes
// without an error: the loop answers ErrUnknownFD to the Terminate write and
// to UnregisterConn, and Close does not report it. A loop that was closed as a
// whole answers the Terminate write with ErrLoopClosed before it looks the
// conn up, and Close does report that.
func (c *pgConn) Close() error {
	var firstErr error
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		termBytes := c.buildMessage(func(w *protocol.Writer) []byte {
			w.Reset()
			w.StartMessage(protocol.MsgTerminate)
			w.FinishMessage()
			return append([]byte(nil), w.Bytes()...)
		})
		if c.useDirect {
			if c.tcp != nil {
				_ = c.tcp.SetWriteDeadline(time.Now().Add(time.Second))
				if err := c.writeRawPlain(termBytes); err != nil && firstErr == nil {
					firstErr = err
				}
				if err := c.tcp.Close(); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		} else if c.loop != nil {
			// Both calls are made even when a loop has torn the conn down
			// already (they find the conn by number, and celeris#859 needs
			// them on the conn's own number). The loop then answers
			// ErrUnknownFD to both: that is what teardown looks like, not a
			// failure of Close, so it is not Close's error (celeris#887).
			if err := c.writeRawPlain(termBytes); err != nil && firstErr == nil && !errors.Is(err, ErrUnknownFD) {
				firstErr = err
			}
			if err := c.loop.UnregisterConn(c.fd); err != nil && firstErr == nil && !errors.Is(err, ErrUnknownFD) {
				firstErr = err
			}
		}
		c.failAll(ErrClosed)
		if c.closeLoop != nil {
			c.closeLoop()
		}
	})
	// Join any background goroutines the conn started (none today, see
	// closeWG). Safe outside closeOnce because closeWG.Wait() on a zero
	// WaitGroup returns immediately.
	c.closeWG.Wait()
	// Release the number only now: a background goroutine that lost the
	// race with Close may have written by number until Wait returned.
	if !c.useDirect && c.loop != nil {
		c.closeFDOnce()
	}
	return firstErr
}

// Begin implements driver.Conn.
func (c *pgConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx satisfies driver.ConnBeginTx.
func (c *pgConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.sessionDirty.Store(true)
	sql := buildBeginSQL(opts)
	if err := c.simpleExecNoTag(ctx, sql); err != nil {
		return nil, err
	}
	return &pgTx{conn: c}, nil
}

// buildBeginSQL turns driver.TxOptions into a BEGIN statement that carries
// the isolation level and read-only flag in a single round trip. The
// numeric values match database/sql.IsolationLevel.
func buildBeginSQL(opts driver.TxOptions) string {
	var b strings.Builder
	b.WriteString("BEGIN")
	if opts.ReadOnly {
		b.WriteString(" READ ONLY")
	}
	switch opts.Isolation {
	case 0:
	case 1:
		b.WriteString(" ISOLATION LEVEL READ UNCOMMITTED")
	case 2:
		b.WriteString(" ISOLATION LEVEL READ COMMITTED")
	case 3, 4:
		b.WriteString(" ISOLATION LEVEL REPEATABLE READ")
	case 5, 6, 7, 8:
		b.WriteString(" ISOLATION LEVEL SERIALIZABLE")
	}
	return b.String()
}

// Ping implements driver.Pinger. It issues SELECT 1 via the simple protocol.
func (c *pgConn) Ping(ctx context.Context) error {
	if c.closed.Load() {
		return ErrClosed
	}
	return c.simpleExecNoTag(ctx, "SELECT 1")
}

// ResetSession implements driver.SessionResetter. database/sql calls it before
// it reuses a conn that has been used (not when the conn is returned). It sends
// DISCARD ALL (temp tables dropped, cursors closed, prepared statements
// deallocated, GUC settings reset) only when the session is marked dirty: BeginTx
// marks it, a successful Commit or Rollback clears it, and nothing else does
// (see goceleris/celeris#1409).
//
// A conn that is not idle (its last ReadyForQuery said T or E: a transaction
// left open, or failed) and a conn whose reset fails are not handed to the next
// caller: ResetSession returns an error that matches driver.ErrBadConn (and
// [ErrBadConn]). database/sql closes the conn and retries the acquisition only
// on driver.ErrBadConn, and hands the conn to the caller on any other error.
// ResetSession runs before a statement of the next caller is written, so the
// retry is safe.
//
// Because server-side prepared statements are destroyed by DISCARD ALL, we
// also reset the client-side LRU so later PrepareContext calls re-Parse
// rather than hitting a stale cached name that the server has forgotten.
func (c *pgConn) ResetSession(ctx context.Context) error {
	if c.closed.Load() {
		return fmt.Errorf("%w: %w", driver.ErrBadConn, ErrBadConn)
	}
	if c.inTransaction() {
		// DISCARD ALL would fail inside a transaction block and abort it.
		warnTxDiscarded()
		return fmt.Errorf("%w: %w: connection returned inside a transaction", driver.ErrBadConn, ErrBadConn)
	}
	dirty := c.sessionDirty.Swap(false)
	// Fast path: if the session is clean (only simple queries ran, no
	// transactions, no SET commands), skip the expensive round trip entirely.
	// Prepared statements in the LRU cache are intentionally kept alive — the
	// re-prepare-on-miss code in extendedExec/extendedQuery handles the case
	// where they're unexpectedly dropped (e.g. by a DISCARD ALL after a
	// transaction). This saves ~90µs per conn-return for the common workload.
	if !dirty {
		return nil
	}
	// Session truly dirty (BEGIN, SET, temp tables, etc.) — full reset.
	// Bound the reset to 1s so a stuck server doesn't pin the caller.
	cctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := c.simpleExecNoTag(cctx, "DISCARD ALL"); err != nil {
		return fmt.Errorf("%w: %w: DISCARD ALL: %w", driver.ErrBadConn, ErrBadConn, err)
	}
	c.stmtCache.reset()
	return nil
}

// IsValid implements driver.Validator.
//
// database/sql calls it when a conn is returned, before the conn goes back to
// the idle list: a conn that is closed or in a transaction (see [pgConn.inTransaction]) is
// dropped there and then, so a transaction left open does not sit in the pool
// holding its locks until the next caller. ResetSession checks the same.
func (c *pgConn) IsValid() bool {
	if c.closed.Load() {
		return false
	}
	if c.inTransaction() {
		warnTxDiscarded()
		return false
	}
	return true
}

// Worker satisfies async.Conn.
func (c *pgConn) Worker() int { return c.workerID }

// IsExpired reports whether the conn has exceeded MaxLifetime.
func (c *pgConn) IsExpired(now time.Time) bool {
	if c.maxLifetime <= 0 {
		return false
	}
	return now.Sub(c.createdAt) >= c.maxLifetime
}

// IsIdleTooLong reports whether the conn has been idle longer than MaxIdleTime.
func (c *pgConn) IsIdleTooLong(now time.Time) bool {
	if c.maxIdleTime <= 0 {
		return false
	}
	last := time.Unix(0, c.lastUsedAt.Load())
	return now.Sub(last) >= c.maxIdleTime
}

func (c *pgConn) touch() {
	c.lastUsedAt.Store(time.Now().UnixNano())
}

// Savepoint issues SAVEPOINT <name> on this conn. Reach via sql.Conn.Raw.
// name must match [A-Za-z0-9_]+ — this avoids SQL injection without having
// to parse the PG identifier grammar. If you need a savepoint with other
// characters, issue a raw simple query instead.
func (c *pgConn) Savepoint(ctx context.Context, name string) error {
	return c.savepointCmd(ctx, "SAVEPOINT", name)
}

// ReleaseSavepoint issues RELEASE SAVEPOINT <name>. Same name rules as
// Savepoint.
func (c *pgConn) ReleaseSavepoint(ctx context.Context, name string) error {
	return c.savepointCmd(ctx, "RELEASE SAVEPOINT", name)
}

// RollbackToSavepoint issues ROLLBACK TO SAVEPOINT <name>. Same name rules
// as Savepoint.
func (c *pgConn) RollbackToSavepoint(ctx context.Context, name string) error {
	return c.savepointCmd(ctx, "ROLLBACK TO SAVEPOINT", name)
}

func quoteIdent(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		if r == '"' {
			b.WriteString(`""`)
			continue
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

// joinBytes concatenates byte slices into one owned buffer so callers can
// issue a single loop.Write and avoid per-message kernel round trips.
func joinBytes(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// ServerParam returns a ParameterStatus value reported by the server. Thread-
// safe: guards against concurrent ParameterStatus handling on the event loop.
func (c *pgConn) ServerParam(name string) string {
	c.serverParamsMu.RLock()
	defer c.serverParamsMu.RUnlock()
	if c.serverParams == nil {
		return ""
	}
	return c.serverParams[name]
}

// CheckNamedValue implements driver.NamedValueChecker. Because the conn
// implements it, database/sql does not convert arguments itself, so the
// conversion database/sql would normally do has to happen here: the kinds
// encodeOne handles are passed through untouched (no allocation, no
// reflection), everything else (driver.Valuer, sql.Null*, defined types such
// as "type MyInt int", pointers, int8/int16/uint*) goes through
// driver.DefaultParameterConverter. An argument it cannot convert (a struct,
// a slice, a uint64 with the high bit set) is rejected here with a typed
// error.
func (c *pgConn) CheckNamedValue(nv *driver.NamedValue) error {
	switch nv.Value.(type) {
	case nil, bool, int, int32, int64, float32, float64, string, []byte, time.Time:
		return nil
	}
	v, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	if err != nil {
		return err
	}
	nv.Value = v
	return nil
}

// copyFrom streams rows from src into tableName(columns) via COPY FROM STDIN.
// It returns the row count parsed from the server's CommandComplete tag.
//
// Contract with the event loop:
//   - We enqueue a reqCopyIn request and send the simple-query that starts
//     COPY. The server replies CopyInResponse (triggering copyReady) or
//     ErrorResponse + ReadyForQuery (triggering doneCh).
//   - We select on copyReady / doneCh / ctx.Done. Once copyReady fires, we
//     stream CopyData frames through loop.Write, then send CopyDone (or
//     CopyFail on iteration error) and wait for doneCh.
//   - Any write error aborts the copy; we attempt CopyFail so the server's
//     FSM can recover. If CopyFail itself fails, the conn is effectively
//     dead and the pool will discard it on the next use.
func (c *pgConn) copyFrom(ctx context.Context, tableName string, columns []string, src CopyFromSource) (int64, error) {
	if c.closed.Load() {
		return 0, ErrClosed
	}
	if err := c.rowsOpenErr(); err != nil {
		return 0, err
	}
	if tableName == "" {
		return 0, errors.New("celeris-postgres: CopyFrom requires a table name")
	}
	if c.useDirect {
		// Direct mode has no event-loop goroutine driving onRecv for us.
		// Spawn a short-lived reader that pumps tcp.Read -> onRecv for
		// the lifetime of this copy. copyReady/doneCh fire from the
		// reader's onRecv calls; the caller goroutine remains the sole
		// writer of CopyData frames (tcp.Write is safe alongside
		// concurrent tcp.Read on a different goroutine).
		stop := c.startDirectReader()
		defer stop()
	}
	query := buildCopyFromQuery(tableName, columns)
	req := &pgRequest{
		ctx:       ctx,
		kind:      reqCopyIn,
		copyIn:    &protocol.CopyInState{},
		doneCh:    make(chan struct{}),
		copyReady: make(chan struct{}),
	}
	c.enqueue(req)
	payload := c.buildMessage(func(w *protocol.Writer) []byte { return protocol.WriteQuery(w, query) })
	if err := c.writeRaw(payload); err != nil {
		c.failReq(req, err)
		return 0, req.failedErr(err)
	}
	// Wait for CopyInResponse before streaming.
	select {
	case <-req.copyReady:
	case <-req.doneCh:
		// Server errored before CopyInResponse — surface the error.
		if req.err != nil {
			return 0, req.err
		}
		return 0, errors.New("celeris-postgres: COPY FROM ended before CopyInResponse")
	case <-ctx.Done():
		// The context ended while the call waited for the CopyInResponse (which
		// may even have arrived: with both ready, select can take ctx). A CancelRequest
		// is no way out: the statement may not be running yet, and when it
		// starts after the cancel was dropped the server waits in COPY IN for
		// data that this call, which is returning, will never send; nothing then
		// completes req and a wait for doneCh never ends (the conn and its
		// pool slot wedged for good). The state of the session is unknown, so
		// the conn is closed, not reused: failAll marks it closed and completes
		// req, and Pool.release discards it (the server leaves COPY IN when the
		// socket closes) and the pool dials a replacement.
		c.failAll(errCopyCancelled)
		return 0, ctx.Err()
	}

	// Stream rows. We reuse a scratch buffer per call to hold each encoded
	// row so we don't allocate a fresh slice in the hot loop. Each CopyData
	// wrapper still allocates a small framed-message copy (WriteCopyData).
	// awaitDoneBounded waits for req.doneCh with a 30s ceiling — a
	// dead reader goroutine in direct mode would otherwise wedge
	// the caller forever.
	awaitDoneBounded := func() {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		select {
		case <-req.doneCh:
		case <-timer.C:
			c.failAll(errors.New("celeris-postgres: COPY cleanup wait timeout"))
		}
	}
	var rowBuf []byte
	done := ctx.Done() // nil for a context that can never end: the check below is then free
	for src.Next() {
		select {
		case <-done:
			// The context ended while the rows were being sent: a source that
			// goes on (or has no end) must not keep the call running. CopyFail ends
			// the COPY on the server, which answers with an error and
			// ReadyForQuery, so the conn is left clean.
			_ = c.sendCopyFail("context ended")
			awaitDoneBounded()
			return 0, ctx.Err()
		default:
		}
		vals, verr := src.Values()
		if verr != nil {
			_ = c.sendCopyFail(verr.Error())
			awaitDoneBounded()
			return 0, verr
		}
		rowBuf = encodeTextRow(rowBuf[:0], vals)
		frame := c.buildMessage(func(w *protocol.Writer) []byte { return protocol.WriteCopyData(w, rowBuf) })
		if werr := c.writeRaw(frame); werr != nil {
			_ = c.sendCopyFail(werr.Error())
			awaitDoneBounded()
			return 0, req.failedErr(werr)
		}
	}
	if serr := src.Err(); serr != nil {
		_ = c.sendCopyFail(serr.Error())
		awaitDoneBounded()
		return 0, serr
	}

	// End with CopyDone. The server then sends CommandComplete + ReadyForQuery
	// which closes req.doneCh.
	doneFrame := c.buildMessage(func(w *protocol.Writer) []byte { return protocol.WriteCopyDone(w) })
	if werr := c.writeRaw(doneFrame); werr != nil {
		awaitDoneBounded()
		return 0, req.failedErr(werr)
	}
	if c.useDirect {
		// Direct mode: the background reader goroutine drives onRecv
		// which fires doneCh. c.wait would spawn a second tcp reader —
		// bad. Handle ctx cancellation explicitly: send CancelRequest
		// and wait bounded for the server's Error+RFQ to complete
		// req. Without this, a canceled COPY leaves req in the pending
		// queue and desynchronizes the wire on the next query (#241).
		if err := c.awaitDirectWithCancel(ctx, req); err != nil {
			return 0, err
		}
	} else {
		if err := c.wait(ctx, req); err != nil {
			return 0, err
		}
	}
	c.touch()
	n, _ := protocol.RowsAffected(req.tag)
	return n, nil
}

// awaitDirectWithCancel waits for req.doneCh in direct mode, with
// proper ctx.Done handling: CancelRequest + bounded wait for the
// server's Error+RFQ to drain the pipeline. On timeout, fails the
// whole conn so the pool discards it — avoids leaving an orphaned
// request in the pending queue.
func (c *pgConn) awaitDirectWithCancel(ctx context.Context, req *pgRequest) error {
	// A request that is done wins over a context that has ended: select picks at
	// random when both are ready, and a COPY that completed would be reported as
	// cancelled (with a CancelRequest sent for a statement that is over).
	select {
	case <-req.doneCh:
		return req.err
	default:
	}
	select {
	case <-req.doneCh:
		return req.err
	case <-ctx.Done():
		select {
		case <-req.doneCh:
			return req.err
		default:
		}
		if !c.cancelRunning() {
			return ctx.Err()
		}
		// Wait for the reader goroutine to observe Error+RFQ and
		// complete req. Bounded so a wedged server can't pin the
		// caller forever.
		drainTimer := time.NewTimer(30 * time.Second)
		defer drainTimer.Stop()
		select {
		case <-req.doneCh:
			return ctx.Err()
		case <-drainTimer.C:
			c.failAll(errors.New("celeris-postgres: cancel timeout draining direct-mode req"))
			return ctx.Err()
		}
	}
}

// sendCopyFail writes a CopyFail frame; errors from the write are advisory —
// the caller is already unwinding an error path.
func (c *pgConn) sendCopyFail(reason string) error {
	frame := c.buildMessage(func(w *protocol.Writer) []byte { return protocol.WriteCopyFail(w, reason) })
	return c.writeRaw(frame)
}

// copyTo issues COPY (<query>) TO STDOUT and invokes dest for every row.
// Each row slice is freshly allocated (not aliased) so dest may retain it.
func (c *pgConn) copyTo(ctx context.Context, query string, dest func(row []byte) error) error {
	if c.closed.Load() {
		return ErrClosed
	}
	if err := c.rowsOpenErr(); err != nil {
		return err
	}
	if dest == nil {
		return errors.New("celeris-postgres: CopyTo requires a non-nil dest")
	}
	if c.useDirect {
		stop := c.startDirectReader()
		defer stop()
	}
	req := &pgRequest{
		ctx:       ctx,
		kind:      reqCopyOut,
		copyOut:   &protocol.CopyOutState{},
		doneCh:    make(chan struct{}),
		onCopyRow: dest,
	}
	c.enqueue(req)
	payload := c.buildMessage(func(w *protocol.Writer) []byte { return protocol.WriteQuery(w, query) })
	if err := c.writeRaw(payload); err != nil {
		c.failReq(req, err)
		return req.failedErr(err)
	}
	if c.useDirect {
		// See awaitDirectWithCancel contract: CancelRequest + bounded
		// drain so ctx.Done doesn't leave req orphaned (#241).
		if err := c.awaitDirectWithCancel(ctx, req); err != nil {
			return err
		}
	} else {
		if err := c.wait(ctx, req); err != nil {
			return err
		}
	}
	c.touch()
	return nil
}

// buildCopyFromQuery assembles a COPY ... FROM STDIN statement. Column names
// and the table name are quoted to protect against injection via identifiers
// that happen to contain quote characters.
func buildCopyFromQuery(table string, columns []string) string {
	var b strings.Builder
	b.WriteString("COPY ")
	b.WriteString(quoteIdent(table))
	if len(columns) > 0 {
		b.WriteString(" (")
		for i, col := range columns {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(quoteIdent(col))
		}
		b.WriteByte(')')
	}
	b.WriteString(" FROM STDIN WITH (FORMAT text)")
	return b.String()
}

// Savepoint issues SAVEPOINT <name> on this conn. Reach via sql.Conn.Raw.
func (c *pgConn) savepointCmd(ctx context.Context, verb, name string) error {
	if err := validateSavepointName(name); err != nil {
		return err
	}
	return c.simpleExecNoTag(ctx, verb+" "+name)
}

// validateSavepointName rejects names containing characters outside
// [A-Za-z0-9_]. This is the conservative superset of identifiers that need
// no quoting; anything outside is a likely SQL-injection attempt.
func validateSavepointName(name string) error {
	if name == "" {
		return errors.New("celeris-postgres: savepoint name is empty")
	}
	for _, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
		if !ok {
			return fmt.Errorf("celeris-postgres: invalid savepoint name %q", name)
		}
	}
	return nil
}

// Compile-time interface assertions.
var (
	_ driver.Conn               = (*pgConn)(nil)
	_ driver.ConnBeginTx        = (*pgConn)(nil)
	_ driver.ConnPrepareContext = (*pgConn)(nil)
	_ driver.QueryerContext     = (*pgConn)(nil)
	_ driver.ExecerContext      = (*pgConn)(nil)
	_ driver.Pinger             = (*pgConn)(nil)
	_ driver.SessionResetter    = (*pgConn)(nil)
	_ driver.Validator          = (*pgConn)(nil)
	_ driver.NamedValueChecker  = (*pgConn)(nil)
	_ async.Conn                = (*pgConn)(nil)
)

// binaryResultFormats is the Bind result-format vector that asks for binary in
// every column: one code applies to all of them, so it is right for any column
// count, zero included. It is shared and never written to.
var binaryResultFormats = []int16{protocol.FormatBinary}

// resultFormatsFor returns the result-format vector of a prepared statement with
// the described columns cols. A column whose type is a listed binary-only type
// (see binaryOnlyTypes) with no binary decoder is asked for in text: the server's
// own text output is the value, where its binary form is wire bytes that only a
// decoder reads. Every other column is asked for in binary. The result is the
// shared single-code binary vector when no column needs text, which is what Bind
// has always sent; otherwise one code per column. It runs once when a statement
// is prepared (see prepareStatement), never per execution.
//
// The type registry decides, so a codec registered with RegisterType for a
// listed OID that has a binary decoder keeps the column in binary. A type that
// is not listed (an enum, a composite, a user-defined or extension type) stays
// in binary, as before.
func resultFormatsFor(cols []protocol.ColumnDesc) []int16 {
	var out []int16
	for i := range cols {
		if !needsTextResult(cols[i].TypeOID) {
			continue
		}
		if out == nil {
			out = make([]int16, len(cols))
			for j := range out {
				out[j] = protocol.FormatBinary
			}
		}
		out[i] = protocol.FormatText
	}
	if out == nil {
		return binaryResultFormats
	}
	return out
}

// resultFormatAt is the format of column i under the Bind result-format vector
// formats: one code applies to every column, otherwise codes are per column.
func resultFormatAt(formats []int16, i int) int16 {
	if len(formats) == 1 {
		return formats[0]
	}
	if i < len(formats) {
		return formats[i]
	}
	return protocol.FormatBinary
}

// needsTextResult reports whether a column of type oid is asked for in text: a
// listed binary-only type that has no binary decoder in the registry.
func needsTextResult(oid uint32) bool {
	if _, listed := binaryOnlyTypes[oid]; !listed {
		return false
	}
	c := protocol.LookupOID(oid)
	return c == nil || c.DecodeBinary == nil
}
