package websocket

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/goceleris/celeris/internal/safefmt"
)

// HubPolicy controls what the [Hub] does with a [Conn] whose
// [Conn.WritePreparedMessage] failed during a Broadcast.
type HubPolicy uint8

const (
	// HubPolicyDrop skips the Conn for this message but keeps it
	// registered. Use when transient errors are expected (slow networks
	// where retries from a higher layer make sense).
	HubPolicyDrop HubPolicy = iota

	// HubPolicyRemove unregisters the Conn from the Hub without closing
	// it. The connection's lifecycle stays with whoever owns the Conn.
	HubPolicyRemove

	// HubPolicyClose unregisters the Conn AND closes the underlying
	// connection. Default — matches the implicit behavior of the
	// hand-rolled hub patterns this type replaces.
	HubPolicyClose
)

// HubConfig tunes a [Hub]. All fields are optional.
type HubConfig struct {
	// OnSlowConn is consulted whenever Broadcast/BroadcastPrepared/
	// BroadcastFilter fails to deliver a message to a specific Conn.
	// The error is the underlying [Conn.WritePreparedMessage] error
	// (commonly [ErrWriteClosed], [ErrWriteTimeout], or a wrapped I/O
	// error). When nil, [HubPolicyClose] is used.
	OnSlowConn func(c *Conn, err error) HubPolicy

	// MaxConcurrency caps the number of in-flight per-Conn writes
	// during a Broadcast. Zero means [DefaultHubConcurrency] —
	// runtime.GOMAXPROCS(0)*4 — which keeps goroutine pressure
	// bounded on very-large fan-outs while still leaving slow conns
	// non-blocking for the rest. Set to a negative value to opt OUT
	// (true unbounded: one write per Conn at once) for benchmarks; set
	// to a positive integer to override the default.
	//
	// A write that blocks occupies one of the MaxConcurrency slots and
	// never delays the writes to the other Conns, while a slot is free.
	// On a large hub the slots are worker goroutines, each taking the next
	// Conn when it finishes one; on a small hub each Conn is written by a
	// goroutine of its own. Either way the writes run on goroutines
	// started by the broadcast, never on the one that called it, and at
	// most MaxConcurrency of them run at once.
	MaxConcurrency int
}

// DefaultHubConcurrency is used when [HubConfig.MaxConcurrency] is
// zero. Sized at GOMAXPROCS*4 — enough headroom that fast-cohort
// dispatches (where a slow conn is rare) never queue, while bounding
// peak goroutine count under burst load to a small multiple of CPU
// cores.
func DefaultHubConcurrency() int { return runtime.GOMAXPROCS(0) * 4 }

// Hub is the connection-set abstraction for WebSocket fan-out: register
// connections, broadcast to all (or a filtered subset), unregister on
// disconnect. Uses [PreparedMessage] under the hood so the wire frame
// is built once per Broadcast regardless of the Conn count.
//
// The internal mutex is an [sync.RWMutex]. Register / unregister / Close
// take the write lock; broadcasts only take the read lock for the
// snapshot, so register-while-broadcast does not serialise. Per-Conn
// writes happen outside the lock.
//
// Safe for concurrent use from any number of publishers and from any
// number of Register / unregister call sites.
type Hub struct {
	cfg    HubConfig
	mu     sync.RWMutex
	conns  map[*Conn]struct{}
	closed bool
	// inflight counts in-flight Broadcast / BroadcastPrepared /
	// BroadcastFilter calls so Close can wait for them to drain. The
	// counter is incremented under RLock at snapshot time and
	// decremented when dispatch returns.
	inflight sync.WaitGroup
}

// NewHub constructs a Hub with the given config.
func NewHub(cfg HubConfig) *Hub {
	return &Hub{
		cfg:   cfg,
		conns: make(map[*Conn]struct{}),
	}
}

// Register adds c to the Hub. Returns an unregister function the caller
// MUST defer; calling it twice is safe. Registering a Conn on a Hub
// that has been Close()'d is a no-op — the returned unregister is also
// a no-op.
func (h *Hub) Register(c *Conn) func() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return func() {}
	}
	h.conns[c] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.conns, c)
			h.mu.Unlock()
		})
	}
}

// Len reports the current number of registered Conns.
func (h *Hub) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.conns)
}

// Broadcast builds a [PreparedMessage] from messageType+data and
// dispatches it to every registered Conn. Returns the count of Conns
// the message reached and the first per-Conn error encountered (if any
// — failures are routed through [HubConfig.OnSlowConn]).
//
// Broadcast returns when every write has returned, so no write is still
// in flight and the count is final. The writes run concurrently, on up to
// [HubConfig.MaxConcurrency] goroutines that the broadcast starts, and
// [HubConfig.OnSlowConn] is called on those goroutines, concurrently with
// itself. The policies it returns are applied after the last write, on the
// goroutine that called Broadcast: a Conn to remove or close is unregistered,
// and closed, then.
//
// Ordering: each individual Conn's wire writes are serialised by
// Conn's own write semaphore, so a single Broadcast's frame arrives
// at every Conn intact. Across calls to Broadcast there is no
// cross-Conn ordering guarantee — two parallel publishers may
// interleave on different Conns.
func (h *Hub) Broadcast(messageType MessageType, data []byte) (delivered int, err error) {
	pm, err := NewPreparedMessage(messageType, data)
	if err != nil {
		return 0, err
	}
	return h.BroadcastPrepared(pm)
}

// BroadcastPrepared dispatches an already-prepared message — useful in
// dispatch loops where the same payload is published repeatedly.
func (h *Hub) BroadcastPrepared(pm *PreparedMessage) (int, error) {
	snap, ok := h.snapshot()
	if !ok {
		return 0, nil
	}
	defer h.inflight.Done()
	return h.dispatch(snap, pm, nil)
}

// BroadcastFilter sends only to Conns where pred returns true. Common
// for room / channel routing — filter on Conn.Locals without building a
// second Hub.
//
// The membership snapshot happens under the Hub's read lock; pred is
// invoked LOCK-FREE against that snapshot, on the calling goroutine and in
// snapshot order, so it is never called concurrently. Parallel Register / unregister
// calls during dispatch are not observed by this broadcast.
func (h *Hub) BroadcastFilter(messageType MessageType, data []byte, pred func(*Conn) bool) (int, error) {
	if pred == nil {
		return h.Broadcast(messageType, data)
	}
	pm, err := NewPreparedMessage(messageType, data)
	if err != nil {
		return 0, err
	}
	snap, ok := h.snapshot()
	if !ok {
		return 0, nil
	}
	defer h.inflight.Done()
	return h.dispatch(snap, pm, pred)
}

// snapshot copies the current conn set under RLock and registers an
// inflight broadcast with the Hub's WaitGroup. Returns ok=false if the
// Hub is already closed (so the caller skips dispatch and the WaitGroup
// is NOT incremented).
func (h *Hub) snapshot() ([]*Conn, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.closed {
		return nil, false
	}
	h.inflight.Add(1)
	out := make([]*Conn, 0, len(h.conns))
	for c := range h.conns {
		out = append(out, c)
	}
	return out, true
}

// hubWorkersMin is the smallest number of matching Conns for which a
// broadcast uses per-broadcast workers instead of one goroutine per Conn.
// Below it the goroutine-per-Conn form is kept: it starts at most as many
// goroutines as there are Conns, none of them waits behind another, and the
// calling goroutine only starts them. See Hub.dispatch.
const hubWorkersMin = 256

// hubDispatch is the state one broadcast shares between its writers.
type hubDispatch struct {
	h  *Hub
	pm *PreparedMessage

	mu       sync.Mutex
	firstErr error
	toRemove []*Conn
	toClose  []*Conn
}

// writeOne writes pm to c and applies the OnSlowConn policy to a failure. It
// reports whether the write was delivered. A panic in c.WritePreparedMessage
// or in OnSlowConn is recovered here, so the goroutine that called writeOne
// carries on with its next Conn: the panic becomes firstErr (if none is set)
// and c is closed after the broadcast.
//
// A Conn that panics is treated as HubPolicyClose: a Conn or callback that
// panics on this Broadcast is likely to panic on the next, and leaving it
// registered would amplify the failure.
func (d *hubDispatch) writeOne(c *Conn) (delivered bool) {
	defer func() {
		if r := recover(); r != nil {
			delivered = false
			d.mu.Lock()
			if d.firstErr == nil {
				d.firstErr = fmt.Errorf("panic in dispatch goroutine: %s", safefmt.Sprint(r))
			}
			d.toClose = append(d.toClose, c)
			d.mu.Unlock()
		}
	}()
	err := c.WritePreparedMessage(d.pm)
	if err == nil {
		return true
	}
	policy := HubPolicyClose
	if d.h.cfg.OnSlowConn != nil {
		policy = d.h.cfg.OnSlowConn(c, err)
	}
	d.mu.Lock()
	if d.firstErr == nil {
		d.firstErr = err
	}
	switch policy {
	case HubPolicyDrop:
		// keep registered; skip this delivery
	case HubPolicyRemove:
		d.toRemove = append(d.toRemove, c)
	case HubPolicyClose:
		d.toClose = append(d.toClose, c)
	}
	d.mu.Unlock()
	return false
}

// finish applies the removals and closes collected by writeOne. It runs after
// every writer of the broadcast has returned, so the snapshot being iterated
// is never mutated mid-broadcast.
func (d *hubDispatch) finish(delivered int64) (int, error) {
	for _, c := range d.toRemove {
		d.h.unregister(c)
	}
	for _, c := range d.toClose {
		d.h.unregister(c)
		_ = c.Close()
	}
	return int(delivered), d.firstErr
}

// dispatch performs the per-Conn write for snap, to the Conns pred accepts
// (all of them when pred is nil). pred is called on the calling goroutine, in
// snapshot order, never concurrently.
//
// Two forms write the Conns. Both keep a slow Conn from gating the others,
// both run at most MaxConcurrency writes at once and both apply OnSlowConn
// from the writing goroutine:
//
//   - perConn starts one goroutine per Conn. It is used when the snapshot
//     holds fewer than hubWorkersMin Conns, and when MaxConcurrency is
//     negative: for those the broadcast is exactly what it was before the
//     worker form existed, pred included, which is called between the
//     goroutine starts.
//   - workers starts at most MaxConcurrency workers that take the Conns one
//     at a time from a shared cursor. It is used when hubWorkersMin or more
//     Conns match, where one goroutine start per Conn costs more than the
//     workers do. pred is applied to the whole snapshot first.
func (h *Hub) dispatch(snap []*Conn, pm *PreparedMessage, pred func(*Conn) bool) (int, error) {
	d := &hubDispatch{h: h, pm: pm}
	maxConc := h.cfg.MaxConcurrency
	if maxConc == 0 {
		maxConc = DefaultHubConcurrency()
	}
	if maxConc < 0 || len(snap) < hubWorkersMin {
		return d.perConn(snap, pred, maxConc)
	}
	targets := snap
	if pred != nil {
		targets = make([]*Conn, 0, len(snap))
		for _, c := range snap {
			if pred(c) {
				targets = append(targets, c)
			}
		}
	}
	if len(targets) < hubWorkersMin {
		return d.perConn(targets, nil, maxConc)
	}
	return d.workers(targets, maxConc)
}

// perConn writes to every Conn of snap that pred accepts (all when pred is
// nil), each in its own goroutine. A positive maxConc caps the writes in
// flight with a semaphore acquired by the calling goroutine before it starts
// the next one; a Conn whose write blocks therefore holds one slot and
// nothing else. maxConc <= 0 is unbounded.
func (d *hubDispatch) perConn(snap []*Conn, pred func(*Conn) bool, maxConc int) (int, error) {
	var (
		delivered atomic.Int64
		wg        sync.WaitGroup
		sema      chan struct{}
	)
	if maxConc > 0 {
		sema = make(chan struct{}, maxConc)
	}
	for _, c := range snap {
		if pred != nil && !pred(c) {
			continue
		}
		wg.Add(1)
		if sema != nil {
			sema <- struct{}{}
		}
		go func(c *Conn) {
			defer wg.Done()
			if sema != nil {
				defer func() { <-sema }()
			}
			if d.writeOne(c) {
				delivered.Add(1)
			}
		}(c)
	}
	wg.Wait()
	return d.finish(delivered.Load())
}

// workers writes to every Conn in targets with min(maxConc, len(targets))
// worker goroutines. Each takes the next unwritten Conn from a shared atomic
// cursor. The calling goroutine writes nothing: it only waits, so a write or an
// OnSlowConn call that leaves its goroutine with runtime.Goexit (t.FailNow in a
// test's fake Conn) ends a worker and never the caller of Broadcast. A worker
// that is ended that way is replaced by a new one, so the Conns after the one
// that did it are still written, as they are when every Conn has a goroutine
// of its own; the replacement takes over the slot, so the writes in flight
// stay within maxConc. A Conn whose write blocks holds one worker; the cursor
// hands the Conns that worker would have taken to the others. maxConc must be
// positive.
func (d *hubDispatch) workers(targets []*Conn, maxConc int) (int, error) {
	n := len(targets)
	w := min(maxConc, n)
	var (
		next      atomic.Int64
		delivered atomic.Int64
		wg        sync.WaitGroup
	)
	var work func()
	work = func() {
		var mine int64
		finished := false
		defer func() {
			delivered.Add(mine)
			if finished {
				wg.Done()
			} else {
				go work() // Goexit in writeOne: hand the slot to a new worker
			}
		}()
		for {
			i := int(next.Add(1)) - 1
			if i >= n {
				break
			}
			if d.writeOne(targets[i]) {
				mine++
			}
		}
		finished = true
	}
	wg.Add(w)
	for range w {
		go work()
	}
	wg.Wait()
	return d.finish(delivered.Load())
}

func (h *Hub) unregister(c *Conn) {
	h.mu.Lock()
	delete(h.conns, c)
	h.mu.Unlock()
}

// Close unregisters every Conn and force-closes the underlying
// connection (via [Conn.Close], NOT via [HubConfig.OnSlowConn] —
// shutdown is unconditional). Blocks subsequent Register calls.
// Idempotent.
//
// Ordering guarantee: any in-flight Broadcast / BroadcastPrepared /
// BroadcastFilter that already snapshotted the conn set runs to
// completion before Close returns. Subsequent broadcasts return
// (delivered=0, err=nil) without dispatching. This makes Close safe to
// call from a shutdown path that needs to know "no more wire writes
// will happen after this returns".
//
// Concurrency: per-Conn Close calls fan out under the same
// [HubConfig.MaxConcurrency] cap that gates Broadcast (default
// [DefaultHubConcurrency], i.e. GOMAXPROCS*4; negative opts out).
// The semaphore is acquired INSIDE each goroutine, so the fan-out
// always spawns N goroutines that then queue on the sema. The
// alternative — outside-goroutine acquire — would gate spawn on the
// slowest Close, costing the same wall-clock for the *common* case
// (every Close returns) but letting a single hung Conn.Close stall
// the entire spawn loop. Inside-acquire trades a goroutine-burst
// (up to len(conns) parked on the sema) for resilience to a hung
// Close — Hub.Close still returns once every per-Conn Close returns,
// without serialising the rest of the fan-out behind it.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	conns := make([]*Conn, 0, len(h.conns))
	for c := range h.conns {
		conns = append(conns, c)
	}
	h.conns = map[*Conn]struct{}{}
	h.mu.Unlock()
	// Wait for any broadcast that already snapshotted the conn set to
	// finish dispatching before we close the conns out from under it.
	h.inflight.Wait()
	// Fan out the per-conn Close calls. With the same MaxConcurrency
	// budget as Broadcast (default GOMAXPROCS*4; negative opts out),
	// 10k conns close in parallel rather than 10k sequential calls.
	//
	// Sema acquire is INSIDE the goroutine — unlike dispatch — because
	// Conn.Close has no inherent timeout. If a Conn.Close hung, an
	// outside-goroutine sema acquire on a low MaxConcurrency would
	// freeze the loop and Hub.Close would never return. Inside-the-
	// goroutine sema acquire trades a small goroutine-burst (up to
	// len(conns) goroutines blocked on sema) for the deadlock
	// guarantee — Hub.Close always returns once every Close returns.
	var sema chan struct{}
	maxConc := h.cfg.MaxConcurrency
	if maxConc == 0 {
		maxConc = DefaultHubConcurrency()
	}
	if maxConc > 0 {
		sema = make(chan struct{}, maxConc)
	}
	var wg sync.WaitGroup
	wg.Add(len(conns))
	for _, c := range conns {
		go func(c *Conn) {
			defer wg.Done()
			if sema != nil {
				sema <- struct{}{}
				defer func() { <-sema }()
			}
			_ = c.Close()
		}(c)
	}
	wg.Wait()
}
