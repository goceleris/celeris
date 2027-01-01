//go:build linux

package epoll

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/internal/abandon"
	"github.com/goceleris/celeris/internal/engine/internal/bindiag"
	"github.com/goceleris/celeris/internal/engine/internal/errclass"
	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/platform"
	"github.com/goceleris/celeris/internal/portcheck"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
	"github.com/goceleris/celeris/internal/tcpack"
)

// Engine implements the epoll-based I/O engine.
type Engine struct {
	loops        []*Loop
	loopWatch    *stream.LoopWatch // the loops' stamps, for the pool handlers' wait (celeris#1170)
	cfg          resource.Config
	handler      stream.Handler
	addr         atomic.Pointer[net.Addr]
	mu           sync.Mutex
	acceptPaused atomic.Bool
	// abnormalLoopExits counts the loop goroutines that ended without
	// returning (runtime.Goexit or a panic in a synchronous handler,
	// celeris#848). Unexported: it is read by tests; the Error log is the
	// operator-facing record.
	abnormalLoopExits atomic.Uint64
	// pause records the pause in progress for the loops' linger step
	// (celeris#662): when it began and whether its listeners get the
	// tcp_synack_retries=0 guard. Written by BeginPauseAccept before it sets
	// acceptPaused.
	pause   deferlinger.PauseState
	metrics struct {
		reqCount    atomic.Uint64
		activeConns atomic.Int64
		// errs is the per-cause ErrorCount breakdown (celeris#645).
		// EngineMetrics.ErrorCount is its sum; no separate total exists.
		errs errclass.Counters
		// asyncPromoted counts inline → dispatch-goroutine promotions
		// across all loops (celeris #300).
		asyncPromoted atomic.Uint64
		// acceptCount / closeCount track cumulative connection lifecycle
		// events; bytesRead / bytesWritten track cumulative payload bytes.
		// All four feed the adaptive controller's load signals. Bytes are
		// batched per-loop and flushed once per event-loop iteration
		// (mirroring reqCount) to avoid hot-path cache-line bouncing;
		// accepts/closes are infrequent so they increment directly like
		// activeConns.
		acceptCount  atomic.Uint64
		closeCount   atomic.Uint64
		bytesRead    atomic.Uint64
		bytesWritten atomic.Uint64
		// transplantAdopted / transplantDetached / transplantSlotOccupied
		// are the #383 hand-off ledger, exported so the two halves of a
		// transplant can be reconciled from outside the engine
		// (celeris#624). detachFromEpoll fires no OnDisconnect and
		// attachAdoptedFD fires no OnConnect by design, so without these
		// the hand-off is invisible to every hook-derived counter.
		transplantAdopted      atomic.Uint64
		transplantDetached     atomic.Uint64
		transplantSlotOccupied atomic.Uint64
		// The remaining silent drop points on the #383 path, one bucket
		// each (celeris#624). Every one of them used to lose a
		// relinquished connection with no close, no hook and no counter.
		transplantHandoffRefused atomic.Uint64
		transplantDrainStopped   atomic.Uint64
		transplantStranded       atomic.Uint64
		transplantAdoptRefused   atomic.Uint64
		// The post-switch sweep's own witnesses (celeris#657 P7): how
		// many passes it has run, and the live residue by refusal class,
		// which every loop publishes as a delta so the sum is what the
		// engine still holds against a drain.
		sweep sweepCounters
	}
	// asyncRoutes is the static AsyncRoutes count snapshotted at
	// construction from the handler's AsyncRouteCount (#300 G3).
	asyncRoutes int

	// adoptRR round-robins io_uring→epoll transplant adoptions across loops (#383).
	adoptRR atomic.Uint64

	// drainBudget is the ctx of the last Shutdown call: the budget of the
	// send drain the loops run when Listen's context is cancelled
	// (celeris#760; see Loop.drainSends).
	drainBudget atomic.Pointer[context.Context]

	// shutdownBegun goes up when Shutdown is called (or a loop sees Listen's
	// context cancelled) and stays up: it is never lowered, so an Engine is not
	// reusable after Shutdown (a Server builds a new one per Start). Every loop's H1State points at it
	// (conn.H1State.Shutdown): from then on each HTTP/1 response carries
	// Connection: close and ends its conn (celeris#884, celeris#885).
	shutdownBegun atomic.Bool

	// limiter is the server-wide connection limit (celeris.Config.MaxConns),
	// nil when the user set none. It is held here and handed to every loop,
	// and it is not part of cfg: see resource.Config.ConnLimit.
	limiter *limit.Limiter

	// portHold is the port 0 hold Listen took (bindiag.ResolvePort0,
	// celeris#895), nil for an address with a port, or abandonedHold once
	// Abandon has run. Listen closes the hold as it returns, and Abandon at
	// the shutdown deadline, when Listen may not return until a handler does;
	// the Swaps hand it to one of them. An Abandon that runs before Listen has
	// published the hold leaves abandonedHold, and Listen, finding it, closes
	// the hold itself and starts nothing. Declared last, cold, so that no
	// other field moves.
	portHold atomic.Pointer[os.File]

	// abandoned goes up first thing in Abandon and stays up (celeris#1573).
	// A loop's shutdown drain looks at it once, after its accept pass and
	// before it serves what that pass accepted (Loop.drainQueueAtShutdown):
	// a connection registered after Abandon read the loop's epoll set is in no
	// set Abandon will shut down, so the drain shuts it down itself instead of
	// answering it. Read nowhere else, never on the serving path. Declared
	// last, cold, so that no other field moves.
	abandoned atomic.Bool

	// closeGate holds the listeners of a paused engine open at the end of the
	// linger while the engine a switch made active has none (the adaptive
	// engine sets it at the switch's pause; engine.CloseGate). The loops reach
	// it through Loop.gate.
	closeGate engine.CloseGate

	// nonMovableConns is the number of open connections that a switch to the
	// other engine cannot move: detached streams (WebSocket, SSE) and HTTP/2
	// connections. It mirrors the loops' detached and h2 ledgers, is changed
	// only when a connection joins or leaves one of them (never per request,
	// read or message), and is read once a second by the adaptive controller.
	// Declared last, cold, so that no other field moves.
	nonMovableConns atomic.Int64
}

// abandonedHold is the mark Abandon leaves in portHold. It is never a socket
// and never closed.
var abandonedHold = new(os.File)

// releasePortHold closes the port 0 hold, once, from any goroutine: Listen's
// return.
func (e *Engine) releasePortHold() {
	if f := e.portHold.Swap(nil); f != nil && f != abandonedHold {
		_ = f.Close()
	}
}

// abandonPortHold is releasePortHold for Abandon: it leaves abandonedHold, so a
// Listen that has not published its hold yet closes it and starts nothing.
func (e *Engine) abandonPortHold() {
	if f := e.portHold.Swap(abandonedHold); f != nil && f != abandonedHold {
		_ = f.Close()
	}
}

// portHoldHook is called by Listen with the address a port 0 was resolved
// to, while the hold on that port is held and no loop has bound it yet. A
// test hook (celeris#895), nil outside tests.
var portHoldHook func(addr string)

// portHoldStoreHook is called by Listen after a port 0 hold was taken and
// before it is published to Abandon (portHold), with the address it holds. A
// test that blocks in it makes an Abandon run first (celeris#1573). A test
// hook, nil outside tests.
var portHoldStoreHook atomic.Pointer[func(addr string)]

// handOverClosedHook is called by Listen right after it closed a listener
// handed to StartWithListener, in the moment before the engine's own sockets
// bind its address: a test measures that moment, or takes the port in it
// (celeris#1654). nil outside tests. Atomic, as listenedHook.
var handOverClosedHook atomic.Pointer[func(addr string)]

// New creates a new epoll engine.
func New(cfg resource.Config, handler stream.Handler) (*Engine, error) {
	return NewWithLimiter(cfg, handler, cfg.ConnLimit())
}

// NewWithLimiter is New with the server-wide connection limiter of
// Config.MaxConns given: the adaptive engine hands in the one limiter both its
// sub-engines share. A nil limiter is no limit.
func NewWithLimiter(cfg resource.Config, handler stream.Handler, lim *limit.Limiter) (*Engine, error) {
	cfg = cfg.WithDefaults()
	if errs := cfg.Validate(); len(errs) > 0 {
		return nil, fmt.Errorf("config validation: %w", errs[0])
	}

	e := &Engine{
		cfg:     cfg,
		handler: handler,
		limiter: lim,
	}
	// Snapshot the static AsyncRoutes count (#300 G3).
	if r, ok := handler.(interface{ AsyncRouteCount() int }); ok {
		e.asyncRoutes = r.AsyncRouteCount()
	}
	return e, nil
}

// Listen starts the epoll engine and blocks until context is canceled.
func (e *Engine) Listen(ctx context.Context) error {
	// If a listener was provided (StartWithListener), use its bound address
	// and close the Go-managed listener so our raw epoll sockets can bind
	// with SO_REUSEPORT. Log the ownership transfer so users see it.
	var handedInode uint64
	handedAlone := false
	if e.cfg.Listener != nil {
		// celeris#1589: the socket's inode, to tell after the close below
		// whether the same socket still listens (its descriptor open in
		// another process).
		handedInode = portcheck.ListenerInode(e.cfg.Listener)
		// celeris#1654: whether the listener's own bind proved nothing else
		// listened on the address, to word a refusal after the close.
		handedAlone = portcheck.HandedAlone(e.cfg.Listener)
		e.cfg.Addr = e.cfg.Listener.Addr().String()
		if e.cfg.Logger != nil {
			e.cfg.Logger.Info("epoll: closing supplied listener to rebind via SO_REUSEPORT",
				"addr", e.cfg.Addr)
		}
		_ = e.cfg.Listener.Close()
		if h := handOverClosedHook.Load(); h != nil {
			(*h)(e.cfg.Addr)
		}
		e.cfg.Listener = nil
	}

	// celeris#895: decide a port 0 once, before any loop binds. Every loop
	// binds e.cfg.Addr itself, and so does a loop that re-creates its listen
	// socket on ResumeAccept, so each bind of port 0 would pick a port of its
	// own. The hold keeps the chosen port until Listen returns, not only
	// until every loop is listening: a pause closes every listen socket and
	// the resume binds the port again, which nothing else may have taken in
	// between. It never listens, so it takes no connection. An abandon closes
	// it earlier (Abandon): no resume follows one.
	concrete, hold, err := bindiag.ResolvePort0(e.cfg.Addr, parseAddr)
	if err != nil {
		return fmt.Errorf("epoll: %w", err)
	}
	if hold != nil {
		if h := portHoldStoreHook.Load(); h != nil {
			(*h)(concrete)
		}
	}
	if hold != nil && !e.portHold.CompareAndSwap(nil, hold) {
		// Abandon ran first (celeris#1573): the shutdown gave up before the
		// start, and Listen's ctx is already cancelled. Serve nothing.
		_ = hold.Close()
		return nil
	}
	defer e.releasePortHold()
	e.cfg.Addr = concrete
	if portHoldHook != nil {
		portHoldHook(concrete)
	}

	// celeris#1589: refuse an address another socket already listens on,
	// once, before the first loop binds, unless the config shares it on
	// purpose. A supplied listener was closed above, so it never trips the
	// check; a port 0 was given a port nothing is bound to and is not
	// checked. Never at a resume or a listener re-create: those bind beside
	// this engine's other loops, which are listening.
	//
	// celeris#1654: the probe comes first, and /proc/net/tcp is read
	// (HandedOver) only to word a refusal, so the moment between the close of
	// a supplied listener and the loops' bind is no longer than before
	// celeris#1589's read.
	releaseCheck := func() {}
	// hold != nil: the address had port 0, and the engine holds the port the
	// kernel just gave it, which nothing else listens on; the probe would only
	// meet that hold (it refuses a socket without SO_REUSEPORT).
	if !e.cfg.ReusePort && hold == nil {
		release, err := portcheck.Start(e.cfg.Addr, parseAddr)
		if err != nil {
			// A handed-over listener whose socket still listens after the
			// close is open in another process (celeris#1589), and the error
			// says so. One whose own bind proved the address free was taken in
			// the moment between the close and the bind (celeris#1654).
			if herr := portcheck.HandedOver(e.cfg.Addr, parseAddr, handedInode); herr != nil {
				return fmt.Errorf("epoll: %w", herr)
			}
			// Only when /proc could be read: otherwise HandedOver could not
			// have seen a copy open elsewhere, which the probe refuses alike.
			if handedAlone && portcheck.ProcNetReadable(e.cfg.Addr, parseAddr) {
				err = portcheck.TakenInGap(err)
			}
			return fmt.Errorf("epoll: %w", err)
		}
		// Released once every loop listens (below), or on any return
		// before that.
		releaseCheck = release
		defer release()
	} else if err := portcheck.HandedOver(e.cfg.Addr, parseAddr, handedInode); err != nil {
		// ReusePort set, no probe: a handed-over listener whose socket still
		// listens after the close is open in another process, and no socket
		// of this engine can bind beside it, whatever ReusePort says
		// (celeris#1589).
		return fmt.Errorf("epoll: %w", err)
	}

	resolved := e.cfg.Resources.Resolve()

	topo := detectNUMA()
	// celeris#909: the CPU of loop i is the i-th member of the process's
	// allowed set, and on a big.LITTLE host never a little CPU. The plan sets
	// the loop count (celeris#1036): on a big.LITTLE host it holds one loop
	// per non-little CPU, fewer than the default GOMAXPROCS, every one pinned;
	// on a host of alike CPUs it holds one loop per worker, GOMAXPROCS by
	// default.
	plan := planWorkerCPUs(resolved.Workers, e.cfg.Resources.Workers > 0, e.cfg.Addr)
	cpus := plan.CPUs
	resolved.Workers = len(cpus)
	// On a host with little CPUs, with Workers not set, new connections are
	// shared by the capacity of each loop's CPU (internal/capweight): from here
	// every listen(2) and every close of a listener of this address goes
	// through its model of the SO_REUSEPORT group, until Listen returns. Nil on
	// every other host, and with ReusePort (CapacityWeighted).
	capReg := capweight.Register(e.cfg.Addr, plan, e.cfg.CapacityWeighted(), e.cfg.Logger, "epoll")
	defer capReg.End()

	resolved.MaxEvents = splitMaxEvents(resolved.MaxEvents, topo, plan.Allowed)

	// An Abandon that ran before this point (the shutdown gave up while Listen
	// was still probing the address): start no loop, bind no listener
	// (celeris#1573). With a fixed port there is no hold to tell Listen so.
	if e.abandoned.Load() {
		return nil
	}

	e.mu.Lock()
	e.loops = make([]*Loop, resolved.Workers)
	e.loopWatch = stream.NewLoopWatch()
	e.loopWatch.SetLogger(e.cfg.Logger)
	for i := range resolved.Workers {
		l := newLoop(i, cpus[i], e.handler,
			resolved, e.cfg,
			&e.metrics.reqCount, &e.metrics.activeConns, &e.metrics.errs,
			&e.metrics.asyncPromoted, &e.acceptPaused,
			&e.metrics.acceptCount, &e.metrics.closeCount,
			&e.metrics.bytesRead, &e.metrics.bytesWritten, e.limiter)
		// #383 transplant ledger (celeris#624). Assigned after
		// construction, like io_uring's, rather than widening newLoop.
		l.transplantAdopted = &e.metrics.transplantAdopted
		l.transplantDetached = &e.metrics.transplantDetached
		l.transplantSlotOccupied = &e.metrics.transplantSlotOccupied
		l.transplantHandoffRefused = &e.metrics.transplantHandoffRefused
		l.transplantDrainStopped = &e.metrics.transplantDrainStopped
		l.transplantStranded = &e.metrics.transplantStranded
		l.transplantAdoptRefused = &e.metrics.transplantAdoptRefused
		l.sweepCnt = &e.metrics.sweep
		l.nonMovable = &e.nonMovableConns
		l.loopSlot = e.loopWatch.Slot()
		l.h2cfg.LoopWatch = e.loopWatch
		l.pause = &e.pause
		l.drainBudget = &e.drainBudget
		l.shutdownBegun = &e.shutdownBegun
		l.abandoned = &e.abandoned
		l.gate = &e.closeGate
		e.loops[i] = l
	}
	e.mu.Unlock()

	innerCtx, innerCancel := context.WithCancel(ctx)
	defer innerCancel()

	var wg sync.WaitGroup
	for _, l := range e.loops {
		wg.Go(func() {
			e.runWatched(innerCtx, l)
		})
	}

	// A start that fails drops the failures its loops recorded; the engine
	// that serves takes them below.
	loops := e.loops
	defer func() { _ = takePinFailures(loops) }()
	// Every loop has ended when Listen returns: a socket PrepareResume left for
	// one that never took it is closed here (and by Abandon, which does not
	// wait for a loop).
	defer e.closeAllPrebound()

	for _, l := range e.loops {
		if initErr := <-l.ready; initErr != nil {
			innerCancel()
			wg.Wait()
			if errors.Is(initErr, errAbandonedStart1573) {
				return nil // Abandon ran first (celeris#1573): serve nothing
			}
			return initErr
		}
	}
	// Every loop listens: a second engine of this process may probe now,
	// and is refused.
	releaseCheck()
	// Every loop has pinned (or failed to) before it reported ready.
	platform.LogPinOutcome(e.cfg.Logger, "epoll", nicIRQReport(e.cfg.Logger, plan, e.cfg.Addr), takePinFailures(loops))
	// Every loop listens: the one line on how new connections are shared.
	capReg.Report()

	// Every loop has bound its listener: only now ask the host whether it
	// reports the bytes a peer has acknowledged (internal/tcpack). The probe
	// binds an ephemeral loopback port, which must not happen while a loop is
	// about to bind the caller's port (celeris#1404). Before the address is
	// published, so that a caller that sees Addr() knows the probe has begun;
	// the h2 idle clock needs the answer only long after this.
	tcpack.Start()

	if h := testHookBeforeAddrStore.Load(); h != nil {
		(*h)()
	}
	if len(e.loops) > 0 {
		// celeris#639: publish an address a loop recorded before it signalled
		// ready, never getsockname on a listenFD the loop may have closed since,
		// and refuse to start rather than publish nil: every caller that polls
		// Addr() reads nil as "not bound yet" and waits.
		var addr net.Addr
		for _, l := range e.loops {
			if l.listenAddr != nil {
				addr = l.listenAddr
				break
			}
		}
		if addr == nil {
			innerCancel()
			wg.Wait()
			return fmt.Errorf("epoll: no loop could report the address it bound for %s", e.cfg.Addr)
		}
		e.addr.Store(&addr)
		// The pair of Abandon's mark: see abandonAfterPublish.
		if tcp, ok := addr.(*net.TCPAddr); ok {
			e.abandonAfterPublish(tcp.Port)
		}
	}

	e.cfg.Logger.Info("epoll engine listening", "addr", e.cfg.Addr, "loops", resolved.Workers)
	if e.cfg.AsyncH2Reachable() {
		e.cfg.Logger.Info(resource.AsyncH2Notice)
	}

	<-ctx.Done()
	wg.Wait()
	return nil
}

// Shutdown does not stop the epoll engine itself — graceful shutdown is
// driven by context cancellation on Listen's parent context. The
// Server calls Listen with its managed context and cancels it during
// Server.Shutdown; the Listen goroutine returns after running
// Loop.shutdown (which joins async dispatch goroutines via asyncWG, sends
// the responses still queued, and closes connections). Server.Shutdown
// waits for that return before it runs the OnShutdown hooks
// (celeris#703).
//
// What Shutdown does is hand ctx to the loops as the budget of that send
// drain (celeris#760): a response larger than the socket buffers is sent
// while ctx is live, until its deadline or, for a ctx without one, until it
// is done, but no longer than the config's WriteTimeout while that is set,
// and for at least shutdownSendDrainFloor, ending as soon as nothing is left
// to send, before its conn is closed (see Loop.sendDrainWait).
// Server.Shutdown calls it before it cancels Listen's context, and so does a
// cancel of StartWithContext's context, through the watcher's Server.Shutdown
// (celeris#1589). It does not wait: each loop empties its listener's accept
// queue once when it sees the cancel, and only after a Shutdown
// (Loop.stopAccepting).
func (e *Engine) Shutdown(ctx context.Context) error {
	// First: a response written from here on says Connection: close, one a
	// handler is still writing included (see conn.H1State.Shutdown).
	e.shutdownBegun.Store(true)
	e.drainBudget.Store(&ctx)
	return nil
}

// Abandon implements engine.Abandoner: the shutdown has run out of time with
// handlers still running. A loop whose handler (or whose wait for its async
// handlers) has not returned cannot close anything, so from here the sockets
// each loop's epoll set holds on the server's port, its listener and its
// connections, are shut down: the listener leaves the SO_REUSEPORT group and
// frees the address at once, and the connections' peers see the end of the
// stream. They are shut down, not closed: the descriptor numbers stay the
// loop's until it closes them itself, after the handlers have returned, so a
// write a handler makes after this is discarded or refused and cannot reach a
// socket that was given the same number.
//
// The epoll descriptor is duplicated under ctlMu, which the loop takes to close
// it, and the duplicate is read after the lock is let go.
// Driver connections registered in the same set are not touched (they are not
// bound to the server's port). A port 0 hold is closed first, so the port is
// free to any bind, not only to one with SO_REUSEPORT; one that Listen has not
// published yet is closed by Listen, which then starts nothing
// (abandonPortHold).
//
// The mark (abandoned) goes up before any set is read, so a loop that is not
// stuck and accepts a connection in its shutdown drain after the read finds the
// mark and shuts that connection down instead of answering it (celeris#1573).
// The pause pass, the drain pass and an adoption read the mark after they
// register a connection and close it or shut it down. A loop that sees the mark
// on its cancelled-context pass shuts every connection of its table down
// (Loop.shutdownConnsMarked) and goes straight to its shutdown. The listeners
// are shut first, directly and before any set is read, for every loop that
// published one (Loop.listenRef); where /proc/self/fdinfo cannot be read the
// walk shuts no connection, and the listeners are still shut.
//
// What is not prevented: a loop that was inside an iteration when Abandon ran
// may still start handlers, when it moves again, for requests that had already
// arrived. Their writes are refused once their connection is shut down, which
// the walk or the loop's own sweep does; an answer written before the walk
// reaches the connection can reach the client.
// Idempotent; never waits for a loop or a handler.
func (e *Engine) Abandon() {
	// Before anything is read or shut down: a loop's drain that registers a
	// connection after this point either sees the mark, or registered it before
	// the Store and so before the set read below, which then finds it.
	e.abandoned.Store(true)
	e.abandonPortHold()
	e.closeAllPrebound()
	// The published address, or, while Listen is between its loops' ready and
	// that publication, the port of a listener a loop has published: an Abandon
	// in that gap reaches the loops that already listen. Nothing listening yet
	// is Listen's to deal with: it reads the mark after it publishes
	// (abandonAfterPublish), and again before it starts any loop.
	port := e.abandonPort()
	if port == 0 {
		return
	}
	if h := testHookAbandonMarked.Load(); h != nil {
		(*h)()
	}
	e.abandonSockets(port)
}

// abandonAfterPublish is Listen's half of the pair with Abandon (celeris#1573):
// Abandon raises the mark and then reads the address and the loops' published
// listeners; Listen publishes the loops, the listeners (each loop before its
// ready) and the address, and then reads the mark, so one of the two always
// sees the other. A mark that is up at that point means an Abandon that ran in
// the start (and may have found nothing to shut): Listen shuts the listeners and
// the connections itself. Idempotent with Abandon's own pass.
func (e *Engine) abandonAfterPublish(port int) {
	if e.abandoned.Load() {
		e.abandonSockets(port)
	}
}

// abandonSockets shuts down, for port, every loop's listener (directly, from
// what the loop published) and then what each loop's epoll set holds,
// listeners first. Never waits for a loop or a handler. Safe to run twice,
// concurrently or not.
func (e *Engine) abandonSockets(port int) {
	var total abandon.Counts
	supported := true
	loops := e.loopSnapshot()
	// Every loop's listener, directly and before any set is read: the set of a
	// large table takes time to read, and the listeners are the one thing every
	// loop knows without it. The number and inode a loop published at its start
	// are checked on a duplicate (abandon.Shutdown), so a loop that has closed
	// the descriptor meanwhile, or a number the process has reissued, is left
	// alone; nothing here reads Loop.listenFD, which is the loop's own. The same
	// SHUT_RD as the walk's: the listener leaves the SO_REUSEPORT group and the
	// address is free at once. A listener not published (re-created after a
	// pause) is reached by the walk below.
	for _, l := range loops {
		if l == nil {
			continue
		}
		if r := l.listenRef.Load(); r != nil {
			total = total.Add(abandon.Shutdown(r.fd, r.ino, port))
		}
	}
	for _, l := range loops {
		if l == nil {
			continue
		}
		// The lock covers the duplication alone; the duplicate is the
		// loop's epoll instance for as long as this pass holds it.
		epfd := -1
		l.ctlMu.RLock()
		if !l.ctlClosed && l.epollFD >= 0 {
			if nfd, err := abandon.Dup(l.epollFD); err == nil {
				epfd = nfd
			}
		}
		l.ctlMu.RUnlock()
		if epfd >= 0 {
			// Each loop's listener is shut down before its connections
			// (abandon.ShutdownEpollSet): a listener left open for the whole
			// walk of a large table could queue connections meanwhile.
			c, ok := abandon.ShutdownEpollSet(epfd, port)
			_ = unix.Close(epfd)
			total = total.Add(c)
			supported = supported && ok
		}
	}
	if e.cfg.Logger != nil && total != (abandon.Counts{}) {
		e.cfg.Logger.Warn("epoll: Listen had not returned at the shutdown deadline (a handler is still running, or a peer is not taking its response): the listeners are released and the connections shut down, nothing is waited for",
			"listeners", total.Listeners, "connections", total.Conns, "procfs_readable", supported)
	}
}

// Sendfile implements engine.SendfileCapable using sendfile(2) (celeris#317).
// Writes `headers` via write(2) then transfers the file body to the socket
// via the kernel's zero-copy path. Returns the number of body bytes sent.
//
// The connection FD must be non-blocking (the epoll engine sets SOCK_NONBLOCK
// on accept). EAGAIN is surfaced to the caller, which defers the rest of the
// response to the next epoll_wait iteration. The source file is owned by
// the caller; the engine does not close it.
func (e *Engine) Sendfile(fdOut int, file *os.File, offset, length int64, headers []byte) (int64, error) {
	return sendfileH1(fdOut, file, offset, length, headers)
}

// loopSnapshot returns the loops Listen published, or nil before it has.
//
// Listen assigns e.loops and fills it under e.mu, so a reader that does not
// hold e.mu races with it, and can also see the slice before its elements are
// set (a nil *Loop). Every accessor that can run on another goroutine while
// Listen starts (Metrics, AdoptConn, StartTransplant, StopTransplant) reads
// the slice through here. The slice is never mutated once published, so the
// caller may range over the result without the lock. One uncontended lock
// per call; none of its callers is on the request path.
func (e *Engine) loopSnapshot() []*Loop {
	e.mu.Lock()
	loops := e.loops
	e.mu.Unlock()
	return loops
}

// NonMovableConns returns how many open connections a switch to another
// engine would leave on this one: detached streams (WebSocket, SSE) and
// HTTP/2 connections. The adaptive controller subtracts it from the open
// connection count before it decides to switch up, so that streams that would
// stay on this engine do not count as load the switch would move. It is a
// plain atomic read and is safe to call from any goroutine.
func (e *Engine) NonMovableConns() int64 {
	return e.nonMovableConns.Load()
}

// Metrics returns a snapshot of engine metrics.
//
// The loop count is read under e.mu (loopSnapshot): Metrics is public and a
// goroutine started before the server is up may call it while Listen
// publishes the loops (celeris#871, probatorium#481).
func (e *Engine) Metrics() engine.EngineMetrics {
	m := engine.EngineMetrics{
		RequestCount:       e.metrics.reqCount.Load(),
		ActiveConnections:  e.metrics.activeConns.Load(),
		AsyncRoutes:        e.asyncRoutes,
		AsyncPromotedConns: e.metrics.asyncPromoted.Load(),
		Workers:            len(e.loopSnapshot()),
		AcceptCount:        e.metrics.acceptCount.Load(),
		CloseCount:         e.metrics.closeCount.Load(),
		BytesRead:          e.metrics.bytesRead.Load(),
		BytesWritten:       e.metrics.bytesWritten.Load(),

		TransplantAdopted:           e.metrics.transplantAdopted.Load(),
		TransplantDetached:          e.metrics.transplantDetached.Load(),
		TransplantAdoptSlotOccupied: e.metrics.transplantSlotOccupied.Load(),
		TransplantHandoffRefused:    e.metrics.transplantHandoffRefused.Load(),
		TransplantDrainStopped:      e.metrics.transplantDrainStopped.Load(),
		TransplantStranded:          e.metrics.transplantStranded.Load(),
		TransplantAdoptRefused:      e.metrics.transplantAdoptRefused.Load(),

		TransplantSweepPasses:       e.metrics.sweep.passes.Load(),
		TransplantResidualDetached:  e.metrics.sweep.residual[resDetached].Load(),
		TransplantResidualH2:        e.metrics.sweep.residual[resH2].Load(),
		TransplantResidualPinned:    e.metrics.sweep.residual[resPinned].Load(),
		TransplantResidualUnstarted: e.metrics.sweep.residual[resUnstarted].Load(),
		TransplantResidualBusy:      e.metrics.sweep.residual[resBusy].Load(),
	}
	// ErrorCount and its eleven buckets, together, from one snapshot
	// (celeris#645).
	engine.FillErrorClasses(&m, e.metrics.errs.Snapshot())
	return m
}

// Type returns the engine type.
func (e *Engine) Type() engine.EngineType {
	return engine.Epoll
}

// BeginPauseAccept starts pausing accept and returns without waiting
// (celeris#662). Each loop sees the flag at the top of its next iteration,
// a few milliseconds later at most while it listens (adaptiveTimeoutMs caps
// the wait at 4 ms; measured 0.8 to 5.9 ms from the call to the closed
// listener, celeris#886 item 24), which is why it does not signal the wake
// eventfd, as io_uring's does for its 100 ms ring wait. Then, on its own
// thread, it clears TCP_DEFER_ACCEPT on its listener, keeps accepting and
// serving for the linger (about 1.5 s from that clear), and closes the
// listener once it has drained the accept queue. A connection whose
// handshake completed before the pause but which has sent nothing yet is
// promoted by the kernel during the linger and served like any other,
// instead of being reset by the close.
//
// It reads net.ipv4.tcp_synack_retries once, here. When that reads 0, the
// pausing listeners also get TCP_SYNCNT=1, without which the kernel would
// drop the connections it deferred instead of promoting them. PauseAccept
// starts its pause here; the adaptive engine starts the pause of the
// sub-engine a switch leaves with BeginHandOver.
func (e *Engine) BeginPauseAccept() {
	e.pause.Begin(e.cfg.Logger, "epoll")
	e.acceptPaused.Store(true)
}

// BeginHandOver is BeginPauseAccept for the sub-engine an adaptive switch
// leaves, while the other one takes the port over (celeris#1794). A listener
// with nothing to linger for (resource.Config.DisableDeferAccept) takes itself
// out of the draw for new connections (internal/capweight) and keeps accepting
// for deferlinger.HandOverGrace before it closes, instead of closing at once,
// and a listener the close gate held open waits that long once more after the
// gate opens. A BeginPauseAccept or PauseAccept that follows makes the pause an
// ordinary one again. It returns without waiting.
func (e *Engine) BeginHandOver() {
	e.pause.BeginHandOver(e.cfg.Logger, "epoll")
	e.acceptPaused.Store(true)
}

// PauseAccept stops accepting new connections. It is BeginPauseAccept
// followed by a wait that returns once every loop has closed its listen
// socket, so the SO_REUSEPORT group has shed this engine; or once a
// ResumeAccept has withdrawn the pause; or once every loop has exited; or,
// best effort, one second after the linger should have ended.
//
// So it takes about 1.5 s, the linger, and the engine keeps admitting
// connections meanwhile: that is how a connection that completed its
// handshake before the pause but had not sent its request yet is served
// rather than reset (celeris#662, celeris#675). Connections already
// accepted continue to be served, and those still in a loop's accept queue
// at the close are accepted and served too. A listener built with
// resource.Config.DisableDeferAccept has nothing to linger for and closes
// at once.
func (e *Engine) PauseAccept() error {
	e.BeginPauseAccept()
	e.mu.Lock()
	loops := append([]*Loop(nil), e.loops...)
	e.mu.Unlock()
	if len(loops) == 0 {
		return nil
	}
	deadline := time.Now().Add(max(deferlinger.Linger(), 0) + time.Second)
	for {
		// Take the channel BEFORE reading the flags: a loop that closes
		// its listener after the read below closes this channel, so the
		// wait cannot miss it (deferlinger.PauseState.Changed).
		changed := e.pause.Changed()
		if !e.acceptPaused.Load() {
			return nil // a ResumeAccept withdrew the pause
		}
		allClosed := true
		for _, l := range loops {
			if !l.listenFDClosed.Load() && !l.exited.Load() {
				allClosed = false
				break
			}
		}
		if allClosed {
			return nil
		}
		// Blocks until a loop closes its listener or exits, a resume, or
		// the re-check (deferlinger.WaitRecheck), instead of polling every
		// millisecond through the linger (celeris#662 review: ~1,500
		// wakeups per pause, 65-73 ms of CPU on an idle io_uring engine).
		if !deferlinger.WaitChanged(changed, deadline) {
			return nil // best-effort: do not surface the timeout, the FD will close shortly
		}
	}
}

// ResumeAccept starts accepting new connections again.
// Wakes any suspended loops so they re-create listen sockets.
func (e *Engine) ResumeAccept() error {
	e.acceptPaused.Store(false)
	// A PauseAccept still waiting returns now: its pause is withdrawn.
	e.pause.Notify()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, l := range e.loops {
		// Re-arm the close-confirmation flag so a subsequent Pause cycle
		// blocks on the new listen FD rather than the previously-closed
		// one. A loop that has exited is re-armed too, and has nothing to
		// close again: PauseAccept counts it by exited.
		l.listenFDClosed.Store(false)
		l.wakeIfSuspended()
		// A loop that has not parked closed its listener at the pause and
		// went back to epoll_wait, which is 500 ms long with no listener;
		// its 25 ms timerfd (every loop has one since celeris#1194) ends the
		// wait sooner, but only at the next tick. That is a loop that holds a
		// connection, and also an idle one just after the pause (it parks at
		// the iteration after the close). wakeIfSuspended does not reach it:
		// the wake eventfd, which is in the epoll set, does (celeris#886). A
		// leaf lock and one write(2); a loop that is running just reads the
		// counter at its next wakeup.
		l.wakeFD.Signal()
	}
	return nil
}

// wakeIfSuspended ends a DRAINING→SUSPENDED park: if the loop is parked, close
// its wake channel, give it a fresh one and clear suspended. Safe from any
// goroutine; a no-op on a loop that is running. A running loop (one that
// holds a connection, or has not yet reached the park) is reached by the wake
// eventfd instead, which ResumeAccept signals after this call (celeris#886).
//
// The park waits on a Go channel, not in epoll_wait, so an eventfd write does
// not end it — only this does. ResumeAccept is one caller. AdoptConn is
// another: it arrives from another goroutine while the loop has no connection
// and no listener to wake it for, and without the kick a standby loop slept
// through the adoption until the next ResumeAccept — forever, if the engine
// stayed the standby — while the source already counted the hand-off done
// (celeris#658). RegisterConn is the third: a driver conn registered on a
// parked loop is in the epoll set of a loop that is not in epoll_wait, and its
// bytes would wait for the same ResumeAccept (celeris#885 item 39).
//
// No wakeup can be lost. A waker publishes its work — sets the flag the park
// watches — BEFORE it takes wakeMu, and the loop re-checks those flags UNDER
// wakeMu before it sets suspended. The mutex serialises the two: if the loop's
// check runs first, the waker finds suspended set and closes wake; if the
// waker's runs first, the flag is already set and the loop does not park.
//
// Lock order: e.mu → wakeMu (ResumeAccept) is the only nesting. wakeMu is a
// leaf — nothing is acquired while it is held — so no caller may hold adoptQMu
// or detachQMu when it calls this.
func (l *Loop) wakeIfSuspended() {
	l.wakeMu.Lock()
	if l.suspended.Load() {
		close(l.wake)
		l.wake = make(chan struct{})
		l.suspended.Store(false)
	}
	l.wakeMu.Unlock()
}

var (
	_ engine.Engine           = (*Engine)(nil)
	_ engine.AcceptController = (*Engine)(nil)
	_ engine.Abandoner        = (*Engine)(nil)
)

// Addr returns the bound listener address.
func (e *Engine) Addr() net.Addr {
	if p := e.addr.Load(); p != nil {
		return *p
	}
	return nil
}
