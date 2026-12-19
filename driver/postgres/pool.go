package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris/driver/internal/async"
	"github.com/goceleris/celeris/driver/internal/eventloop"
	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
	"github.com/goceleris/celeris/internal/engine"
)

// PoolConfig controls the worker-affinity pool returned by Open.
type PoolConfig struct {
	DSN     string
	MaxOpen int
	// MaxIdlePerWorker bounds each worker's idle list (WithMaxIdlePerWorker).
	// A negative value sets no per-worker cap: every open connection may stay
	// idle, on any one worker's list, and the pool still never holds more
	// than MaxOpen connections in all.
	MaxIdlePerWorker   int
	MaxLifetime        time.Duration
	MaxIdleTime        time.Duration
	HealthCheck        time.Duration
	StatementCacheSize int
	Application        string
}

const (
	defaultMaxIdlePerWorker  = 2
	defaultMaxLifetime       = 30 * time.Minute
	defaultMaxIdleTime       = 5 * time.Minute
	defaultHealthCheckPeriod = 30 * time.Second
)

// options is the accumulator for functional options.
type options struct {
	cfg      PoolConfig
	provider engine.EventLoopProvider
	ownsLoop bool
	// hasEngine records whether WithEngine was called with a non-nil
	// provider — independent of whether provider resolution succeeded
	// at Open time (the engine is often not started yet when drivers
	// are wired up). Used to pick the no-yield busy-poll sync path:
	// the handler that calls us will run on the engine's LockOSThread'd
	// worker, so runtime.Gosched would futex-storm.
	hasEngine bool
	// asyncEngine is true when the engine dispatches HTTP handlers async
	// (Config.AsyncHandlers on a supported engine). The handler runs on
	// an unlocked spawned G, so runtime.Gosched is cheap; the yielding
	// sync path is preferred to avoid the busy-spin P-hogging that cuts
	// other handler Gs on the same P off from running.
	asyncEngine bool
	// engine is the server WithEngine was given, kept for its
	// Config.SocketBusyPoll.
	engine ServerProvider
	// maxResultBytes is the result buffer cap WithMaxResultBytes set, and
	// maxResultSet whether it was set (Open refuses a value below 1).
	maxResultBytes int
	maxResultSet   bool
}

// Option configures Open.
type Option func(*options)

// WithEngine routes pool connections through the event loop of a running
// celeris.Server. When unset, Open resolves a standalone loop.
//
// The connections a Pool registers on an event loop take the server's
// Config.SocketBusyPoll as their SO_BUSY_POLL budget (Linux; 0, off, by
// default). In practice that is a Pool opened with a server that does not run
// async handlers and either has not started yet or is on the std engine, which
// has no event loop of its own (the Pool then uses the driver's own loop): a
// Pool without an engine, with a started epoll, io_uring or adaptive server's,
// or with one that runs async handlers (also before it starts), dials through
// Go's netpoll and sets no socket option. The Pool has no busy poll option of
// its own; a [Connector] does ([Connector.WithSocketBusyPoll]).
//
// The driver takes the server's event loop once, when it is opened: open it after
// srv.Addr() is non-nil to share the server's loops; opened earlier it uses the
// driver's own loop for its whole life.
func WithEngine(sp ServerProvider) Option {
	return func(o *options) {
		if sp == nil {
			return
		}
		o.hasEngine = true
		o.engine = sp
		if eventloop.IsAsyncServer(sp) {
			o.asyncEngine = true
		}
		if p := sp.EventLoopProvider(); p != nil {
			o.provider = p
			o.ownsLoop = false
		}
	}
}

// WithMaxOpen sets the total connection cap. Default: NumWorkers * 4. At the
// cap, a call waits for a connection under its context. The server's
// connection limit can hold the pool below the cap: a new connection the server
// refuses with SQLSTATE 53300 while the pool has at least one open makes the
// call wait the same way (see [Pool], "Connection limit of the server"). A
// negative n means no cap; the pool then does not wait, and a refusal is
// returned to the call. A pool meant to wait at the server's limit needs a
// cap; any positive cap makes it wait as described above, and a cap at or under
// the server's connection limit also keeps it from asking for more.
func WithMaxOpen(n int) Option { return func(o *options) { o.cfg.MaxOpen = n } }

// WithMaxIdlePerWorker bounds each worker's idle list. Default (0): the larger
// of ceil(MaxOpen, or its default, / the number of workers) and 2.
// A negative n sets no per-worker cap: every open connection may stay idle,
// on any one worker's list, and the pool still never holds more than MaxOpen
// connections in all.
func WithMaxIdlePerWorker(n int) Option { return func(o *options) { o.cfg.MaxIdlePerWorker = n } }

// WithMaxLifetime sets the max age of a pooled conn. Default: 30m.
func WithMaxLifetime(d time.Duration) Option { return func(o *options) { o.cfg.MaxLifetime = d } }

// WithMaxIdleTime sets the max idle duration. Default: 5m.
func WithMaxIdleTime(d time.Duration) Option { return func(o *options) { o.cfg.MaxIdleTime = d } }

// WithStatementCacheSize sets the per-conn prepared-statement LRU capacity
// (default 256; the statement_cache_size DSN parameter does the same). A
// statement with arguments is prepared on first use and cached by its text. A
// connection that runs more distinct texts than n evicts the least recently
// used one and closes it on the server: a protocol-level Close is sent ahead of
// the query that evicted it, with no extra round trip and no wait. Pass values
// as arguments, not in the SQL text, or size the cache to the number of
// distinct texts: each miss costs a Parse and Describe round trip.
func WithStatementCacheSize(n int) Option { return func(o *options) { o.cfg.StatementCacheSize = n } }

// WithApplication sets the "application_name" startup parameter.
func WithApplication(name string) Option { return func(o *options) { o.cfg.Application = name } }

// WithMaxResultBytes sets the result buffer cap of the Pool's direct-mode
// connections: the most DataRow payload bytes a single statement's result may
// have, as a number of bytes. A direct-mode connection reads a reply whole into
// memory, and a statement whose result is over the cap fails with
// [ErrResultTooBig] (from [Rows.Err], after the rows that fit). The default is
// 64 MiB. The cap bounds memory, so raising it is the caller's explicit choice: n
// must be at least 1, and [Open] returns an error for a smaller value; there is no
// way to turn the cap off. A Pool on the event loop streams its results and has no
// cap, so the option does nothing there. [Connector.WithMaxResultBytes] is the
// same setting for database/sql.
func WithMaxResultBytes(n int) Option {
	return func(o *options) { o.maxResultBytes, o.maxResultSet = n, true }
}

// healthCheckPeriod is the sweep interval Open uses for the value d given to
// [WithHealthCheck]: zero means the default; a negative value is kept, and the
// pool starts no sweep for it.
func healthCheckPeriod(d time.Duration) time.Duration {
	if d == 0 {
		return defaultHealthCheckPeriod
	}
	return d
}

// WithHealthCheck sets the background sweep interval. Zero (the value when the
// option is not given) means the default of 30 s; a negative value disables the
// sweep (and a call waiting at the server's connection limit then notices
// [Pool.Close] within 2 s rather than at once).
func WithHealthCheck(d time.Duration) Option { return func(o *options) { o.cfg.HealthCheck = d } }

// Pool is an alternative to database/sql.DB that keeps connections pinned to
// worker-affinity slots. It is usable from any goroutine but routes idle
// connections back to the worker that created them, so a handler running on
// worker N preferentially acquires conns whose event-loop callbacks land on
// worker N.
//
// # Context
//
// A call whose context ends asks the server to cancel the statement, and
// returns the context's error (on the event loop it can return instead the
// server's answer to the cancel, a *[PGError] with SQLSTATE 57014). It does
// not return at the instant the context ends: it returns when the connection
// is clean again, so that the connection can be reused.
//
// On a connection in direct mode (the mode of a Pool opened without an engine,
// or with one that runs handlers asynchronously) a cancel is noticed after at
// most 2 ms of waiting, plus the platform's timer latency: a read waits at most
// that long before the watch of the context is armed. A statement that
// finishes in that window returns its result (a result that arrived is a
// result). A deadline is not delayed: it is noticed at the deadline. On a
// platform without a non-blocking peek of the socket (Windows) the watch is
// armed when the statement starts and the 2 ms wait does not exist: a cancel
// is noticed at once.
//
// Once the context has ended, the driver sends the cancel request on a
// connection of its own and waits for the server to close it (dial, write and
// that wait take at most one second). It then reads and discards the rest of
// the cancelled statement's reply until the server has finished the statement,
// for at most 30 seconds. If the cancel request is not confirmed within its
// second, or the reply has not ended after the 30 seconds, the connection is
// discarded and the call returns. In the rare case that the cancel reaches the
// server before it has started the statement, the server ignores it, and the
// call waits for the statement to finish or for the 30 second bound, whichever
// comes first.
//
// # Connection limit of the server
//
// The pool opens connections on demand, up to MaxOpen ([WithMaxOpen]); at
// MaxOpen a call waits for a connection to come back, under its context. A new
// connection the server refuses with SQLSTATE 53300 (too_many_connections:
// max_connections reached, "sorry, too many clients already", or a role's or a
// database's CONNECTION LIMIT) is not the call's error while the pool has at
// least one connection open or being opened: the call waits for a pooled
// connection exactly as at MaxOpen, under the same context. A call whose
// context ends while it waits returns at once with an error that starts
// "celeris/pool: acquire blocked and timed out" and matches the context's error
// with errors.Is (and, for the call the server refused, the server's *[PGError]
// with errors.As). The pool then treats the number it has open as its ceiling
// and tries to grow again, one connection at a time: a try that succeeds lets
// the next one go at once, so the pool grows back while the server has room.
// While calls wait at the server's limit, the pool asks the server for a new
// connection after 100 ms and then at intervals that double up to 2 s, so a
// pool held at the limit makes about one refused connection every 2 s, and
// each refusal is a line in the server's log. That holds while the waiting
// calls keep waiting: a call whose context ends while it waits gives its turn
// back and lets the next queued call try once more, so each such call adds one
// refused connection. With no connection open or being
// opened, the server's error is returned to the call at once, as before, with
// one exception: PostgreSQL counts a connection that is still starting against
// the limit, so calls refused at the same moment can all be refused although
// the server has room for one (two first calls on an empty pool, for
// example). When a refusal finds no connection open or being opened while
// another refused call waits on it, that call asks again alone, after 25 ms
// (up to three times, 25, 50 and 100 ms), and the others wait on it: they run
// one after the other on the connection it gets. If the server still refuses,
// every one of them returns its error, about a quarter of a second later than
// a single refused call does. MaxOpen does not change. When the Pool is
// closed, a call waiting at the ceiling returns [ErrPoolClosed], at once while
// the health check runs (the default); with the health check turned off by a
// negative [WithHealthCheck], within 2 s.
//
// PgBouncer refuses a client over its max_client_conn (and over
// max_db_client_connections and max_user_client_connections) with FATAL
// SQLSTATE 08P01, "no more connections allowed (max_client_conn)", not 53300:
// the pool returns that error to the call. Size MaxOpen within PgBouncer's
// client limits; PgBouncer's own pool (default_pool_size) queues clients and
// does not refuse them.
//
// # Session state
//
// Every call (QueryContext, ExecContext, QueryRow, Ping) takes a connection
// from the pool and puts it back. The pool does not reset the session on
// release: session state a call sets persists on the connection and is seen by
// the next caller that gets it. That covers SET and SET ROLE, set_config with
// is_local false, temporary tables, PREPARE, LISTEN and session-level advisory
// locks. The same holds for a *sql.DB opened with this driver: before it reuses
// a connection, ResetSession sends DISCARD ALL only if BeginTx marked the
// session dirty and the driver's own Commit or Rollback did not clear the mark
// (a transaction ended by COMMIT sent as plain SQL, for example), and never for
// a SET, a temporary table or the other state above (tracked in
// goceleris/celeris#1409).
//
// What is reset is a transaction. A connection released while it is in a
// transaction, open or failed (the server's last ReadyForQuery status is T or
// E), is closed and not put back, so the next caller never runs inside it, and
// the server rolls the transaction back. On the Pool, the call that left it open
// returns [ErrTxLeftOpen] (Exec "BEGIN" does, before anything else runs; Query
// returns it from Rows.Close, and QueryRow from Scan when the scan succeeded or found no row (then errors.Is is true for both sql.ErrNoRows and ErrTxLeftOpen); a
// statement that fails returns its own error, unchanged), so a transaction cannot
// be spread over Exec calls by accident: the connection of the BEGIN is gone
// before the next statement. Pool.BeginTx is the way, and its Tx is the Pool's
// only pinned connection (there is no Pool.Conn): BEGIN, COMMIT, savepoints and
// every statement between them run on that one connection. A *sql.DB opened with
// this driver cannot tell a pooled db.Exec("BEGIN") from the same statement on a
// dedicated *sql.Conn, where it is legitimate, so it returns no error: the
// connection is dropped when it is returned, the transaction is rolled back, and
// the statements that followed ran on another connection, each in its own
// transaction. Use db.BeginTx, or db.Conn for statements that must share one
// connection.
//
// To scope a setting to one piece of work, set it inside a Tx with SET LOCAL or
// select set_config(name, value, true): both end with the transaction. A
// *sql.DB offers a dedicated *sql.Conn for work that needs session state; undo
// the state (RESET ALL, DISCARD ALL) before it is closed, or the next user of
// the connection gets it.
type Pool struct {
	inner *async.Pool[*pgConn]

	providerMu  sync.RWMutex
	provider    engine.EventLoopProvider
	ownsLoop    bool
	hasEngine   bool // WithEngine was supplied; handler runs on engine worker
	asyncEngine bool // engine dispatches handlers async; handler is unlocked G

	closed atomic.Bool

	dsn DSN
	cfg PoolConfig
}

// ErrPoolClosed is returned from Pool methods after Close has been called.
var ErrPoolClosed = errors.New("celeris-postgres: pool is closed")

// Open opens a worker-affinity pool. The DSN is parsed once here; connect
// errors surface on the first Acquire.
func Open(dsnStr string, opts ...Option) (*Pool, error) {
	dsn, err := ParseDSN(dsnStr)
	if err != nil {
		return nil, err
	}
	if err := dsn.CheckSSL(); err != nil {
		return nil, err
	}
	o := &options{cfg: PoolConfig{DSN: dsnStr}}
	for _, fn := range opts {
		fn(o)
	}
	if o.maxResultSet {
		if o.maxResultBytes < 1 {
			return nil, fmt.Errorf("celeris-postgres: WithMaxResultBytes(%d): the cap must be at least 1 byte (there is no way to turn it off)", o.maxResultBytes)
		}
		dsn.Options.maxResultBytes = o.maxResultBytes
	}
	if o.cfg.Application != "" {
		if dsn.Params == nil {
			dsn.Params = map[string]string{}
		}
		dsn.Params["application_name"] = o.cfg.Application
	}
	if o.cfg.StatementCacheSize != 0 {
		dsn.Options.StatementCacheSize = o.cfg.StatementCacheSize
	}
	// Pool.Open is the production entry point for application code; default
	// to auto-prepared+cached statements unless the DSN explicitly opted
	// out (auto_cache_statements=false). Mirrors pgx's default behaviour.
	// Lower-level entry points (dialConn, the database/sql DSN-only path
	// via OpenConnector) keep the field unset to preserve raw DSN parse
	// semantics — this opt-in covers the realistic per-conn-pool path.
	if !dsn.Options.autoCacheStatementsExplicit {
		dsn.Options.AutoCacheStatements = true
	}
	// Only a connection registered on an engine's loop is tuned (dialConn);
	// the pool dials through Go's netpoll otherwise, and sets no option.
	dsn.Options.busyPoll = eventloop.BusyPoll(o.engine, 0)
	if o.provider == nil {
		prov, err := eventloop.Resolve(nil)
		if err != nil {
			return nil, err
		}
		o.provider = prov
		o.ownsLoop = true
	}
	nw := o.provider.NumWorkers()
	if nw <= 0 {
		nw = 1
	}
	if o.cfg.MaxOpen == 0 {
		o.cfg.MaxOpen = nw * 4
	}
	if o.cfg.MaxIdlePerWorker == 0 {
		// Size the per-worker idle list so the pool can keep every
		// open conn idle between round-trips. A tight cap like 2
		// causes constant reconnection under parallel load (each
		// release past the cap closes the conn, and the next acquire
		// pays the full dial + SCRAM-SHA-256 handshake + auto-prepare
		// cycle). Default: ceil(MaxOpen / NumWorkers) so the idle
		// list can absorb every released conn without churn. Users
		// with memory-sensitive deployments can still lower via
		// WithMaxIdlePerWorker.
		per := (o.cfg.MaxOpen + nw - 1) / nw
		if per < defaultMaxIdlePerWorker {
			per = defaultMaxIdlePerWorker
		}
		o.cfg.MaxIdlePerWorker = per
	}
	if o.cfg.MaxLifetime == 0 {
		o.cfg.MaxLifetime = defaultMaxLifetime
	}
	if o.cfg.MaxIdleTime == 0 {
		o.cfg.MaxIdleTime = defaultMaxIdleTime
	}
	o.cfg.HealthCheck = healthCheckPeriod(o.cfg.HealthCheck)

	asyncCfg := async.PoolConfig{
		MaxOpen:          o.cfg.MaxOpen,
		MaxIdlePerWorker: o.cfg.MaxIdlePerWorker,
		MaxLifetime:      o.cfg.MaxLifetime,
		MaxIdleTime:      o.cfg.MaxIdleTime,
		HealthCheck:      o.cfg.HealthCheck,
		NumWorkers:       nw,
	}
	p := &Pool{
		provider:    o.provider,
		ownsLoop:    o.ownsLoop,
		hasEngine:   o.hasEngine,
		asyncEngine: o.asyncEngine,
		dsn:         dsn,
		cfg:         o.cfg,
	}
	p.inner = async.NewPool[*pgConn](asyncCfg, p.dial)
	async.WaitAtRefusal(p.inner, isConnLimitRefusal, ErrPoolClosed)
	return p, nil
}

// loopLacksSyncPath reports whether a connection dialled now through prov
// must be dialled direct (dialDirectConn, Go's netpoll) because the caller is a
// handler that runs on the engine's own worker and prov has no synchronous
// round trip for it. It is the one rule that [Pool] and [Connector] share. The
// provider is fixed when the Pool or Connector is built (WithEngine takes the
// server's loops then, or the driver's own loop when the server has not
// started); the rule is evaluated at each dial against that provider's current
// state.
//
// The engine's WorkerLoop(0) (io_uring, epoll, adaptive) does not implement
// syncRoundTripper, and without a sync path the driver's async write plus
// channel wait deadlocks on inline handlers: the engine worker is the
// goroutine executing the handler (LockOSThread'd), so when wait() parks on
// doneCh the M sits idle and never drains the read that carries PostgreSQL's
// reply. The driver's own loop (Linux) does have the sync path; so does no
// provider at all (false: nothing to inspect).
//
// A caller that does not run on an engine worker (no engine, or a handler on
// an unlocked goroutine) decides that before it asks.
func loopLacksSyncPath(prov engine.EventLoopProvider) bool {
	if prov == nil {
		return false
	}
	wl := prov.WorkerLoop(0)
	if wl == nil {
		return false
	}
	_, ok := wl.(syncRoundTripper)
	return !ok
}

func (p *Pool) dial(ctx context.Context, workerID int) (*pgConn, error) {
	// Direct mode when the caller runs on an unlocked G: standalone
	// (no engine) or WithEngine on an engine that dispatches handlers
	// async. In both cases net.Conn.Read parks the G through Go's
	// netpoll — no LockOSThread involvement, so we skip the mini-loop
	// entirely and keep the dispatch model symmetric with memcached.
	directMode := !p.hasEngine || p.asyncEngine

	// Additional case: WithEngine on an engine whose WorkerLoop does NOT
	// implement syncRoundTripper (io_uring, epoll today): see
	// loopLacksSyncPath. Netpoll is M-safe, so direct mode sidesteps the
	// deadlock with no correctness impact.
	if !directMode {
		p.providerMu.RLock()
		prov := p.provider
		p.providerMu.RUnlock()
		if prov == nil {
			return nil, ErrPoolClosed
		}
		directMode = loopLacksSyncPath(prov)
	}

	if directMode {
		c, err := dialDirectConn(ctx, p.dsn)
		if err != nil {
			return nil, err
		}
		c.workerID = workerID
		c.maxLifetime = p.cfg.MaxLifetime
		c.maxIdleTime = p.cfg.MaxIdleTime
		return c, nil
	}

	p.providerMu.RLock()
	prov := p.provider
	p.providerMu.RUnlock()
	if prov == nil {
		return nil, ErrPoolClosed
	}
	c, err := dialConn(ctx, prov, nil, p.dsn, workerID)
	if err != nil {
		return nil, err
	}
	c.maxLifetime = p.cfg.MaxLifetime
	c.maxIdleTime = p.cfg.MaxIdleTime
	// busy-poll only on engines that run handlers inline on a locked
	// worker M. When the engine dispatches handlers async (caller is
	// an unlocked G), runtime.Gosched is cheap — the yielding sync
	// path is preferred since the busy-spin P-hog starves other
	// handler Gs on the same P.
	c.useBusySync(p.hasEngine && !p.asyncEngine)
	return c, nil
}

// Close closes the pool and releases the event loop if it was owned. Safe to
// call concurrently with Acquire — Acquire returns ErrPoolClosed once Close
// has set the closed flag. A call that is waiting for a connection when Close
// runs returns ErrPoolClosed too, and opens no new connection: a call waiting
// at MaxOpen when a connection comes back, a call waiting at the server's
// connection limit at once (within 2 s when a negative [WithHealthCheck] turned
// the health check off). Before v1.6.0 a call queued at MaxOpen opened a new
// connection after Close and ran its query (nothing waited at the server's
// limit then). A call that already holds a connection finishes, and the
// connection is closed when it comes back after Close has returned; one given
// back while Close is still running can stay open in the closed pool's idle
// list with nothing to close it (a race of Release and Close, as before
// v1.6.0).
func (p *Pool) Close() error {
	if !p.closed.CompareAndSwap(false, true) {
		return nil
	}
	err := p.inner.Close()
	p.providerMu.Lock()
	prov := p.provider
	owned := p.ownsLoop
	p.provider = nil
	p.providerMu.Unlock()
	if owned && prov != nil {
		eventloop.Release(prov)
	}
	return err
}

// Stats returns a snapshot of pool occupancy.
func (p *Pool) Stats() PoolStats { return p.inner.Stats() }

// IdleConnWorkers returns the Worker() IDs of every currently-idle connection
// across all worker slots. Same worker ID may appear multiple times when the
// slot holds more than one idle conn. In-use conns do not appear.
//
// Intended for tests and introspection asserting that per-CPU affinity is
// actually honored by the dial path — callers should not use it for load
// balancing decisions.
func (p *Pool) IdleConnWorkers() []int { return p.inner.IdleConnWorkers() }

// workerCtxKey is the unexported key for the worker hint in Context.
type workerCtxKey struct{}

// WithWorker returns ctx with a worker-affinity hint. Pool.Acquire uses the
// hint as the preferred worker index.
//
// The hint is a preference, not a pin. The Pool has one worker slot per event
// loop of the engine it was opened with (len of Stats().PerWorker); a hint
// outside [0, that count) is spread round-robin, and a call whose hinted
// worker has no idle connection takes an idle connection of another worker (or
// dials one), so consecutive calls with the same hint can run on different
// connections. The default number of loops is GOMAXPROCS (see Config.Workers of the
// celeris package), fewer on a big.LITTLE host or under an io_uring memlock
// cap. The Pool's own count, len(Stats().PerWorker), is the number to
// use (the engine's observe.EngineMetrics.Workers is the loops started, summed
// over both sub-engines for the adaptive engine). Code that used GOMAXPROCS as
// the worker count should read it instead.
func WithWorker(ctx context.Context, workerID int) context.Context {
	return context.WithValue(ctx, workerCtxKey{}, workerID)
}

// workerFromCtx returns -1 if no hint is set.
func workerFromCtx(ctx context.Context) int {
	v := ctx.Value(workerCtxKey{})
	if v == nil {
		return -1
	}
	if n, ok := v.(int); ok {
		return n
	}
	return -1
}

// acquire pops (or dials) a conn under ctx's worker hint. Callers must
// Release or Discard the conn.
//
// If the popped idle conn is already closed (e.g. peer closed, health check
// evicted) we discard it and retry, bounded to 5 attempts to avoid unbounded
// recursion / stack overflow in a pathological pool-churn scenario. The
// retry also honors ctx cancellation.
func (p *Pool) acquire(ctx context.Context) (*pgConn, error) {
	if p.closed.Load() {
		return nil, ErrPoolClosed
	}
	hint := workerFromCtx(ctx)
	const maxRetries = 5
	for attempt := 0; attempt < maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p.closed.Load() {
			return nil, ErrPoolClosed
		}
		c, err := p.inner.Acquire(ctx, hint)
		if err != nil {
			return nil, innerAcquireErr(err)
		}
		if !c.closed.Load() {
			return c, nil
		}
		p.inner.Discard(c)
	}
	return nil, errors.New("celeris-postgres: pool could not acquire a healthy conn after retries")
}

// release returns c to its home worker's idle list.
func (p *Pool) release(c *pgConn) { _ = p.releaseChecked(c) }

// releaseChecked is release that reports a conn it had to discard because the
// statement left a transaction open: the server's last ReadyForQuery said T (in
// a transaction) or E (in a failed one). The conn is closed, not put back (the
// server rolls the transaction back, and the next caller never runs inside it),
// and the error is [ErrTxLeftOpen], for the caller of a pool-level call to
// return. A closed conn is discarded without an error.
func (p *Pool) releaseChecked(c *pgConn) error {
	if c.closed.Load() {
		p.inner.Discard(c)
		return nil
	}
	if c.inTransaction() {
		p.inner.Discard(c)
		return ErrTxLeftOpen
	}
	p.inner.Release(c)
	return nil
}

// releaseAfterTxEnd frees the conn of a Tx that Commit or Rollback has ended, and
// the pool slot with it, exactly once. err is what the COMMIT or ROLLBACK returned.
// The conn goes back to the pool only if the driver knows its state: no error, the
// sentinel ErrTxCommitRollback (the reply was read: the server answered COMMIT with
// ROLLBACK), or an error the server reported (an ErrorResponse, which the server
// follows with ReadyForQuery). For those, releaseChecked still discards a conn that
// is closed or whose last ReadyForQuery said a transaction is open or failed (a
// FATAL, which has no ReadyForQuery, leaves the status of BEGIN). Any other error
// (the wire failed, a read or write error, a cancelled wait) leaves the state
// unknown: the conn is closed, not reused, and no ROLLBACK is sent to rescue it.
func (p *Pool) releaseAfterTxEnd(c *pgConn, err error) {
	if err != nil && !errors.Is(err, ErrTxCommitRollback) {
		var pgErr *PGError
		if !errors.As(err, &pgErr) {
			p.inner.Discard(c)
			return
		}
	}
	p.release(c)
}

// QueryContext runs query on an acquired conn, returns a Rows wrapper that
// returns the conn to the pool when closed.
//
// A context that ended before the call, or while the statement was being
// prepared (the Parse + Describe step of a statement the cache has not seen, or
// the re-prepare after the server lost a cached one), ends the call with the
// context's error (on the event loop, now and then the server's answer to the
// cancel, a *[PGError] with SQLSTATE 57014) and the statement is not sent. A
// context that ends after the statement was sent cancels it on the server, but
// the statement may already have run: as with any cancel, an error from the
// context does not say that a write did not commit. A context that ends in the
// instant between that check and the send is the same case.
func (p *Pool) QueryContext(ctx context.Context, query string, args ...any) (*Rows, error) {
	c, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	named, slot := anysToNamed(args)
	drows, err := c.QueryContext(ctx, query, named)
	releaseNamedArgs(slot)
	if err != nil {
		p.release(c)
		return nil, err
	}
	return acquireRows(drows, c, p), nil
}

// ExecContext runs a statement and returns a [Result]. An error does not prove
// that the statement was not applied: see Errors from writes in the package
// documentation.
//
// A statement that succeeds and leaves a transaction open on the connection
// (Exec "BEGIN") returns [ErrTxLeftOpen]: see the Session state section of
// [Pool]. A statement that fails returns its own error, unchanged, as before (a
// connection left in a failed transaction by it is discarded all the same).
//
// A context that ended before the call or while the statement was being
// prepared ends the call with an error and the statement is not sent; one that
// ends after it was sent may still find the statement committed (see
// [Pool.QueryContext]).
func (p *Pool) ExecContext(ctx context.Context, query string, args ...any) (res Result, err error) {
	c, aerr := p.acquire(ctx)
	if aerr != nil {
		return Result{}, aerr
	}
	defer func() {
		// ErrTxLeftOpen only for a statement that succeeded: one that failed
		// returns its own error, as it always did (a duplicate key in
		// "BEGIN; INSERT ...; COMMIT" is a *PGError 23505, not a leftover).
		if rerr := p.releaseChecked(c); rerr != nil && err == nil {
			res = Result{}
			err = rerr
		}
	}()
	named, slot := anysToNamed(args)
	r, err := c.ExecContext(ctx, query, named)
	releaseNamedArgs(slot)
	if err != nil {
		return Result{}, err
	}
	n, _ := r.RowsAffected()
	return Result{rowsAffected: n}, nil
}

// Ping acquires a conn, pings, and returns it.
func (p *Pool) Ping(ctx context.Context) error {
	c, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	defer p.release(c)
	return c.Ping(ctx)
}

// BeginTx acquires a conn, issues BEGIN, and returns a Tx that pins the
// conn until Commit/Rollback.
func (p *Pool) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Tx, error) {
	c, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	var dopts driver.TxOptions
	if opts != nil {
		dopts = driver.TxOptions{ReadOnly: opts.ReadOnly, Isolation: driver.IsolationLevel(opts.Isolation)}
	}
	tx, err := c.BeginTx(ctx, dopts)
	if err != nil {
		p.release(c)
		return nil, err
	}
	return &Tx{inner: tx.(*pgTx), conn: c, pool: p}, nil
}

// namedArgsSlot holds a reusable []driver.NamedValue slab pooled via
// namedArgsPool. The slab header lives on the heap exactly once (when
// the pool's New runs); subsequent Get/Put round-trips reuse the same
// *namedArgsSlot pointer so there is no per-call slice-header alloc.
type namedArgsSlot struct {
	buf []driver.NamedValue
}

var namedArgsPool = sync.Pool{
	New: func() any {
		return &namedArgsSlot{buf: make([]driver.NamedValue, 0, 8)}
	},
}

// anysToNamed converts a variadic ...any arg list into driver.NamedValues.
// On success it returns the slot for releaseNamedArgs to return to the
// pool; for len(args)==0 it returns (nil, nil) so callers can skip the
// release call entirely.
func anysToNamed(args []any) ([]driver.NamedValue, *namedArgsSlot) {
	if len(args) == 0 {
		return nil, nil
	}
	slot := namedArgsPool.Get().(*namedArgsSlot)
	if cap(slot.buf) < len(args) {
		slot.buf = make([]driver.NamedValue, len(args))
	} else {
		slot.buf = slot.buf[:len(args)]
	}
	for i, a := range args {
		slot.buf[i] = driver.NamedValue{Ordinal: i + 1, Value: a}
	}
	return slot.buf, slot
}

// releaseNamedArgs returns the slot to the pool after zeroing the
// backing slots so captured Values are not pinned. A nil slot is a no-op
// (matches the zero-arg fast path).
func releaseNamedArgs(slot *namedArgsSlot) {
	if slot == nil {
		return
	}
	for i := range slot.buf {
		slot.buf[i] = driver.NamedValue{}
	}
	slot.buf = slot.buf[:0]
	namedArgsPool.Put(slot)
}

// acquireRows wraps inner in a fresh *Rows. The wrapper is the pointer the
// caller keeps, so it is never recycled: a caller can hold it after Close (a
// deferred Close plus an explicit one, a Row that was scanned already) and a
// recycled wrapper would be another query's Rows by then. What Close releases
// is what the wrapper points at: the pooled pgRows and request slabs, and the
// conn. The wrapper costs one small allocation per query.
func acquireRows(inner driver.Rows, conn *pgConn, pool *Pool) *Rows {
	return &Rows{inner: inner, conn: conn, pool: pool}
}

// errRowsClosed is what Scan returns after Close.
var errRowsClosed = errors.New("celeris-postgres: Rows are closed")

// Rows is the pool-level rows wrapper. It returns the underlying conn to the
// pool when Close is called. A Rows ends in three ways: [Rows.Close], reading it
// to the end (Next returns false; Close is still needed to free the conn), or an
// error. It does NOT end when the context passed to the call that opened it is
// cancelled or expires: the driver reads that context only until the call has
// returned, so a cancelled Rows must be closed like any other. While a result
// that streams (64 rows or more, not yet fully received) is open on a [Tx],
// the next statement of that Tx returns [ErrRowsOpen]; close the Rows first.
// The iteration API matches database/sql.Rows:
//
//	for rows.Next() {
//	    if err := rows.Scan(&id, &name); err != nil { ... }
//	}
//	if err := rows.Err(); err != nil { ... }
type Rows struct {
	inner driver.Rows
	conn  *pgConn
	pool  *Pool
	// done is set by the first Close (which also drops inner, conn and pool and
	// the raw views below), so a later Close, Next, Scan or Columns is inert.
	done atomic.Bool
	// closemu is held for read by Next, Scan, Columns and Err and for write by Close
	// while it drops the fields below, as database/sql.Rows.closemu: a Close on
	// another goroutine (a watchdog) never recycles the pooled pgRows or releases the
	// conn under a call that is inside them.
	closemu sync.RWMutex

	// current holds the driver.Values decoded by the last successful
	// Next call. Populated only when the inner is NOT *pgRows (i.e.
	// in tests or alternate paths); production path uses rawRow.
	current []driver.Value

	// rawRow / rawCodecs / rawColumns / rawTextFormat short-circuit the
	// slow driver.Value path when inner is *pgRows. rawRow holds a view
	// into the underlying pgRequest slab and is valid until the next
	// Next / Close.
	rawRow        [][]byte
	rawCodecs     []*protocol.TypeCodec
	rawColumns    []protocol.ColumnDesc
	rawTextFormat bool
	rawAvailable  bool

	// iterErr records the first non-EOF error encountered during Next. It
	// survives Close, so for rows.Next() {}; rows.Close(); rows.Err() reports it.
	iterErr error
}

// Columns returns column names, or nil once the Rows is closed.
func (r *Rows) Columns() []string {
	r.closemu.RLock()
	defer r.closemu.RUnlock()
	if r.done.Load() {
		return nil
	}
	return r.inner.Columns()
}

// Close releases resources and returns the conn to the pool. It returns the
// error the result ended with, whether or not iteration read it: the one [Rows.Err]
// reports after a loop that ran to the end (the first Close then returns it as well)
// and the one a caller that stopped after the rows it wanted would otherwise never
// see (database/sql's Row.Scan relies on this). It is a connection lost before the
// result was complete (matches [ErrClosed] and [io.ErrUnexpectedEOF]), a server
// error after some rows, or [ErrResultTooBig]. Before v1.6.0 Close dropped it. A statement that
// left a transaction open on the conn (Query "BEGIN") makes Close return
// [ErrTxLeftOpen] after discarding the conn. A query in which more than one
// statement returned rows fails with an error that says multiple result sets are
// not supported and the server executed the statements; a streamed one delivers
// the first set's rows and then returns that error from [Rows.Err] and from
// Close. Close is idempotent: every call
// after the first returns nil and does nothing (so ErrTxLeftOpen is reported
// once), which makes `defer rows.Close()` next to an explicit Close fine. After
// Close, Next returns false, Scan returns an error and Err keeps the error
// iteration ended with. Close may be called from another goroutine while Next or
// Scan is running (as with database/sql.Rows): it waits for that call, which sees
// the Rows closed on its next use. Next, Scan and Columns themselves are not safe
// to call concurrently with each other. A sql.Scanner must not call any method of
// the same Rows from inside Scan: Close would wait for itself, and Err or Columns
// would take the read lock a second time behind a Close that is waiting for it
// (the same hazard as database/sql).
func (r *Rows) Close() error {
	if !r.done.CompareAndSwap(false, true) {
		return nil
	}
	r.closemu.Lock()
	inner, conn, pool := r.inner, r.conn, r.pool
	// Drop everything that points into released memory: the rawRow view is a slice
	// of the request slab that inner.Close hands back to its pool, and inner is
	// itself pooled.
	r.inner, r.conn, r.pool = nil, nil, nil
	r.current = nil
	r.rawRow, r.rawCodecs, r.rawColumns, r.rawAvailable = nil, nil, nil, false
	r.closemu.Unlock()
	var err error
	if inner != nil {
		err = inner.Close()
	}
	if pool != nil && conn != nil {
		if rerr := pool.releaseChecked(conn); rerr != nil && err == nil {
			err = rerr
		}
	}
	return err
}

// Next advances the cursor to the next row. It returns false when no more
// rows are available or an error occurred. After Next returns false, call
// [Rows.Err] to distinguish normal end-of-data from an error.
//
// Fast path: when inner is *pgRows (the production path), Next captures
// the raw wire bytes + per-column codecs without boxing into
// driver.Value. Scan() then decodes directly into user pointers, saving
// one heap alloc per non-zero-size cell (int64 / time.Time etc. would
// otherwise escape via interface conversion).
func (r *Rows) Next() bool {
	r.closemu.RLock()
	defer r.closemu.RUnlock()
	if r.done.Load() {
		return false
	}
	if pgr, ok := r.inner.(*pgRows); ok {
		row, codecs, cols, textFormat, err := pgr.nextRaw()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				r.iterErr = err
			}
			r.rawAvailable = false
			return false
		}
		r.rawRow = row
		r.rawCodecs = codecs
		r.rawColumns = cols
		r.rawTextFormat = textFormat
		r.rawAvailable = true
		return true
	}
	// Legacy path for non-pgRows inners.
	if r.current == nil {
		r.current = make([]driver.Value, len(r.inner.Columns()))
	}
	for i := range r.current {
		r.current[i] = nil
	}
	if err := r.inner.Next(r.current); err != nil {
		if !errors.Is(err, io.EOF) {
			r.iterErr = err
		}
		return false
	}
	return true
}

// Scan copies the columns from the current row into dest. Each dest
// must be a pointer. On the fast path (inner is *pgRows), Scan decodes
// directly from the wire bytes into dest without ever materialising a
// driver.Value — zero interface{} boxing per cell.
//
// A NULL cell never leaves its dest as it was, so a variable reused across
// rows cannot carry the previous row's value. NULL sets dest to its zero
// value: "" for *string, nil for *[]byte, *json.RawMessage, *any and a
// pointer-to-pointer (**T, which a non-NULL value allocates), 0 for the
// numeric kinds, false for *bool and the zero time.Time for *time.Time. A
// sql.Scanner (sql.NullString, sql.NullInt64, ...) receives Scan(nil) and sets
// Valid=false; scan into one, into *any or into **T when NULL must be told
// apart from a zero value. A dest Scan does not support fails for NULL with
// the same "unsupported scan dest type" error as for any other value.
func (r *Rows) Scan(dest ...any) error {
	r.closemu.RLock()
	defer r.closemu.RUnlock()
	if r.done.Load() {
		return errRowsClosed
	}
	if r.rawAvailable {
		if len(dest) != len(r.rawRow) {
			return fmt.Errorf("celeris-postgres: Scan expected %d dest, got %d", len(r.rawRow), len(dest))
		}
		for i, raw := range r.rawRow {
			var col protocol.ColumnDesc
			var codec *protocol.TypeCodec
			if i < len(r.rawColumns) {
				col = r.rawColumns[i]
			}
			if i < len(r.rawCodecs) {
				codec = r.rawCodecs[i]
			}
			if err := scanRaw(dest[i], raw, codec, col, r.rawTextFormat); err != nil {
				return fmt.Errorf("celeris-postgres: column %d: %w", i, err)
			}
		}
		return nil
	}
	if r.current == nil {
		return errors.New("celeris-postgres: Scan called without a preceding Next")
	}
	if len(dest) != len(r.current) {
		return fmt.Errorf("celeris-postgres: Scan expected %d dest, got %d", len(r.current), len(dest))
	}
	sr, _ := r.inner.(*streamRows)
	for i, v := range r.current {
		if sr != nil && i < len(sr.current) && sr.current[i] != nil && i < len(sr.codecs) && i < len(sr.columns) {
			// A streamed row: infinity into a string is read from the raw cell.
			binaryFmt := !sr.textFormat && sr.columns[i].FormatCode != protocol.FormatText
			if sr.codecs[i] == nil && binaryFmt {
				if err := binaryOnlyGuard(dest[i], sr.codecs[i], sr.columns[i], binaryFmt); err != nil {
					return fmt.Errorf("celeris-postgres: column %d: %w", i, err)
				}
			}
			if sr.codecs[i] != nil && isTimeOID(sr.codecs[i].OID) && rawCellGuard(dest[i], sr.current[i], sr.codecs[i], binaryFmt) {
				continue
			}
			// A *[]byte holds the raw cell of the types that have a binary-to-text
			// decoder, as on the buffered path (scanRaw): the wire bytes in binary
			// format, the server's text in text format. r.current holds the decoded
			// value here (a string, an int64 for oid), in either format. Only these
			// eight types: any other coded type keeps what this path has always
			// given it.
			if d, ok := dest[i].(*[]byte); ok && sr.codecs[i] != nil && isBinaryTextOID(sr.codecs[i].OID) {
				*d = append((*d)[:0:0], sr.current[i]...)
				continue
			}
		}
		if err := scanValue(dest[i], v); err != nil {
			return fmt.Errorf("celeris-postgres: column %d: %w", i, err)
		}
	}
	return nil
}

// Err returns the first non-EOF error encountered during iteration. It is still
// that error after Close. Always check it after the loop: on a direct-mode Pool
// it reports [ErrResultTooBig] (Next just returns false; Close returns it too),
// and a server error that arrives after some rows, or a connection lost before
// the result was complete, is reported here too.
func (r *Rows) Err() error {
	r.closemu.RLock()
	defer r.closemu.RUnlock()
	return r.iterErr
}

// scanRaw decodes wire bytes directly into the caller's pointer without
// allocating an intermediate driver.Value. This is the hot path for
// Rows.Scan when the inner driver is *pgRows; the goal is to eliminate
// the interface{} boxing that forces int64 / time.Time / float64 cells
// to escape to heap. For types this path doesn't cover (sql.Scanner,
// []interface{}, rare PG types), it falls through to the driver.Value
// path via the codec and scanValue so behaviour stays identical.
func scanRaw(dest any, raw []byte, codec *protocol.TypeCodec, col protocol.ColumnDesc, textFormat bool) error {
	// sql.Scanner gets first dibs — users expect Scan(nil) to fire.
	if scanner, ok := dest.(sql.Scanner); ok {
		if raw == nil {
			return scanner.Scan(nil)
		}
		// A sql.NullString or sql.Null[string] is a string: an uncoded binary
		// type is an error as for a *string. Any other Scanner gets the bytes.
		if codec == nil {
			if err := binaryOnlyGuard(dest, codec, col, !textFormat && col.FormatCode != protocol.FormatText); err != nil {
				return err
			}
		}
		v, err := decodeToValue(raw, codec, col, textFormat)
		if err != nil {
			return err
		}
		return scanner.Scan(v)
	}
	if raw == nil {
		// Nil cell — zero the target if it's a common primitive.
		return assignNil(dest)
	}
	binaryFmt := !textFormat && col.FormatCode != protocol.FormatText
	if codec == nil && binaryFmt {
		if err := binaryOnlyGuard(dest, codec, col, binaryFmt); err != nil {
			return err
		}
	}
	// Binary format for known codecs — direct decode into typed pointer.
	if codec != nil && binaryFmt {
		if ok, err := decodeBinaryInto(dest, raw, codec); ok {
			return err
		}
	}
	if codec != nil && !binaryFmt {
		if ok, err := decodeTextInto(dest, raw, codec); ok {
			return err
		}
	}
	// Fallback: go through driver.Value.
	v, err := decodeToValue(raw, codec, col, textFormat)
	if err != nil {
		return err
	}
	// A date, timestamp or timestamptz into a string is RFC3339Nano
	// (as database/sql formats it). Done here, on the raw path, and not in
	// convertAssign: a streamed row scans through convertAssign exactly as in
	// v1.5.11, where a time.Time into *string was fmt's %v form.
	if t, ok := v.(time.Time); ok {
		if d, ok := dest.(*string); ok {
			*d = t.Format(time.RFC3339Nano)
			return nil
		}
	}
	return scanValue(dest, v)
}

// decodeToValue runs the codec's standard decoder and returns the boxed
// driver.Value. Used by scanRaw's fallback paths.
func decodeToValue(raw []byte, codec *protocol.TypeCodec, col protocol.ColumnDesc, textFormat bool) (driver.Value, error) {
	if codec == nil {
		cp := make([]byte, len(raw))
		copy(cp, raw)
		return cp, nil
	}
	if textFormat || col.FormatCode == protocol.FormatText {
		if codec.DecodeText != nil {
			return decodeText(codec, raw)
		}
		cp := make([]byte, len(raw))
		copy(cp, raw)
		return cp, nil
	}
	if codec.DecodeBinary != nil {
		return codec.DecodeBinary(raw)
	}
	if codec.DecodeText != nil {
		return decodeText(codec, raw)
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	return cp, nil
}

// The int64→narrower helpers below are the scan-side counterpart of the
// encoder's "int4 overflow" / "int2 overflow" checks: a value that does not
// fit the destination fails the scan instead of wrapping silently
// (celeris#502). Each returns the zero value with the error so callers can
// leave the destination untouched.

func int64ToInt(n int64) (int, error) {
	if n < math.MinInt || n > math.MaxInt {
		return 0, fmt.Errorf("celeris-postgres: scan: value %d out of range for int", n)
	}
	return int(n), nil
}

func int64ToInt32(n int64) (int32, error) {
	if n < math.MinInt32 || n > math.MaxInt32 {
		return 0, fmt.Errorf("celeris-postgres: scan: value %d out of range for int32", n)
	}
	return int32(n), nil
}

func int64ToInt16(n int64) (int16, error) {
	if n < math.MinInt16 || n > math.MaxInt16 {
		return 0, fmt.Errorf("celeris-postgres: scan: value %d out of range for int16", n)
	}
	return int16(n), nil
}

func int64ToUint32(n int64) (uint32, error) {
	if n < 0 || n > math.MaxUint32 {
		return 0, fmt.Errorf("celeris-postgres: scan: value %d out of range for uint32", n)
	}
	return uint32(n), nil
}

// binaryFormIsValue reports whether a column of codec's type carries, in
// binary result format, exactly the bytes a string destination should receive. That holds for the text-like types (text, varchar, json) and
// for bytea; every other registered codec decodes through its DecodeBinary.
func binaryFormIsValue(codec *protocol.TypeCodec) bool {
	switch codec.OID {
	case protocol.OIDText, protocol.OIDVarchar, protocol.OIDJSON, protocol.OIDBytea:
		return true
	}
	return false
}

// decodeBinaryInto decodes raw binary-format bytes directly into dest
// for the common primitive types. Returns (true, err) when the type was
// handled (err may be non-nil for decode failures); (false, nil) when
// the caller should fall through to the driver.Value path.
func decodeBinaryInto(dest any, raw []byte, codec *protocol.TypeCodec) (bool, error) {
	switch d := dest.(type) {
	case *int:
		n, err := protocol.DecodeIntBinary(raw, codec)
		if err != nil {
			return true, err
		}
		v, err := int64ToInt(n)
		if err != nil {
			return true, err
		}
		*d = v
		return true, nil
	case *int64:
		n, err := protocol.DecodeIntBinary(raw, codec)
		if err != nil {
			return true, err
		}
		*d = n
		return true, nil
	case *int32:
		n, err := protocol.DecodeIntBinary(raw, codec)
		if err != nil {
			return true, err
		}
		v, err := int64ToInt32(n)
		if err != nil {
			return true, err
		}
		*d = v
		return true, nil
	case *int16:
		n, err := protocol.DecodeIntBinary(raw, codec)
		if err != nil {
			return true, err
		}
		v, err := int64ToInt16(n)
		if err != nil {
			return true, err
		}
		*d = v
		return true, nil
	case *uint32:
		n, err := protocol.DecodeIntBinary(raw, codec)
		if err != nil {
			return true, err
		}
		v, err := int64ToUint32(n)
		if err != nil {
			return true, err
		}
		*d = v
		return true, nil
	case *string:
		// Fast path for text/varchar/etc.: no interface boxing, single
		// string allocation out of the raw slab bytes. Only for codecs
		// whose binary form is the value itself; jsonb / jsonpath carry a
		// version byte, int4 / uuid / timestamp / ... are fixed-width binary.
		if !binaryFormIsValue(codec) {
			// A date, timestamp or timestamptz infinity is the server's own text,
			// read from the wire value (the PGInfinity sentinel is also a real
			// instant): no other cell pays for the check.
			if txt, ok := infinityText(raw, codec.OID, true); ok {
				*d = txt
				return true, nil
			}
			return false, nil
		}
		*d = string(raw)
		return true, nil
	case *[]byte:
		// Only a binary column of a type with a codec comes here: the value's
		// binary wire bytes, as in v1.5.11 (scan into a string for the text).
		// A column the server sent as text never comes here; for a type with
		// no binary decoder on a cached or prepared statement, a *[]byte holds
		// that text.
		cp := make([]byte, len(raw))
		copy(cp, raw)
		*d = cp
		return true, nil
	case *bool:
		// PG binary bool is a single byte (0/1).
		if len(raw) != 1 {
			return false, nil
		}
		*d = raw[0] != 0
		return true, nil
	}
	return false, nil
}

// decodeTextInto is the text-format counterpart to decodeBinaryInto.
func decodeTextInto(dest any, raw []byte, codec *protocol.TypeCodec) (bool, error) {
	switch d := dest.(type) {
	case *int:
		n, err := protocol.ParseIntTextASCII(raw)
		if err != nil {
			return textFormErr(codec, err)
		}
		v, err := int64ToInt(n)
		if err != nil {
			return true, err
		}
		*d = v
		return true, nil
	case *int64:
		n, err := protocol.ParseIntTextASCII(raw)
		if err != nil {
			return textFormErr(codec, err)
		}
		*d = n
		return true, nil
	case *int32:
		n, err := protocol.ParseIntTextASCII(raw)
		if err != nil {
			return textFormErr(codec, err)
		}
		v, err := int64ToInt32(n)
		if err != nil {
			return true, err
		}
		*d = v
		return true, nil
	case *uint32:
		// As on the binary path: an oid (or any integer column) in text format
		// into a *uint32, with the same range check.
		n, err := protocol.ParseIntTextASCII(raw)
		if err != nil {
			return textFormErr(codec, err)
		}
		v, err := int64ToUint32(n)
		if err != nil {
			return true, err
		}
		*d = v
		return true, nil
	case *string:
		if codec.OID == protocol.OIDBytea {
			return false, nil // text form is the hex escape, not the value
		}
		*d = string(raw)
		return true, nil
	case *[]byte:
		if codec.OID == protocol.OIDBytea {
			return false, nil
		}
		cp := make([]byte, len(raw))
		copy(cp, raw)
		*d = cp
		return true, nil
	}
	return false, nil
}

// textFormErr is the error of a failed integer parse of a text-format cell. For
// the types whose binary form decodes to its text (time, timetz, interval,
// inet, cidr, macaddr, macaddr8) the text is not a number and never was one: the
// cell falls back to the generic conversion of the decoded value (the text as a
// string, from the type's text decoder), whose error says the string is not a
// number, as on a query with arguments. Only the failure path asks, so the
// integer hot path is unchanged.
func textFormErr(codec *protocol.TypeCodec, err error) (bool, error) {
	switch codec.OID {
	case protocol.OIDTime, protocol.OIDTimetz, protocol.OIDInterval, protocol.OIDInet, protocol.OIDCidr, protocol.OIDMacaddr, protocol.OIDMacaddr8:
		return false, nil
	}
	return true, err
}

// assignNil stores a NULL cell into dest. It never leaves dest as it was:
// a variable reused across rows would otherwise carry the previous row's
// value into a row whose column is NULL, with no error.
//
// The destination is set to its zero value: "" for *string, nil for
// *[]byte, *json.RawMessage and *any, 0 for the numeric kinds, false for
// *bool, the zero time.Time for *time.Time, and nil for a pointer-to-pointer
// (**T). sql.Scanner destinations (sql.Null*, a user type) are handled by the
// caller via Scan(nil). Any other destination fails with the error a non-NULL
// value gets, so a destination Scan does not support never succeeds silently.
func assignNil(dest any) error {
	switch d := dest.(type) {
	case *int:
		*d = 0
	case *int64:
		*d = 0
	case *int32:
		*d = 0
	case *int16:
		*d = 0
	case *uint32:
		*d = 0
	case *float64:
		*d = 0
	case *float32:
		*d = 0
	case *string:
		*d = ""
	case *[]byte:
		*d = nil
	case *json.RawMessage:
		*d = nil
	case *bool:
		*d = false
	case *time.Time:
		*d = time.Time{}
	case *any:
		*d = nil
	default:
		// **T: a nullable column scans into *T as nil.
		if rv := reflect.ValueOf(dest); rv.Kind() == reflect.Pointer && !rv.IsNil() && rv.Elem().Kind() == reflect.Pointer {
			rv.Elem().SetZero()
			return nil
		}
		return fmt.Errorf("unsupported scan dest type %T", dest)
	}
	return nil
}

// scanValue assigns driver.Value v to the pointer dest with basic type
// conversion. It covers the types returned by the Postgres codec layer.
func scanValue(dest any, v driver.Value) error {
	// sql.Scanner gets first priority so types like sql.NullString, uuid.UUID,
	// pgtype.Inet, etc. work out of the box. Scan(nil) lets nullable types
	// set their Valid flag to false.
	if scanner, ok := dest.(sql.Scanner); ok {
		return scanner.Scan(v)
	}
	if v == nil {
		return assignNil(dest)
	}
	return convertAssign(dest, v)
}

// convertAssign assigns src to dest pointer, performing common conversions.
func convertAssign(dest any, src any) error {
	switch d := dest.(type) {
	case *string:
		switch s := src.(type) {
		case string:
			*d = s
		case []byte:
			*d = string(s)
		case int64:
			*d = fmt.Sprintf("%d", s)
		case float64:
			*d = fmt.Sprintf("%g", s)
		case bool:
			if s {
				*d = "true"
			} else {
				*d = "false"
			}
		case []driver.Value:
			return errors.New("celeris-postgres: scan: cannot convert array to string; scan into *any or cast ::text")
		default:
			*d = fmt.Sprintf("%v", src)
		}
	case *int:
		switch s := src.(type) {
		case int64:
			v, err := int64ToInt(s)
			if err != nil {
				return err
			}
			*d = v
		case float64:
			*d = int(s)
		case string:
			return fmt.Errorf("celeris-postgres: scan: cannot convert string %q to int", s)
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to int", src)
		}
	case *int64:
		switch s := src.(type) {
		case int64:
			*d = s
		case float64:
			*d = int64(s)
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to int64", src)
		}
	case *int32:
		switch s := src.(type) {
		case int64:
			v, err := int64ToInt32(s)
			if err != nil {
				return err
			}
			*d = v
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to int32", src)
		}
	case *int16:
		switch s := src.(type) {
		case int64:
			v, err := int64ToInt16(s)
			if err != nil {
				return err
			}
			*d = v
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to int16", src)
		}
	case *float64:
		switch s := src.(type) {
		case float64:
			*d = s
		case int64:
			*d = float64(s)
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to float64", src)
		}
	case *float32:
		switch s := src.(type) {
		case float64:
			*d = float32(s)
		case int64:
			*d = float32(s)
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to float32", src)
		}
	case *bool:
		switch s := src.(type) {
		case bool:
			*d = s
		case int64:
			*d = s != 0
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to bool", src)
		}
	case *[]byte:
		switch s := src.(type) {
		case []byte:
			cp := make([]byte, len(s))
			copy(cp, s)
			*d = cp
		case string:
			*d = []byte(s)
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to []byte", src)
		}
	case *json.RawMessage:
		switch s := src.(type) {
		case []byte:
			*d = append(json.RawMessage(nil), s...)
		case string:
			*d = append(json.RawMessage(nil), s...)
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to json.RawMessage", src)
		}
	case *any:
		*d = src
	case *time.Time:
		switch s := src.(type) {
		case time.Time:
			*d = s
		default:
			return fmt.Errorf("celeris-postgres: scan: cannot convert %T to time.Time", src)
		}
	default:
		// **T: allocate a T and scan into it, so a nullable column scans
		// into *T (nil for NULL, see assignNil).
		if rv := reflect.ValueOf(dest); rv.Kind() == reflect.Pointer && !rv.IsNil() && rv.Elem().Kind() == reflect.Pointer {
			nv := reflect.New(rv.Elem().Type().Elem())
			if err := scanValue(nv.Interface(), src); err != nil {
				return err
			}
			rv.Elem().Set(nv)
			return nil
		}
		return fmt.Errorf("unsupported scan dest type %T", dest)
	}
	return nil
}

// Row is the result of calling [Pool.QueryRow]. It wraps a single-row
// query with automatic Close semantics, matching database/sql.Row.
type Row struct {
	rows *Rows
	err  error
}

// Scan copies the columns from the single result row into dest. If the
// query returned no rows, Scan returns sql.ErrNoRows. The underlying Rows
// is closed automatically, and a second Scan (the rows are gone) returns
// sql.ErrNoRows too. The row is returned only when the statement ended: a
// connection lost after the row and before the statement's ReadyForQuery (an
// INSERT ... RETURNING in autocommit commits at Sync, after the DataRow) makes
// Scan return that error, as database/sql's Row.Scan does, and never
// sql.ErrNoRows.
func (r *Row) Scan(dest ...any) (err error) {
	if r.err != nil {
		return r.err
	}
	rows := r.rows
	if rows == nil {
		return sql.ErrNoRows
	}
	r.rows = nil
	defer func() {
		// The row is the answer only when the statement ended: a Close error
		// (a connection lost before the ReadyForQuery, a server error that
		// came after the row, a query that returned more than one result set,
		// which streamed: its first row is already scanned) is Scan's error when
		// the scan itself went well, as database/sql's Row.Scan returns
		// rows.Close(). When the scan failed or found no row, that error stays,
		// except that the error of a transaction left open on the conn
		// (QueryRow("BEGIN")) or of a multi-result-set query joins sql.ErrNoRows,
		// so a caller testing for either sees it.
		cerr := rows.Close()
		switch {
		case cerr == nil:
		case err == nil:
			err = cerr
		case errors.Is(err, sql.ErrNoRows) && (errors.Is(cerr, ErrTxLeftOpen) || cerr == errMultiResultSets):
			err = errors.Join(err, cerr)
		}
	}()
	if !rows.Next() {
		if rows.Err() != nil {
			return rows.Err()
		}
		return sql.ErrNoRows
	}
	return rows.Scan(dest...)
}

// Err returns the error, if any, encountered during the query. Unlike
// [Row.Scan], it does not close the underlying Rows.
func (r *Row) Err() error { return r.err }

// QueryRow executes a query expected to return at most one row. The
// returned [Row] is always non-nil; errors are deferred until [Row.Scan].
//
// When the statement has RETURNING (an INSERT, UPDATE or DELETE ... RETURNING
// statement is a write), an error from the call or from Scan does not prove that
// the statement was not applied: see Errors from writes in the package
// documentation.
func (p *Pool) QueryRow(ctx context.Context, query string, args ...any) *Row {
	rows, err := p.QueryContext(ctx, query, args...)
	return &Row{rows: rows, err: err}
}

// Result is a pool-level Result that implements database/sql/driver.Result.
type Result struct {
	rowsAffected int64
}

// LastInsertId is not supported by PostgreSQL. Use RETURNING instead.
func (r Result) LastInsertId() (int64, error) {
	return 0, errors.New("celeris-postgres: LastInsertId not supported, use RETURNING")
}

// RowsAffected returns the number of affected rows parsed from the
// CommandComplete tag.
func (r Result) RowsAffected() (int64, error) { return r.rowsAffected, nil }

// Tx is the pool-level transaction wrapper. A Tx is obtained from
// Pool.BeginTx; the zero value is not usable.
type Tx struct {
	inner *pgTx
	conn  *pgConn
	pool  *Pool
	// done is set by the call that finishes the tx; atomic, so a deferred
	// Rollback reads it safely while another goroutine finishes the tx.
	done atomic.Bool
}

// Commit commits the transaction. A call to Commit ends the Tx whatever it
// returns: every later call on it (Commit, Rollback, ExecContext, QueryContext,
// QueryRow, Savepoint, ReleaseSavepoint, RollbackToSavepoint) returns [ErrTxDone]
// and sends nothing, so a deferred Rollback after a failed Commit is safe, and a
// failed Commit is not retried on the same Tx. When the error is one the server
// reported (a *[PGError], for example a deferred constraint or a serialization
// failure), PostgreSQL rolled the transaction back. When the connection failed on
// the wire before the reply was read, the outcome is unknown: the transaction may
// have been committed. An error from Commit does not prove that the transaction
// was not committed. The Tx is ended either way.
//
// The connection goes back to the pool only if the driver knows its state: the
// server's reply was read up to ReadyForQuery and the session is idle, outside a
// transaction. In every other case (the connection failed on the wire, the reply
// did not arrive, ReadyForQuery reports a transaction still open or failed) it is
// closed and replaced. The pool slot is released exactly once.
//
// A Commit of a transaction the server had already put in the aborted state
// returns [ErrTxCommitRollback]: nothing was committed.
//
// Commit ends the transaction whatever it returns. If a streaming Rows of this
// transaction is still open (see [ErrRowsOpen]), Commit returns ErrRowsOpen and
// the transaction is rolled back: close Rows before Commit. Nothing is sent, the
// connection is discarded (the server rolls the transaction back when the
// connection ends), and the open Rows ends with an error that matches [ErrClosed]
// and [io.ErrUnexpectedEOF].
func (t *Tx) Commit() error {
	if !t.done.CompareAndSwap(false, true) {
		return ErrTxDone
	}
	err := t.inner.Commit()
	if errors.Is(err, ErrRowsOpen) {
		// Commit ends the Tx whatever it returns: the transaction is rolled back, not
		// committed (nothing was sent), and the caller sees why.
		t.pool.discardOverOpenRows(t.conn)
		return err
	}
	t.pool.releaseAfterTxEnd(t.conn, err)
	return err
}

// Rollback rolls back the transaction. Like [Tx.Commit] it ends the Tx whatever it
// returns: a later call on the Tx returns [ErrTxDone], and the connection goes back
// to the pool only if the reply was read up to ReadyForQuery with the session idle
// (a Rollback that failed on the wire discards it).
//
// A Rows of the Tx that is still streaming (see [ErrRowsOpen]) does not stop it:
// nothing is sent, the connection is discarded (the server rolls the transaction
// back when the connection ends), Rollback returns nil, and the open Rows ends with
// an error that matches [ErrClosed] and [io.ErrUnexpectedEOF] (its Next returns
// false and its Err reports it), never with a clean end. Close the Rows first to
// keep the conn.
func (t *Tx) Rollback() error {
	if !t.done.CompareAndSwap(false, true) {
		return ErrTxDone
	}
	err := t.inner.Rollback()
	if errors.Is(err, ErrRowsOpen) {
		t.pool.discardOverOpenRows(t.conn)
		return nil
	}
	t.pool.releaseAfterTxEnd(t.conn, err)
	return err
}

// discardOverOpenRows ends a Tx over a Rows that is still streaming (Commit or
// Rollback, ErrRowsOpen from the conn): the conn is discarded, the slot released
// once, and the open Rows must end with an error: Close reports the teardown to the
// loop as io.EOF (onClose(nil)), which a consumer reads as the clean end of its
// rows, a truncated result that looks complete. failAll first hands every pending
// request, the streaming one included, errRollbackDiscard instead; the Close in
// Discard then finds nothing left to overwrite.
func (p *Pool) discardOverOpenRows(c *pgConn) {
	c.failAll(errRollbackDiscard)
	p.inner.Discard(c)
}

// errRollbackDiscard is what a Rows still open ends with when its Tx is ended over
// it (Rollback or Commit): it matches [ErrClosed] and [io.ErrUnexpectedEOF].
var errRollbackDiscard = fmt.Errorf("%w: %w: the transaction was rolled back while a Rows of it was still streaming", ErrClosed, io.ErrUnexpectedEOF)

// ExecContext runs a statement on the pinned conn. An error does not prove that
// the statement was not applied: see Errors from writes in the package
// documentation.
func (t *Tx) ExecContext(ctx context.Context, query string, args ...any) (Result, error) {
	if t.done.Load() {
		return Result{}, ErrTxDone
	}
	named, slot := anysToNamed(args)
	r, err := t.conn.ExecContext(ctx, query, named)
	releaseNamedArgs(slot)
	if err != nil {
		return Result{}, err
	}
	n, _ := r.RowsAffected()
	return Result{rowsAffected: n}, nil
}

// QueryContext runs a query on the pinned conn. The returned Rows must be
// closed before Commit and before the next statement of the Tx: while a result
// that streams (64 rows or more, not yet fully received) is open, the next
// statement returns [ErrRowsOpen], and a Rows ends by Close, by being read to the
// end, or by an error, not by the cancellation of ctx.
func (t *Tx) QueryContext(ctx context.Context, query string, args ...any) (*Rows, error) {
	if t.done.Load() {
		return nil, ErrTxDone
	}
	named, slot := anysToNamed(args)
	drows, err := t.conn.QueryContext(ctx, query, named)
	releaseNamedArgs(slot)
	if err != nil {
		return nil, err
	}
	return acquireRows(drows, nil, nil), nil
}

// QueryRow executes a query expected to return at most one row on the
// pinned conn. The returned [Row] is always non-nil; errors are deferred
// until [Row.Scan].
//
// When the statement has RETURNING (an INSERT, UPDATE or DELETE ... RETURNING
// statement is a write), an error from the call or from Scan does not prove that
// the statement was not applied: see Errors from writes in the package
// documentation.
func (t *Tx) QueryRow(ctx context.Context, query string, args ...any) *Row {
	rows, err := t.QueryContext(ctx, query, args...)
	return &Row{rows: rows, err: err}
}

// Savepoint issues SAVEPOINT <name> inside this transaction. name must
// match [A-Za-z0-9_]+; anything else is rejected before the wire write to
// avoid SQL-injection.
func (t *Tx) Savepoint(ctx context.Context, name string) error {
	if t.done.Load() {
		return ErrTxDone
	}
	return t.conn.Savepoint(ctx, name)
}

// ReleaseSavepoint issues RELEASE SAVEPOINT <name>. Same name rules as
// Savepoint.
func (t *Tx) ReleaseSavepoint(ctx context.Context, name string) error {
	if t.done.Load() {
		return ErrTxDone
	}
	return t.conn.ReleaseSavepoint(ctx, name)
}

// RollbackToSavepoint issues ROLLBACK TO SAVEPOINT <name>. Same name rules
// as Savepoint.
func (t *Tx) RollbackToSavepoint(ctx context.Context, name string) error {
	if t.done.Load() {
		return ErrTxDone
	}
	return t.conn.RollbackToSavepoint(ctx, name)
}

// isTimeOID reports whether oid is date, timestamp or timestamptz.
func isTimeOID(oid uint32) bool {
	return oid == protocol.OIDDate || oid == protocol.OIDTimestamp || oid == protocol.OIDTimestamptz
}

// rawCellGuard handles, for a *string destination (a *[]byte gets the wire bytes,
// as in v1.5.11), the cells whose
// raw wire value says more than the decoded driver.Value can. It reports
// whether it filled dest. Today that is the infinity of a
// date, timestamp or timestamptz: the server's own text, read from the wire
// value before any time.Time exists, because the PGInfinity sentinel is also a
// real instant. Both the buffered (scanRaw) and the streamed (Rows.Scan over a
// streamRows) paths call it; every other cell goes the unchanged way.
func rawCellGuard(dest any, raw []byte, codec *protocol.TypeCodec, binaryFmt bool) bool {
	d, ok := dest.(*string)
	if !ok || codec == nil {
		return false
	}
	switch codec.OID {
	case protocol.OIDDate, protocol.OIDTimestamp, protocol.OIDTimestamptz:
	default:
		return false
	}
	if txt, ok := infinityText(raw, codec.OID, binaryFmt); ok {
		*d = txt
		return true
	}
	return false
}

// infinityText reports whether raw, a date, timestamp or timestamptz cell of
// the given type and format, is PostgreSQL's infinity or -infinity, and returns
// the text the server prints for it. The binary form is the int32 days
// (date) or int64 microseconds (timestamp, timestamptz) sentinel MaxInt /
// MinInt; the text form is "infinity" / "-infinity" itself.
func infinityText(raw []byte, oid uint32, binaryFmt bool) (string, bool) {
	switch oid {
	case protocol.OIDDate, protocol.OIDTimestamp, protocol.OIDTimestamptz:
	default:
		return "", false
	}
	if !binaryFmt {
		switch string(raw) {
		case "infinity":
			return "infinity", true
		case "-infinity":
			return "-infinity", true
		}
		return "", false
	}
	switch {
	case oid == protocol.OIDDate && len(raw) == 4:
		switch int32(binary.BigEndian.Uint32(raw)) {
		case math.MaxInt32:
			return "infinity", true
		case math.MinInt32:
			return "-infinity", true
		}
	case oid != protocol.OIDDate && len(raw) == 8:
		switch int64(binary.BigEndian.Uint64(raw)) {
		case math.MaxInt64:
			return "infinity", true
		case math.MinInt64:
			return "-infinity", true
		}
	}
	return "", false
}

// innerAcquireErr is the inner pool's Acquire error as a caller of the Pool
// sees it: the inner pool's closed error becomes ErrPoolClosed, so that a call
// that passed the Pool's own closed check just before Close set the flag can
// still be matched with errors.Is(err, ErrPoolClosed); every other error is
// returned as it is. It is kept out of line (go:noinline) on purpose: inlined
// into acquire, its errors.Is call made acquire's frame 16 bytes larger and
// moved every stack offset of the success path; as a call on the error branch
// it leaves acquire's success path, frame and offsets as they were. Do not
// remove the pragma in a cleanup.
//
//go:noinline
func innerAcquireErr(err error) error {
	if errors.Is(err, async.ErrPoolClosed) {
		return ErrPoolClosed
	}
	return err
}
