package websocket

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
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
	// (true unbounded) for benchmarks; set to a positive integer to
	// override the default.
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
	// workers selects the per-broadcast worker dispatch (dispatchWorkers)
	// instead of one goroutine per Conn. EXPERIMENT ONLY: it is read once
	// per Hub in NewHub from CELERIS_WS_HUB_WORKERS=1 and is false, which
	// keeps dispatch as it was, when the variable is unset or anything else.
	workers bool
}

// NewHub constructs a Hub with the given config.
func NewHub(cfg HubConfig) *Hub {
	return &Hub{
		cfg:   cfg,
		conns: make(map[*Conn]struct{}),
		// EXPERIMENT ONLY switch, see Hub.workers.
		workers: os.Getenv("CELERIS_WS_HUB_WORKERS") == "1",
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
// invoked LOCK-FREE against that snapshot. Parallel Register / unregister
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

// dispatch performs the per-Conn write for snap. Each conn's write
// runs in its own goroutine so a slow conn cannot gate the rest;
// MaxConcurrency, if positive, caps goroutine pressure via a semaphore.
// Removals/closes triggered by OnSlowConn are deferred until after the
// broadcast so the snapshot we are iterating is not mutated mid-loop.
func (h *Hub) dispatch(snap []*Conn, pm *PreparedMessage, pred func(*Conn) bool) (int, error) {
	if h.workers {
		return h.dispatchWorkers(snap, pm, pred)
	}
	var (
		delivered atomic.Int64
		mu        sync.Mutex
		firstErr  error
		toRemove  []*Conn
		toClose   []*Conn
	)

	// Concurrency cap: 0 ⇒ DefaultHubConcurrency (GOMAXPROCS*4);
	// negative ⇒ unbounded (one goroutine per matching conn). The
	// default keeps peak goroutine count bounded on a 10K-conn fan-
	// out without hurting the small-N case (the semaphore is unused
	// when concurrent dispatches stay below the cap).
	var sema chan struct{}
	maxConc := h.cfg.MaxConcurrency
	if maxConc == 0 {
		maxConc = DefaultHubConcurrency()
	}
	if maxConc > 0 {
		sema = make(chan struct{}, maxConc)
	}

	var wg sync.WaitGroup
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
			// Recover from panics in c.WritePreparedMessage or in the
			// user's OnSlowConn callback. Without this, one bad
			// callback brings down the entire process — every other
			// in-flight broadcast goroutine takes the panic with it.
			defer func() {
				if r := recover(); r != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("panic in dispatch goroutine: %v", r)
					}
					// Treat a panicking conn as Close-policy: a Conn
					// or callback that panics on this Broadcast is
					// likely to panic on the next, and leaving it
					// registered would amplify the failure. The
					// recover already swallowed the panic so the
					// goroutine exits cleanly via wg.Done.
					toClose = append(toClose, c)
					mu.Unlock()
				}
			}()
			err := c.WritePreparedMessage(pm)
			if err == nil {
				delivered.Add(1)
				return
			}
			policy := HubPolicyClose
			if h.cfg.OnSlowConn != nil {
				policy = h.cfg.OnSlowConn(c, err)
			}
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			switch policy {
			case HubPolicyDrop:
				// keep registered; skip this delivery
			case HubPolicyRemove:
				toRemove = append(toRemove, c)
			case HubPolicyClose:
				toClose = append(toClose, c)
			}
			mu.Unlock()
		}(c)
	}
	wg.Wait()

	for _, c := range toRemove {
		h.unregister(c)
	}
	for _, c := range toClose {
		h.unregister(c)
		_ = c.Close()
	}
	return int(delivered.Load()), firstErr
}

// hubInlineMax is the largest number of matching Conns a broadcast writes to
// on the calling goroutine, without starting any worker.
const hubInlineMax = 8

// hubDispatch is the state one broadcast shares between its workers.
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
// and c is closed after the broadcast, exactly as dispatch does.
func (d *hubDispatch) writeOne(c *Conn) (delivered bool) {
	defer func() {
		if r := recover(); r != nil {
			delivered = false
			d.mu.Lock()
			if d.firstErr == nil {
				d.firstErr = fmt.Errorf("panic in dispatch goroutine: %v", r)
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

// dispatchWorkers is dispatch with a fixed set of workers per broadcast in
// place of one goroutine per Conn and a semaphore channel.
//
// pred is evaluated here, on the calling goroutine and in snapshot order,
// exactly as dispatch does, so it is never called concurrently. The matching
// Conns are then taken one at a time from a shared atomic cursor by
// min(W, matching) workers, W being MaxConcurrency (0 = DefaultHubConcurrency,
// negative = one worker per matching Conn). The caller is one of the workers,
// so a broadcast starts W-1 goroutines. At most hubInlineMax matching Conns
// are written on the caller with no goroutine at all.
//
// A Conn whose write blocks holds one worker; the cursor hands the Conns that
// worker would have taken to the others. Removals and closes are applied
// after every worker is done, as in dispatch.
func (h *Hub) dispatchWorkers(snap []*Conn, pm *PreparedMessage, pred func(*Conn) bool) (int, error) {
	targets := snap
	if pred != nil {
		targets = make([]*Conn, 0, len(snap))
		for _, c := range snap {
			if pred(c) {
				targets = append(targets, c)
			}
		}
	}
	n := len(targets)
	d := &hubDispatch{h: h, pm: pm}

	var delivered int64
	switch {
	case n == 0:
	case n <= hubInlineMax:
		for _, c := range targets {
			if d.writeOne(c) {
				delivered++
			}
		}
	default:
		w := h.cfg.MaxConcurrency
		if w == 0 {
			w = DefaultHubConcurrency()
		}
		if w < 0 || w > n {
			w = n
		}
		var (
			next  atomic.Int64
			total atomic.Int64
			wg    sync.WaitGroup
		)
		work := func() {
			var mine int64
			defer func() { total.Add(mine) }()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					break
				}
				if d.writeOne(targets[i]) {
					mine++
				}
			}
		}
		wg.Add(w - 1)
		for range w - 1 {
			go func() {
				defer wg.Done()
				work()
			}()
		}
		work()
		wg.Wait()
		delivered = total.Load()
	}

	for _, c := range d.toRemove {
		h.unregister(c)
	}
	for _, c := range d.toClose {
		h.unregister(c)
		_ = c.Close()
	}
	return int(delivered), d.firstErr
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
