//go:build linux

package adaptive

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/epoll"
	"github.com/goceleris/celeris/internal/engine/iouring"
	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/platform"
	"github.com/goceleris/celeris/internal/probe"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

var (
	_ engine.Engine           = (*Engine)(nil)
	_ engine.SwitchFreezer    = (*Engine)(nil)
	_ engine.AcceptController = (*Engine)(nil)
	_ engine.Abandoner        = (*Engine)(nil)
)

// Engine is an adaptive meta-engine that switches between io_uring and epoll.
//
// The two sub-engine slots map to a fixed protocol direction the controller
// keys off: primary is ALWAYS the epoll engine (the controller's
// activeIsPrimary==true means epoll is active) and secondary is ALWAYS the
// io_uring engine. On the public New() path only the START engine is built
// eagerly; the other slot stays nil until the first switch actually needs it
// (see buildStandby + performSwitch). Under the default policy the start engine
// is epoll, so the io_uring standby is built lazily — and only if a sustained
// high-concurrency ramp promotes new conns to it; an engine that never switches
// never constructs its standby, so that heap never exists. newFromEngines
// (tests) populates BOTH slots eagerly, exercising the standby-already-exists
// switch path.
//
// Lifecycle: the engine starts on epoll under the default policy, promotes
// NEW connections to io_uring once a sustained high-concurrency ramp develops,
// and sends new connections back to epoll after a sustained idle (60 s at no
// more than one request and 16 KiB a second, under the down threshold of
// connections: a switch moves where new connections land: HTTP/1 keep-alives at
// a clean request boundary follow it, and the connections that do not stay on
// the engine that holds them and keep being served). Live switching is the
// most complex path in this package and has historically been the source of
// rare, hard-to-reproduce issues; the SwitchRejectedCount /
// EngineMetrics.AdaptiveSwitches counters exist so a throughput anomaly can be
// correlated with switching activity. CELERIS_ADAPTIVE_START=epoll|iouring
// chooses only the engine it STARTS on (see chooseStartEngine, the variable's
// only reader); the controller still switches afterwards. Operators who need
// fully deterministic behaviour should pin a single engine with Config.Engine
// (Epoll or IOUring) instead. For benchmarking, run the adaptive columns
// multiple times: a rare switch transient can skew a single pass.
type Engine struct {
	// primary and secondary are written only by New and by performSwitch's
	// two slot-publish blocks, which hold mu, switchMu and slotsMu together
	// (in that order, slotsMu innermost). A reader holds either mu or
	// slotsMu: Shutdown and performSwitch take mu, and Metrics takes slotsMu
	// alone, because performSwitch holds mu across the incoming engine's
	// listener wait (celeris#683) and runEvalLoop holds switchMu across
	// evaluate, which writes log records through the configured Logger, and
	// Metrics must sit behind neither (celeris#886). slotsMu is a leaf: only
	// those two blocks, Metrics, Abandon and Shutdown's raiseSubEngineFlags
	// take it, and nothing is logged or called while it is held, so a Logger
	// handler that calls Metrics (what Server.EngineInfo does) cannot
	// deadlock on it.
	primary   engine.Engine // epoll  (nil until built when it is the lazy standby)
	secondary engine.Engine // io_uring (nil until built when it is the lazy standby)
	active    atomic.Pointer[engine.Engine]
	ctrl      *controller
	cfg       resource.Config
	handler   stream.Handler
	addr      atomic.Pointer[net.Addr]
	mu        sync.Mutex
	switchMu  sync.Mutex // protects evaluate + performSwitch coordination
	slotsMu   sync.Mutex // leaf: guards the primary/secondary slots against Metrics; see the field comment on primary
	// abandoned, standbyMu and standbys (celeris#1573). standbys holds every
	// lazy standby buildAndStartStandby has built, recorded BEFORE its Listen
	// goroutine starts, so that Abandon reaches a standby a switch is still
	// starting (not yet in a slot: the switch publishes it only after it has
	// bound). standbyMu is a leaf of its own, NOT slotsMu: a switch that waits
	// behind slotsMu to publish (a Metrics poll, a test) must not hold up the
	// record that precedes its Listen. abandoned goes up FIRST in Abandon, before
	// any lock; buildAndStartStandby reads it without a lock before it builds
	// (a cheap early exit) and again under standbyMu where it records, and that
	// second read decides: Abandon stores the flag and then takes standbyMu to
	// read the list, the record takes standbyMu and then reads the flag, so a
	// record that read the flag down finished before Abandon took the lock, and
	// Abandon's list holds the standby; one that read it up starts nothing. A
	// standby that bound after the flag is reported as stopped, not published.
	// Cold: read and written by Abandon and by a standby's build only.
	abandoned atomic.Bool
	standbyMu sync.Mutex
	standbys  []engine.Engine
	// shutdownCtx is the ctx of the latest Shutdown, stored FIRST in Shutdown,
	// before any lock, and never cleared (an Engine is not reused after
	// Shutdown). It is the mark that a shutdown has begun, read without e.mu:
	// Shutdown raises the sub-engines' flags (every HTTP/1 response says
	// Connection: close, celeris#884) right after storing it, from the slots
	// read under slotsMu and the standbys read under standbyMu, never waiting
	// for e.mu, which a switch can hold for seconds. The two places that can
	// put an engine where Shutdown's reads miss it read the mark after they
	// have put it there: buildAndStartStandby under standbyMu, after it records
	// a standby (it then raises that standby's flag itself), and performSwitch
	// before it commits (it then gives the switch up). Either Shutdown's read
	// finds the engine or that read finds the mark, as with abandoned above.
	// The ctx is the budget each sub-engine's Shutdown is handed, the same one
	// Shutdown hands them later. Cold: read by Shutdown and by a switch only.
	shutdownCtx atomic.Pointer[context.Context]
	frozen      atomic.Bool
	logger      *slog.Logger

	// startType is the engine type chosen for the eager start engine. The
	// standby is the other type; buildStandby constructs it on demand.
	startType engine.EngineType

	// buildStandby constructs the LAZY standby sub-engine on first switch.
	// It captures cfg + handler (+ cpuMon for the sampler symmetry) and is
	// nil on the newFromEngines (tests) path where both engines are eager.
	buildStandby func() (engine.Engine, error)

	// listenCtx / listenWG are captured by Listen so performSwitch can start a
	// freshly-built standby's Listen goroutine under the SAME context and wait
	// group as the active engine. Shutdown then joins it implicitly via the
	// wait group (wg.Wait in Listen) — a never-built standby added nothing to
	// the group, so there is nothing to join. Guarded by mu (performSwitch
	// holds mu across the whole switch; Listen sets these once under mu).
	listenCtx context.Context
	listenWG  *sync.WaitGroup

	// standbyCancels holds the cancel func of each lazily built standby's child
	// context (celeris#656) — at most one per slot, so at most two for the life
	// of the engine. buildAndStartStandby cancels a standby it gives up on
	// itself and appends the cancel of one it hands back, so a standby that is
	// still running always has a handle here and Shutdown does not depend on
	// the Listen context alone to stop it. Guarded by mu, like the slots.
	standbyCancels []context.CancelFunc

	// freezeCooldown is the duration to suppress further switches after a switch.
	// Zero means no cooldown (default).
	freezeCooldown time.Duration

	// listenMu guards listenCancel/listenDone, which let Shutdown deterministically
	// stop and JOIN the evaluation-loop goroutine started by Listen. Without
	// this, Shutdown could return (sub-engines stopped) while the eval loop is
	// still mid-Sample on the CPU monitor the server is about to close.
	listenMu     sync.Mutex
	listenCancel context.CancelFunc
	listenDone   chan struct{}

	// lateShutdowns counts the goroutines that a Shutdown which gave up on its
	// ctx left queued for mu (lockForShutdown), and lateIdle is the channel
	// that is closed when the count falls back to zero; it is nil while the
	// count is zero. Both are guarded by listenMu. While one is queued, a
	// later Shutdown queues none (celeris#886 item 15).
	lateShutdowns int
	lateIdle      chan struct{}

	// shuttingDown is set under mu by Shutdown, in the same critical section that
	// snapshots the sub-engines it shuts down (celeris#877). performSwitch checks
	// it under mu and does nothing once it is set, so no standby is built after a
	// snapshot that would never shut it down.
	shuttingDown bool

	// freezeState synchronises the three counters below. The counters are
	// atomic so read-only checks (performSwitch) stay lock-free, but any
	// mutation that may flip frozen must hold this mutex to avoid races
	// where two goroutines observe counters==0 and simultaneously transition
	// frozen in opposite directions.
	freezeState     sync.Mutex
	userFreezes     atomic.Int32 // calls to FreezeSwitching not yet matched by UnfreezeSwitching
	driverFDs       atomic.Int32 // driver FDs currently registered via the provider
	cooldownFreezes atomic.Int32 // post-switch cooldown timers currently holding the freeze
	// resumeAborts counts the switches aborted because the incoming engine could
	// not prepare its listeners (abortResume), every one; resumeLogAt is when the
	// next of them is logged, one line per backoff period (under mu).
	resumeAborts   atomic.Uint64
	resumeLogAt    time.Time
	switchRejected atomic.Uint64 // telemetry: how many switches were blocked by driver FDs or by the connection limit

	// listenWait counts what performSwitch's wait for the incoming engine's
	// listener did (celeris#683, listenwait.go).
	listenWait listenWaitCounters

	// switchesTotal is the monotonic count of SUCCESSFUL epoll⇄io_uring
	// switches (committed via active.Store). Rejected switches (driver FDs
	// live, aborted lazy build) never increment it. Surfaced on Metrics as
	// EngineMetrics.AdaptiveSwitches.
	switchesTotal atomic.Uint64

	// userPaused is set by PauseAccept and cleared by ResumeAccept: the caller
	// has paused accepting on this engine, and a switch must keep it paused
	// (see accept.go). pauseRefusalLogged limits the refusal a switch that
	// would need a new standby makes while it is set to one log line per
	// pause. Both are guarded by mu.
	userPaused         bool
	pauseRefusalLogged bool

	// acceptMu serialises PauseAccept and ResumeAccept with each other, and is
	// held across PauseAccept's wait. Lock order: acceptMu, then mu. A switch
	// never takes it.
	acceptMu sync.Mutex

	// portHold keeps cfg.Addr's port bound, to a socket that never listens,
	// from New until Listen returns (celeris#616, celeris#886 item 19; see
	// holdPort), or until Shutdown, whichever comes first: the sub-engines bind
	// their own sockets beside it, and it stays bound while their listeners
	// are closed in a switch (DisableDeferAccept). nil on the pre-bound-listener
	// path, after releasePortHold, and when New could not bind the address.
	portHold atomic.Pointer[os.File]

	// limiter is the one server-wide connection limiter of Config.MaxConns,
	// handed to both sub-engines (the standby is built later by a closure that
	// holds the same pointer), so that a switch can neither reset nor double the
	// count. Nil when the user set no limit.
	limiter *limit.Limiter

	// limitDeferLogged: the Info line of a switch deferred at Config.MaxConns
	// was written for the episode in progress (one line per episode, not one per
	// recommendation). Cleared once a switch finds headroom.
	limitDeferLogged atomic.Bool

	// cancelBlockLogged: the Warn of a switch back refused for want of an
	// async-cancel answer has been written (once).
	cancelBlockLogged atomic.Bool

	// refused is New's address check's refusal (celeris#1589), returned by
	// Listen before the start engine binds anything; nil otherwise.
	refused error
}

// ioUringViable reports whether io_uring is worth running at all on this host:
// the probed tier must be available at all, the kernel must expose the fast
// tier AND RLIMIT_MEMLOCK must be able to fund the requested worker count.
//
//   - Availability: iouring.New refuses to build an engine when the probed
//     IOUringTier is None ("io_uring not available on this system"), and the
//     probe reports None when CELERIS_MAX_IOURING_TIER caps it there (or when
//     io_uring is missing or blocked). The kernel-version test below cannot see
//     that: the cap clears the feature flags but not KernelMajor/KernelMinor, so
//     on a 6.10+ kernel the "bundles era" branch alone used to call io_uring
//     viable, and every promotion then failed to build it and backed off with
//     a WARN (celeris#679). Checked first, with iouring.New's own predicate, so
//     the two cannot disagree. iouring.New also refuses every kernel before
//     5.19, and from 5.19 one that rejects the IORING_ASYNC_CANCEL flags
//     (celeris#682, celeris#872). The kernel test below already rules the
//     kernels before 5.19 out by version; one that passes it and still rejects
//     the flags fails the build like any other: a start engine falls back to
//     epoll, a standby build is backed off (celeris#656).
//
// The other two are the t0-knowable disqualifiers from the epoll-vs-io_uring
// sweep:
//
//   - Kernel/feature: io_uring loses to epoll on old kernels (missing the
//     fast-path setup flags); require the "bundles" era (>6.10) OR the 6.1+
//     fast tier (DEFER_TASKRUN + SINGLE_ISSUER + MULTISHOT_RECV + PROVIDED_BUFFERS).
//   - Memlock: io_uring's provided-buffer rings need locked pages per worker
//     (minMemlockPerWorker). If RLIMIT_MEMLOCK can't fund the workers the
//     engines will start (startedLoops: the requested count, or the shorter
//     big.LITTLE plan), io_uring caps to a fraction of them and its
//     throughput collapses; epoll does not memlock buffer rings, so it keeps
//     all workers. In that case io_uring is never the right engine.
func ioUringViable(p engine.CapabilityProfile, cfg resource.Config) bool {
	if !p.IOUringTier.Available() {
		return false
	}
	bundlesEra := p.KernelMajor > 6 || (p.KernelMajor == 6 && p.KernelMinor >= 10)
	fastTier := p.DeferTaskrun && p.SingleIssuer && p.MultishotRecv && p.ProvidedBuffers
	if !bundlesEra && !fastTier {
		return false
	}
	// The loops the engines START, not the request: iouring.planWithinMemlock
	// caps the plan, and on a big.LITTLE host the plan is shorter than the
	// request (celeris#886 item 30). Comparing the request kept the engine off
	// io_uring for a ceiling between the plan and the request.
	wantWorkers := startedLoops(cfg.Resources.Resolve().Workers, cfg.Resources.Workers > 0)
	if maxW := maxWorkersForMemlock(); maxW != -1 && maxW < wantWorkers {
		return false
	}
	return true
}

// planLoopCPUs is the platform's CPU plan, the one the sub-engines plan their
// loops from, behind a var so tests can stand in a big.LITTLE host.
var planLoopCPUs = platform.PlanWorkerCPUsFor

// startedLoops is how many loops the engines will start for a request of
// `requested` workers (explicit: Config.Resources.Workers was set by the
// user): the length of the platform's CPU plan. On a big.LITTLE host that is
// one loop per non-little CPU, fewer than GOMAXPROCS (celeris#1036, #1049); on
// a host of alike CPUs it is `requested`. The plan is made without the
// listen address, so the rx-port rule that may leave a few more CPUs out is
// not applied: the count is the upper bound of what the engines start, and the
// memlock test below never says "viable" for fewer loops than they start. It
// plans on the CPU affinity of the thread that calls New, the sub-engines on
// the one that calls Listen (sched_getaffinity is per thread): they differ
// only if an application narrows the mask of one thread.
func startedLoops(requested int, explicit bool) int {
	return len(planLoopCPUs(requested, explicit, "").CPUs)
}

// maxWorkersForMemlock is the io_uring memlock worker-ceiling probe behind a var
// so tests can inject a low cap without mutating the process RLIMIT_MEMLOCK.
var maxWorkersForMemlock = iouring.MaxWorkersForMemlock

// chooseStartEngine selects which sub-engine the adaptive meta-engine starts
// (and builds eagerly), from facts knowable at Listen() time only.
//
// The workload's concurrency, which decides which engine wins, is unknowable
// here: no connection exists yet. So the start decision looks only at what is
// known now, with a safe default:
//
//  1. env override CELERIS_ADAPTIVE_START=iouring|epoll (operator escape hatch).
//  2. io_uring not viable (old kernel / missing fast tier / memlock too low) → epoll.
//  3. configured Protocol == H2C → epoll (io_uring's win is h1-small-payload only;
//     h2c never benefits — its framing/HPACK cost dwarfs the engine delta).
//  4. explicit operator WorkloadHint == HighConcurrency → io_uring (the ONLY
//     input that can express a high-concurrency expectation up front).
//  5. DEFAULT → epoll. Every server ramps from zero connections, i.e. the
//     low-concurrency regime where epoll wins on throughput AND tail latency;
//     the runtime switch then promotes new conns to io_uring if sustained
//     high load develops.
//
// This flips the previous default (io_uring on modern kernels): io_uring now
// wins the start only on an explicit high-concurrency hint, because the
// benchmark-shaped "saturating burst at t0" is the only case where defaulting
// io_uring helps, and it costs the common low/mid-conc + latency cases.
func chooseStartEngine(p engine.CapabilityProfile, cfg resource.Config) engine.EngineType {
	switch os.Getenv("CELERIS_ADAPTIVE_START") {
	case "iouring":
		return engine.IOUring
	case "epoll":
		return engine.Epoll
	case "auto", "":
		// fall through to the policy below
	default:
		// Unknown value: fall through to auto rather than fail hard.
	}

	if !ioUringViable(p, cfg) {
		return engine.Epoll
	}
	if cfg.Protocol == engine.H2C {
		return engine.Epoll
	}
	if cfg.Resources.WorkloadHint == resource.WorkloadHighConcurrency {
		return engine.IOUring
	}
	return engine.Epoll
}

// New creates a new adaptive engine. Only the START engine is built and
// Listen'd eagerly; the other engine (the standby) is constructed lazily on the
// first switch that actually needs it. The start engine is chosen by
// chooseStartEngine from the probed io_uring capabilities (feature-gated, with a
// CELERIS_ADAPTIVE_START env override).
//
// Both sub-engines bind the SAME SO_REUSEPORT port so the adaptive switch is
// transparent: the address is pinned to a concrete host:port up front and the
// lazily-built standby reuses it. Building only the start engine eliminates
// the parked standby's GC-rooted heap — on a modern kernel that starts on
// io_uring and never reverts, the epoll standby is never constructed (≈0
// standby tax).
//
// Pre-bound listeners (Server.StartWithListener, socket activation, graceful
// restart) are handed to the START sub-engine, which owns them: epoll and
// io_uring both close the supplied listener in Listen and rebind their own
// SO_REUSEPORT sockets on its address. The standby is built later, from the
// address alone, and joins that group. See the address-resolution block below.
//
// Without a pre-bound listener, New binds Config.Addr (a ":0" port becomes a
// concrete one) and keeps it bound, without listening, so that no other socket
// can take the port in between (celeris#616). The sub-engines bind their own
// sockets on it beside the hold, and the hold stays bound while Listen runs,
// like the port hold of the epoll and io_uring engines, so the port is not
// free while a switch has closed the outgoing engine's listeners and the
// incoming engine's are not up yet (DisableDeferAccept; celeris#886 item 19).
// Listen gives it back when it returns, started or not; Shutdown gives it back
// as it begins, which can be before Listen returns, and is the only release
// for an engine that was never started.
// An Engine that is built and not started must therefore be shut down: one that
// is dropped instead keeps the port bound until the garbage collector finalizes
// the descriptor. The hold accepts no connections, so a dial before Listen is
// refused. While the port still has the leftover sockets of an earlier
// listener without SO_REUSEPORT (the TIME_WAIT ends of a net/http server's
// connections, say) the kernel allows no stricter hold than one that sockets
// with SO_REUSEADDR can bind beside; when the port cannot be held at all, New
// logs a warning and the start engine binds the address as given.
//
// cpuMon is an engine.CPUMonitor (the public interface); when non-nil it
// supplies the live sampler with CPU utilization data so the io_uring bias can
// fire in the empirical sweet spot. External callers can pass their own
// implementation or the built-in /proc/stat monitor. Pass nil for tests or
// when CPU monitoring is not available; the sampler degrades gracefully with
// CPUUtilization=0 in the snapshot.
func New(cfg resource.Config, handler stream.Handler, cpuMon engine.CPUMonitor) (*Engine, error) {
	cfg = cfg.WithDefaults()
	// The one server-wide connection limiter of Config.MaxConns, handed to both
	// sub-engines (the standby is built later by a closure that holds the same
	// pointer), so that a switch can neither reset nor double the count. Nil
	// when the user set no limit.
	lim := cfg.ConnLimit()
	if errs := cfg.Validate(); len(errs) > 0 {
		return nil, fmt.Errorf("config validation: %w", errs[0])
	}

	// Both sub-engines must serve the SAME concrete host:port — the switch is
	// only transparent because the standby joins the active engine's
	// SO_REUSEPORT group on that exact address — and each sub-engine's every
	// worker binds cfg.Addr independently (epoll.createListenSocket per loop,
	// io_uring per worker), so a ":0" that reached them would scatter workers
	// across different ephemeral ports. The address therefore has to be
	// decided here, and there are two mutually exclusive ways to decide it.
	//
	// A pre-bound Listener has ALREADY decided it. Binding cfg.Addr here as
	// well (resolvePort, before celeris#616) invented a SECOND, different
	// port, wrote it into cfg.Addr, and the sub-engine constructor then
	// rejected the pair it had just been handed ("ambiguous configuration:
	// Addr=... but Listener is bound to ...") — so the default engine could
	// not start via Server.StartWithListener at all (celeris#614). The
	// listener is the source of truth; holdPort must not run.
	//
	// Without a listener, holdPort decides the port AND keeps it: it returns
	// a bound, non-listening SO_REUSEPORT socket that stays bound while
	// Listen runs (Listen closes it as it returns, Shutdown as it begins), so
	// no socket but an SO_REUSEPORT one of this user's can bind the port
	// between New and the start engine's bind in Listen, or in the gap of a
	// switch that closes the outgoing engine's listeners (celeris#616,
	// celeris#886 item 19). When sockets an earlier listener left on the
	// port rule that hold out, the hold taken instead still refuses every
	// socket without SO_REUSEADDR (see holdPort). Every return from New below
	// that does not hand the socket to the engine closes it.
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var hold *os.File
	// exclusiveHold: New holds the port with the exclusive hold, which refuses
	// every later probe, so the start engine need not check again
	// (celeris#1589).
	exclusiveHold := false
	var refused error
	defer func() {
		if hold != nil {
			_ = hold.Close()
		}
	}()
	switch {
	case cfg.Listener != nil:
		lnAddr, err := reusePortAddr(cfg.Listener)
		if err != nil {
			return nil, err
		}
		cfg.Addr = lnAddr
	case cfg.Addr != "":
		// celeris#1589: refuse an address another socket already listens
		// on, once, here, before the hold is taken (a probe cannot bind
		// beside the exclusive hold, nor the hold beside a probe), unless
		// the config shares it on purpose. Never at a switch or a resume.
		// The refusal is returned by Listen, before the start engine binds:
		// an address conflict surfaces from Listen, as it did when the start
		// engine's bind reported it, and as it does on epoll and io_uring. No
		// hold is taken, and the address is left as given.
		unlock := func() {}
		if !cfg.ReusePort {
			u, err := checkAddr(cfg.Addr)
			if err != nil {
				refused = err
				break
			}
			unlock = u
		}
		resolved, h, exclusive, err := holdPort(cfg.Addr)
		unlock()
		if err != nil {
			// The address is left as given, as it was when net.Listen could
			// not bind it either (see holdPort). The start engine binds that
			// literal address, whose family can differ from the one the holds
			// tried (":P" binds IPv4 0.0.0.0:P, the holds tried [::]:P): its
			// bind fails with its own error, or succeeds with no hold taken.
			logger.Warn("adaptive engine: cannot hold the port until Listen; the start engine binds the address as given",
				"addr", cfg.Addr, "error", err)
			break
		}
		if !exclusive {
			logger.Debug("adaptive engine: port held shared (SO_REUSEADDR): sockets of an earlier listener without SO_REUSEPORT are still on it",
				"addr", resolved)
		}
		cfg.Addr, hold = resolved, h
		exclusiveHold = exclusive
	}

	// probe.Probe() reads kernel version + io_uring setup feature bits WITHOUT
	// constructing an engine, so it is cheap enough for the start decision.
	profile := probe.Probe()
	startType := chooseStartEngine(profile, cfg)

	sampler := newLiveSampler(cpuMon)

	// Only ONE listener ever arrives, so only ONE sub-engine may receive it:
	// the START engine, which consumes it in Listen (closes it and rebinds its
	// own SO_REUSEPORT sockets on the same address, making it the group's
	// first member). The standby is built later — possibly minutes later, on
	// the first switch — and binds by address, joining the group the start
	// engine created.
	//
	// Clearing it for the standby is deliberate, not incidental. A *net.TCPListener
	// happens to survive the alternative (its Addr() still answers after Close
	// and a second Close is a no-op error), but that is an accident of the
	// stdlib type, and net.Listener is an interface: a socket-activation or
	// inherited-fd wrapper is under no obligation to keep answering Addr()
	// after it has been closed, and the standby would be asking it minutes
	// after the start engine closed it. The standby has the address it needs;
	// it must not reach for a socket that is not its own.
	//
	// This is also why the caller's listener does NOT need SO_REUSEPORT set:
	// it is never in the group. It is closed before the start engine binds,
	// and the sockets that form the group are all created by the sub-engines
	// with SO_REUSEPORT (see epoll/iouring createListenSocket). The only
	// listener shape adaptive genuinely cannot serve is a non-TCP one, and
	// reusePortAddr above rejects that at New() rather than at switch time.
	//
	// The caller's ReusePort turns the capacity weighting off for both
	// sub-engines: the group may hold other processes' listeners. Read before
	// the lines below set ReusePort for the adaptive engine's own reasons,
	// which resource.Config.CapacityWeighted does not count.
	if cfg.ReusePort {
		cfg.DisableCapacityWeighting = true
	}
	startCfg := cfg
	standbyCfg := cfg
	standbyCfg.Listener = nil
	// celeris#1589: the sub-engines never check the address themselves. New
	// has checked it above, and a sub-engine that probed would find the other
	// one's listeners at a switch and refuse to start. The one exception is a
	// start engine given a pre-bound Listener: New took no hold and ran no
	// check for it, and the start engine's Listen closes the listener first,
	// then checks as a standalone engine does, with the caller's ReusePort.
	//
	// The other exception closes the gap of a shared hold (or none): taken
	// beside the TIME_WAIT ends of a listener without SO_REUSEPORT, the hold
	// has SO_REUSEADDR and does not refuse another server's probe, so a second
	// server could pass its check between this New and this engine's Listen.
	// There the start engine checks again in its Listen, under the process's
	// lock of the port and right before its loops bind (a probe binds beside
	// the shared hold, so the hold never trips it): another server that
	// started listening since New is found then, and this start is refused.
	standbyCfg.ReusePort = true
	if cfg.Listener == nil && (exclusiveHold || cfg.ReusePort) {
		startCfg.ReusePort = true
	}

	// Constructors for each slot. The standby's constructor is stored on the
	// Engine and only invoked on the first switch. The io_uring constructor
	// does not take cpuMon (iouring.New has no such parameter); cpuMon already
	// feeds the shared sampler via newLiveSampler above.
	buildEpoll := func(c resource.Config) (engine.Engine, error) {
		eng, err := epoll.NewWithLimiter(c, handler, lim)
		if err != nil {
			return nil, fmt.Errorf("epoll sub-engine: %w", err)
		}
		return eng, nil
	}
	buildIOUring := func(c resource.Config) (engine.Engine, error) {
		eng, err := iouring.NewWithLimiter(c, handler, lim)
		if err != nil {
			return nil, fmt.Errorf("io_uring sub-engine: %w", err)
		}
		return eng, nil
	}

	e := &Engine{
		// standbyCfg, not startCfg: cfg is only read for logging, and holding
		// the listener here would pin a closed socket for the engine's life.
		cfg:       standbyCfg,
		handler:   handler,
		logger:    logger,
		startType: startType,
		limiter:   lim,
		refused:   refused,
	}

	var startEngine engine.Engine
	if startType == engine.IOUring {
		// io_uring is the eager start; epoll is the lazy standby.
		// io_uring construction can fail on a kernel that probed as capable
		// but cannot actually set up the ring (e.g. low RLIMIT_MEMLOCK). Fall
		// back to starting on epoll rather than failing New outright.
		eng, err := buildIOUring(startCfg)
		if err != nil {
			// iouring.New failed before Listen, so it never touched the
			// listener: epoll still gets it as the start engine.
			logger.Warn("io_uring start engine unavailable, falling back to epoll start", "error", err)
			e.startType = engine.Epoll
			eng, err = buildEpoll(startCfg)
			if err != nil {
				return nil, err
			}
			startEngine = eng
			e.primary = eng
			e.buildStandby = func() (engine.Engine, error) { return buildIOUring(standbyCfg) }
		} else {
			startEngine = eng
			e.secondary = eng
			e.buildStandby = func() (engine.Engine, error) { return buildEpoll(standbyCfg) }
		}
	} else {
		// epoll is the eager start; io_uring is the lazy standby.
		eng, err := buildEpoll(startCfg)
		if err != nil {
			return nil, err
		}
		startEngine = eng
		e.primary = eng
		e.buildStandby = func() (engine.Engine, error) { return buildIOUring(standbyCfg) }
	}

	// The controller needs BOTH engine TYPES to decide switch direction even
	// while the standby engine is nil, but it only ever dereferences the
	// ACTIVE engine (activeEngine()). Pass the start engine for the active slot
	// and nil for the lazy standby slot — newController stores them; activeIsPrimary
	// records which slot the start engine occupies (primary==epoll).
	e.ctrl = newController(e.primary, e.secondary, sampler, logger)
	e.ctrl.state.activeIsPrimary = e.startType == engine.Epoll
	// Enable the conns-per-worker switches ONLY on the epoll-start path with
	// io_uring viable and a non-h2c protocol. Rationale from the sweep:
	//   - When we START on epoll (the new default), a sustained high-concurrency
	//     ramp should promote NEW connections to io_uring (it wins from ~12 conns/
	//     worker for h1 small payloads). The switch routes new SYNs, and drains
	//     idle HTTP/1 keep-alives at a clean request boundary onto io_uring; the
	//     other conns stay on epoll and are served there.
	//   - When we START on io_uring there is nothing better to switch UP to, and
	//     the owner's scope for the switch back is the epoll-start path, so
	//     leave switching OFF there (the always-on error-revert still applies).
	//   - h2c never benefits from io_uring, so never switch up for it.
	// The same flag scopes the switch back (loadDownRevert, below).
	e.ctrl.connSwitchEnabled = e.startType == engine.Epoll &&
		ioUringViable(profile, cfg) &&
		cfg.Protocol != engine.H2C
	// The load-driven switch back to epoll is on, within connSwitchEnabled's
	// scope: new connections return to epoll when the active io_uring engine
	// has been idle for the idle window (below) with fewer than 12 connections
	// per loop, after the cooldown, while the always-on io_uring error-revert
	// also returns us to epoll. Idle HTTP/1.1 keep-alive connections are handed
	// to epoll. The others stay on io_uring and are served there.
	e.ctrl.loadDownRevert = true
	// ... but only after a sustained idle (controller.go defaultIdleWindow), not
	// two low ticks: a gap between requests or cells, and load that is still
	// running, leave the server on io_uring, as v1.5.11 did.
	e.ctrl.idleWindow = defaultIdleWindow
	e.ctrl.idleMaxRequestsPerSec = idleMaxRequestsPerSec
	e.ctrl.idleMaxBytesPerSec = idleMaxBytesPerSec
	// The up point depends on the shape of the load (controller.go upPoint).
	e.ctrl.enableShapeUpPoints()

	e.active.Store(&startEngine)
	e.portHold.Store(hold)
	hold = nil // the engine owns it now; the deferred close must not run
	return e, nil
}

// newFromEngines creates an adaptive engine from pre-built engines (for
// testing). BOTH slots are populated eagerly and buildStandby is left nil, so
// performSwitch exercises the "standby already exists" path (no lazy build).
func newFromEngines(primary, secondary engine.Engine, sampler TelemetrySampler, cfg resource.Config) *Engine {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	e := &Engine{
		primary:   primary,
		secondary: secondary,
		cfg:       cfg,
		logger:    logger,
		startType: engine.Epoll,
	}

	e.ctrl = newController(primary, secondary, sampler, logger)

	initialActive := primary
	e.ctrl.state.activeIsPrimary = true
	e.active.Store(&initialActive)

	return e
}

// Listen starts ONLY the active sub-engine and the evaluation loop. The standby
// is built and Listen'd lazily by performSwitch on the first switch (joined
// under the same ctx + wait group captured here). The socket that has held the
// port since New (see New) stays bound until Listen returns.
func (e *Engine) Listen(ctx context.Context) error {
	// The port hold lives until Listen returns, and every return gives it back,
	// including the ones before the start engine bound anything. It is not
	// given back once the start engine has published its address: the
	// sub-engines' sockets are beside it, not in its place, and it is what keeps
	// the port bound while a switch has closed the outgoing engine's listeners
	// and the incoming engine's are not up yet (celeris#886 item 19). A hold
	// that is a never-listening SO_REUSEPORT socket takes no connection.
	defer e.releasePortHold()
	if e.refused != nil {
		return e.refused
	}

	innerCtx, innerCancel := context.WithCancel(ctx)
	defer innerCancel()

	// Publish the cancel + a done channel so Shutdown can stop and join the
	// goroutine this Listen owns (the eval loop) before the server closes
	// shared resources such as the CPU monitor.
	done := make(chan struct{})
	e.listenMu.Lock()
	e.listenCancel = innerCancel
	e.listenDone = done
	e.listenMu.Unlock()
	defer close(done)

	var wg sync.WaitGroup

	// Publish ctx + wg so performSwitch can launch the lazily-built standby's
	// Listen goroutine under the same lifetime (Shutdown joins it via wg.Wait).
	//
	// A Shutdown that has already taken mu is over, or past the point where it
	// reads Listen's cancel, and nothing would stop what this Listen starts but
	// a context the caller may never cancel (the sub-engines' own Shutdown only
	// raises their flags): start nothing and report an ordinary stop, as std's
	// Listen does after its Shutdown (celeris#886). The cancel was published
	// above, before mu is taken, so a Shutdown that takes mu after this check
	// finds it (see Shutdown).
	e.mu.Lock()
	if e.shuttingDown {
		e.mu.Unlock()
		return nil
	}
	e.listenCtx = innerCtx
	e.listenWG = &wg
	e.mu.Unlock()

	errCh := make(chan error, 2)

	active := *e.active.Load()
	if listenGapHook != nil {
		listenGapHook(e.cfg.Addr)
	}
	wg.Go(func() {
		if err := active.Listen(innerCtx); err != nil {
			errCh <- fmt.Errorf("active (%s): %w", active.Type().String(), err)
		}
	})

	// Wait for the ACTIVE engine to bind its address.
	// io_uring may need multiple tier fallback attempts, so allow ample time —
	// but if the active sub-engine has already returned an error to errCh
	// (e.g. ENOMEM at io_uring_setup under low RLIMIT_MEMLOCK), surface it
	// immediately instead of waiting out the deadline.
	deadline := time.Now().Add(bindDeadline())
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	bindWait := time.NewTimer(time.Until(deadline))
	defer bindWait.Stop()
	var startErr error
	var stopped bool
bindLoop:
	for active.Addr() == nil {
		select {
		case startErr = <-errCh:
			break bindLoop
		case <-innerCtx.Done():
			// Shutdown, or the caller's context, ended the engine before the
			// active sub-engine published an address. Without this case the
			// wait runs to its own 20s deadline no matter what: Server.Shutdown
			// cancels this context and then JOINS this Listen, so a Listen
			// parked here burns the caller's whole shutdown deadline and then
			// keeps Start parked for the rest of the 20s — the celeris#595
			// contract, broken on the one path that fix did not reach
			// (celeris#638).
			stopped = true
			break bindLoop
		case <-bindWait.C:
			break bindLoop
		case <-tick.C:
		}
	}

	if startErr != nil {
		innerCancel()
		wg.Wait()
		return fmt.Errorf("sub-engine startup failed: %w", startErr)
	}
	if stopped {
		// An ordinary stop, not a startup failure: unwind and report no
		// error, exactly as a Listen that had finished starting would.
		innerCancel()
		wg.Wait()
		return nil
	}
	if active.Addr() == nil {
		innerCancel()
		wg.Wait()
		return fmt.Errorf("active sub-engine failed to initialize within %v deadline", bindDeadline())
	}

	// No standby to pause: only the active engine is in the SO_REUSEPORT group,
	// so publishing Addr cannot expose a dial to a phantom standby listener.
	// (The original pause-standby-before-publish-Addr step guarded that window;
	// with a lazy standby there is no standby listening here.)
	addr := active.Addr()
	e.addr.Store(&addr)

	e.logger.Info("adaptive engine listening",
		"addr", e.cfg.Addr,
		"active", active.Type().String(),
	)

	// Start evaluation loop.
	wg.Go(func() {
		e.runEvalLoop(innerCtx)
	})

	select {
	case <-innerCtx.Done():
		// Parent context cancelled, or Shutdown cancelled innerCtx directly to
		// stop and join the eval-loop goroutine.
	case err := <-errCh:
		innerCancel()
		wg.Wait()
		return err
	}

	innerCancel()
	wg.Wait()
	return nil
}

func (e *Engine) runEvalLoop(ctx context.Context) {
	ticker := time.NewTicker(e.ctrl.evalInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			e.evalTick(now)
		}
	}
}

// evalTick is one tick of the eval loop: the controller decides, and a switch
// it recommends is performed. fault says the recommendation is a fall back from
// an erroring engine, which never waits for the connection limit.
func (e *Engine) evalTick(now time.Time) {
	e.switchMu.Lock()
	shouldSwitch := e.ctrl.evaluate(now, e.frozen.Load())
	fault := e.ctrl.state.faultSwitch
	if adaptiveDebugEnabled {
		e.logTickDebug(now, shouldSwitch)
	}
	e.switchMu.Unlock()
	if shouldSwitch {
		e.performSwitchFor(fault)
	}
}

// adaptiveDebugEnabled gates the per-tick controller trace added for issue #396
// (Adaptive never promotes to io_uring at 1024c). Set CELERIS_ADAPTIVE_DEBUG=1
// to make every eval tick's gate state directly observable — frozen / cooldown
// / oscillation-lock / conns-per-worker / up-ticks — instead of inferred from
// the rps-only timeseries. Off by default = zero production overhead.
var adaptiveDebugEnabled = os.Getenv("CELERIS_ADAPTIVE_DEBUG") != ""

// logTickDebug emits the full per-tick decision context. The caller holds
// switchMu, so the controller-state reads below are consistent with the
// evaluate() call that just ran on the same tick.
func (e *Engine) logTickDebug(now time.Time, shouldSwitch bool) {
	act := e.ctrl.activeEngine()
	m := act.Metrics()
	cpw := float64(m.ActiveConnections) / float64(max(m.Workers, 1))
	movableCPW := cpw
	if nm, ok := act.(nonMovableCounter); ok {
		// The same figure the up decision compared (telemetry.go, Sample).
		movableCPW = TelemetrySnapshot{
			ActiveConnections:     m.ActiveConnections,
			NonMovableConnections: min(max(nm.NonMovableConns(), 0), max(m.ActiveConnections, 0)),
			Workers:               max(m.Workers, 1),
			ConnsPerWorker:        cpw,
		}.MovableConnsPerWorker()
	}
	cdRemain := time.Duration(0)
	if !e.ctrl.state.lastSwitch.IsZero() {
		if d := e.ctrl.cooldown - now.Sub(e.ctrl.state.lastSwitch); d > 0 {
			cdRemain = d
		}
	}
	e.ctrl.logger.Info("adaptive_tick",
		"active", act.Type().String(),
		"frozen", e.frozen.Load(),
		"driver_fds", e.driverFDs.Load(),
		"cooldown_freezes", e.cooldownFreezes.Load(),
		"cooldown_remaining", cdRemain.String(),
		"locked", e.ctrl.state.locked,
		"active_conns", m.ActiveConnections,
		"workers", m.Workers,
		"cpw", cpw,
		"movable_cpw", movableCPW,
		"bytes_total", m.BytesRead+m.BytesWritten,
		"up_ticks", e.ctrl.state.upTicks,
		"down_ticks", e.ctrl.state.downTicks,
		"standby_build_failures", e.ctrl.state.buildFailures,
		"standby_build_retry_in", max(e.ctrl.state.buildRetryAt.Sub(now), 0).String(),
		"should_switch", shouldSwitch,
	)
}

// buildAndStartStandby constructs the lazy standby sub-engine, launches its
// Listen goroutine under a child of the ctx Listen captured and in the same
// wait group (so Shutdown joins it), and waits — bounded — for it to bind the
// shared SO_REUSEPORT port. The caller holds e.mu. wantType is purely for error
// messages. On any failure it returns an error, stops the standby it started,
// and leaves the engine state untouched (no slot stored), so the current
// active keeps serving.
func (e *Engine) buildAndStartStandby(wantType engine.EngineType) (engine.Engine, error) {
	if e.buildStandby == nil {
		return nil, fmt.Errorf("no standby builder for %s", wantType.String())
	}
	if e.listenCtx == nil || e.listenWG == nil {
		return nil, fmt.Errorf("cannot build standby before Listen has started")
	}

	// celeris#1573: after an Abandon nothing is built (the early exit, without a
	// lock; the check that decides is the one under standbyMu below, before the
	// standby's Listen starts).
	if e.abandoned.Load() {
		return nil, fmt.Errorf("%s standby not built: the engine was abandoned", wantType.String())
	}

	built, err := e.buildStandby()
	if err != nil {
		return nil, fmt.Errorf("build %s standby: %w", wantType.String(), err)
	}
	if h := switchHoldHook.Load(); h != nil {
		(*h)(SwitchHoldBuild) // tests only (SetSwitchHoldHook)
	}

	// celeris#656: the standby gets its own child context so that one this
	// function gives up on is stopped. It used to run under the Listen context
	// itself, so a standby that bound after the deadline below kept running:
	// in the SO_REUSEPORT group, accepting, and in no slot, where no later
	// switch would pause it and Shutdown would never name it. A standby that is
	// returned keeps running, and its cancel is kept in e.standbyCancels (the
	// caller holds mu) so Shutdown can stop it by name.
	ctx, cancel := context.WithCancel(e.listenCtx)
	started := false
	defer func() {
		if !started {
			cancel()
		}
	}()
	wg := e.listenWG
	// celeris#1573: record the standby for Abandon BEFORE its Listen starts, and
	// start nothing once Abandon has run (standbyMu orders the two: either
	// Abandon sees this standby and abandons it, or this sees the flag).
	e.standbyMu.Lock()
	if e.abandoned.Load() {
		e.standbyMu.Unlock()
		return nil, fmt.Errorf("%s standby not started: the engine was abandoned", wantType.String())
	}
	e.standbys = append(e.standbys, built)
	// After the record and under the same lock: a Shutdown that stored its mark
	// before this read finds the mark here, and one that stores it after reads
	// the list after this record (see shutdownCtx).
	shutCtx := e.shutdownCtx.Load()
	e.standbyMu.Unlock()
	if shutCtx != nil {
		// A shutdown has begun: this standby says close from its first response.
		// Outside standbyMu, before its Listen: a sub-engine's Shutdown only
		// raises its flag and keeps the budget; io_uring's takes its own lock.
		_ = built.Shutdown(*shutCtx)
	}
	listenErr := make(chan error, 1)
	wg.Go(func() {
		lerr := built.Listen(ctx)
		if lerr != nil {
			e.logger.Warn("lazy standby Listen returned error",
				"standby", built.Type().String(), "error", lerr)
		}
		listenErr <- lerr
	})

	// Wait (bounded) for the standby to bind the shared port — once Addr() is
	// non-nil it has joined the SO_REUSEPORT group and is accepting, so the
	// resume-before-pause overlap is real and connections are never dropped.
	//
	// celeris#656: a Listen that returns has failed to start, and it will
	// never publish an address. The wait used to ignore that and poll Addr()
	// for the full 5 s regardless, holding e.mu, on every retry of the switch.
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for built.Addr() == nil {
		select {
		case lerr := <-listenErr:
			if lerr == nil {
				lerr = errors.New("Listen returned before binding")
			}
			return nil, fmt.Errorf("%s standby failed to start: %w", wantType.String(), lerr)
		case <-ctx.Done():
			return nil, fmt.Errorf("%s standby stopped before it bound: %w", wantType.String(), ctx.Err())
		case <-deadline.C:
			return nil, fmt.Errorf("%s standby failed to bind within 5s", wantType.String())
		case <-tick.C:
		}
	}
	// After the bind (celeris#1573): an Abandon that ran meanwhile has abandoned
	// this standby (it was recorded before its Listen started), so it is not
	// published and no switch goes on to it.
	if e.abandoned.Load() {
		return nil, fmt.Errorf("%s standby stopped after it bound: the engine was abandoned", wantType.String())
	}
	started = true
	e.standbyCancels = append(e.standbyCancels, cancel)
	return built, nil
}

// abortStandbyBuild records a failed lazy standby build so the controller backs
// off before recommending the switch again, and logs the abandoned switch.
//
// celeris#656: this path used to record nothing. The load that triggered the
// switch was still there on the next tick, so the controller recommended the
// same build again, and every attempt that failed the way an io_uring engine
// with a failing worker does put that engine's sockets on the serving port
// again. The backoff is kept apart from recordSwitch: nothing switched, so
// activeIsPrimary, the cooldown and the oscillation lock must not move.
// ForceSwitch calls performSwitch directly and is not held back by it.
func (e *Engine) abortStandbyBuild(standby engine.EngineType, err error) {
	e.switchMu.Lock()
	retryIn := e.ctrl.recordStandbyBuildFailure(time.Now())
	failures := e.ctrl.state.buildFailures
	e.switchMu.Unlock()
	e.logger.Warn("aborting switch: lazy standby build failed; staying on current active",
		"standby", standby.String(), "error", err,
		"consecutive_failures", failures, "retry_in", retryIn.String())
}

// abortResume records a switch abandoned because the incoming engine could not
// prepare its listeners, before anything was resumed or committed: the old
// engine stays active and accepting. Every abort is counted (ResumeAborts); the
// controller holds off for resumeBackoff (recordResumeFailure), and the line is
// logged at most once per backoff period, so a ForceSwitch loop cannot flood the
// log. Not counted in the error-rate revert's input (revertErrors). Caller holds
// mu.
func (e *Engine) abortResume(incoming engine.Engine, err error) {
	e.resumeAborts.Add(1)
	now := time.Now()
	e.switchMu.Lock()
	retryIn := e.ctrl.recordResumeFailure(now)
	failures := e.ctrl.state.resumeFailures
	e.switchMu.Unlock()
	if now.Before(e.resumeLogAt) {
		return
	}
	e.resumeLogAt = now.Add(retryIn)
	e.logger.Error("aborting switch: the incoming engine could not prepare its listeners; staying on the current active, which keeps accepting",
		"incoming", incoming.Type().String(), "error", err,
		"consecutive_failures", failures, "retry_in", retryIn.String())
}

// ResumeAborts is the number of switches aborted because the incoming engine
// could not prepare its listeners.
func (e *Engine) ResumeAborts() uint64 { return e.resumeAborts.Load() }

func (e *Engine) performSwitch() {
	e.performSwitchFor(false)
}

// performSwitchFor is performSwitch for a switch the controller recommended
// because of load (fault false) or because the active engine is erroring (fault
// true). Only the first waits for the connection limit (Config.MaxConns): a
// server must never be held on an engine that is erroring.
func (e *Engine) performSwitchFor(fault bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	// Once Shutdown has taken its snapshot, a switch must not build a standby:
	// nothing would shut it down (celeris#877). The check is under mu, and
	// Shutdown sets the flag under mu, so either this switch finished before the
	// snapshot or it sees the flag.
	if e.shuttingDown {
		return
	}
	// Nor once a Shutdown has begun and not yet taken mu (it waits behind this
	// switch, or is on its way): it has raised the flags of the engines it could
	// reach without mu (shutdownCtx).
	if e.shutdownCtx.Load() != nil {
		return
	}
	// The same for a Shutdown that gave up on its ctx and cancelled Listen's
	// without having the lock (lockForShutdown): its standby would be born
	// cancelled and would sit in a slot until the late shutdown found it.
	if e.listenCtx != nil && e.listenCtx.Err() != nil {
		return
	}

	// The switch back from an io_uring engine that got no async-cancel answer
	// is held (evaluate does not recommend it, this is the backstop for a
	// recommendation that raced the answer and for ForceSwitch). A fault-driven
	// switch is never held, as at the limiter below: a server must not stay on
	// an engine that is erroring. The check is on the engine being left, not on
	// a slot, and it comes before any standby build so nothing needs undoing.
	if !fault {
		if out := *e.active.Load(); switchBackBlockedByNoCancel(out) {
			e.switchRejected.Add(1)
			if e.cancelBlockLogged.CompareAndSwap(false, true) {
				e.logger.Warn("refusing switch back to epoll: the io_uring engine has no async-cancel answer, so it cannot hand its connections back")
			}
			return
		}
	}

	// A driver FD is pinned to the sub-engine worker it was registered on, and
	// stays there: it cannot migrate across epoll and io_uring. It is not
	// orphaned by a switch, because the pause is accept-only and a worker or
	// loop that holds a driver FD does not park, so the FD is still served on
	// the paused engine. The refusal is the freeze that protects what the
	// driver provider assumes while it holds FDs: the engine behind CPUID()
	// and NumWorkers() is the active one, so after a switch a pool's FDs would
	// sit on both engines and the CPU hint of worker n could name the other
	// engine's worker, and the CPU of a pinned FD is documented as stable for
	// its lifetime (provider.go). If any driver has live FDs we refuse the
	// switch, in either direction.
	// Hold freezeState while we (a) check the driver-FD count and
	// (b) commit the active.Store swap, so a concurrent acquireDriverFD
	// either observes the old active and registers on it before the
	// swap, or waits until after active.Store lands and registers on
	// the new active. We deliberately release freezeState BEFORE the
	// final pause of the old active. The pause no longer waits
	// (beginPause), but it used to, and holding freezeState across a
	// pause that waits blocks driver register/unregister flows long
	// enough to trip their onClose timeouts (regression seen in
	// TestAdaptiveConcurrentDriverChurnVsSwitch). Once active.Store has
	// committed, no new driver registrations will land on the
	// about-to-be-paused engine, so there is no reason to hold it.
	e.freezeState.Lock()
	if e.driverFDs.Load() > 0 {
		e.switchRejected.Add(1)
		e.logger.Warn("refusing engine switch: driver FDs still registered",
			"driver_fds", e.driverFDs.Load(),
		)
		e.freezeState.Unlock()
		return
	}
	// At the connection limit (Config.MaxConns) clients wait in the outgoing
	// engine's accept queue, and the pause that ends its listener cannot take
	// them past the limit: they would be reset. The switch waits for a slot,
	// which it finds as soon as the load is under the limit again, and the
	// controller recommends it again. Not under a user's PauseAccept: the
	// listeners are closed then and nobody waits in a queue, and never for a
	// fault-driven fallback, which may reset clients queued for a slot rather
	// than keep the server on an engine that is erroring.
	if lim := e.limiter; lim != nil && lim.Headroom() == 0 && !e.userPaused && !fault {
		e.switchRejected.Add(1)
		if e.limitDeferLogged.CompareAndSwap(false, true) {
			e.logger.Info("deferring engine switch: Config.MaxConns is reached, and clients waiting for a slot could be reset",
				"max_conns", lim.Max(),
			)
		}
		e.freezeState.Unlock()
		return
	} else if lim != nil {
		e.limitDeferLogged.Store(false)
	}
	// Release freezeState across the (possibly slow) lazy standby build +
	// Listen + bind-wait below; re-acquired before the active.Store commit.
	// Holding it across a multi-second build would block driver
	// register/unregister flows (same reasoning as the release before the
	// final pause at the end of this function). e.mu (held for the whole function)
	// already serialises performSwitch against itself, so no other switch
	// can race the build.
	e.freezeState.Unlock()

	now := time.Now()

	// Determine the direction. activeIsPrimary toggles on recordSwitch, so it
	// always reflects the engine we are switching AWAY from.
	e.switchMu.Lock()
	switchingFromPrimary := e.ctrl.state.activeIsPrimary
	e.switchMu.Unlock()

	// Resolve the standby slot for this direction. On the lazy New() path the
	// target slot may be nil and must be built + Listen'd now (it binds the
	// shared SO_REUSEPORT port and joins the accept pool). On the
	// newFromEngines (tests) path both slots are pre-populated and buildStandby
	// is nil, so the build is skipped.
	freshlyBuilt := false
	if switchingFromPrimary {
		// primary (active) → secondary (standby).
		if e.secondary == nil {
			if e.refuseBuildWhilePausedLocked(engine.IOUring) {
				return
			}
			built, err := e.buildAndStartStandby(engine.IOUring)
			if err != nil {
				e.abortStandbyBuild(engine.IOUring, err)
				return
			}
			// Publish the built engine to both the Engine and controller
			// slots under switchMu so a concurrent evaluate (ForceSwitch
			// racing the eval loop) never reads a torn controller slot.
			// The Engine slot is also published under slotsMu, the leaf
			// lock Metrics reads it under.
			e.switchMu.Lock()
			e.slotsMu.Lock()
			e.secondary = built
			e.slotsMu.Unlock()
			e.ctrl.secondary = built
			e.ctrl.recordStandbyBuilt()
			e.switchMu.Unlock()
			freshlyBuilt = true
		}
	} else {
		// secondary (active) → primary (standby).
		if e.primary == nil {
			if e.refuseBuildWhilePausedLocked(engine.Epoll) {
				return
			}
			built, err := e.buildAndStartStandby(engine.Epoll)
			if err != nil {
				e.abortStandbyBuild(engine.Epoll, err)
				return
			}
			e.switchMu.Lock()
			e.slotsMu.Lock()
			e.primary = built
			e.slotsMu.Unlock()
			e.ctrl.primary = built
			e.ctrl.recordStandbyBuilt()
			e.switchMu.Unlock()
			freshlyBuilt = true
		}
	}

	var newActive, newStandby engine.Engine
	if switchingFromPrimary {
		newActive = e.secondary
		newStandby = e.primary
	} else {
		newActive = e.primary
		newStandby = e.secondary
	}

	if h := switchHoldHook.Load(); h != nil {
		(*h)(SwitchHoldCommit) // tests only (SetSwitchHoldHook)
	}

	// Re-acquire freezeState for the commit and RE-CHECK driverFDs: a driver
	// may have registered during the build window above. If so, abort — but the
	// freshly-built standby stays cached for the next attempt. Pause its accept
	// so it leaves the SO_REUSEPORT pool it shares with the (still active) old
	// engine; the next switch ResumeAccepts it.
	//
	// The pause lingers (celeris#662): for about 1.5 s the fresh engine keeps
	// its share of new connections, so that a client it accepted the
	// handshake of during the build is served rather than reset. What it
	// accepts must not stay on it, so it also gets the drain a completed
	// switch gives the engine it leaves: toward the engine that stays active
	// (newStandby here). A switch that later makes it active stops that
	// drain first (the StopTransplant below).
	e.freezeState.Lock()
	if e.driverFDs.Load() > 0 {
		e.switchRejected.Add(1)
		e.logger.Warn("refusing engine switch: driver FDs registered during standby build",
			"driver_fds", e.driverFDs.Load(),
		)
		e.freezeState.Unlock()
		if freshlyBuilt {
			beginSwitchPause(newActive, newStandby, e.userPaused)
			e.applyTransplant(newStandby, newActive)
		}
		return
	}

	// A Shutdown has begun (its mark, shutdownCtx, is up): the switch ends here,
	// before anything is resumed or committed, and the engine that was active
	// stays so. Read after the incoming engine was put in its slot (a standby
	// built above is published before this read), so either this read finds
	// the mark or Shutdown's read of the slots finds that engine and raises its
	// flag. Its flag is raised here too (idempotent), and it is stopped with
	// the rest by Shutdown, which waits for e.mu; a standby built a moment ago
	// is left in the port's group until then, answering close.
	if p := e.shutdownCtx.Load(); p != nil {
		e.freezeState.Unlock()
		_ = newActive.Shutdown(*p)
		return
	}

	// Resume new active BEFORE pausing old — this creates a brief overlap
	// where both engines listen (via SO_REUSEPORT), which is correct. The
	// alternative (pause first) creates a window where NEITHER listens,
	// because io_uring ASYNC_CANCEL and epoll listen socket re-creation
	// are asynchronous.
	// celeris#657 P11 (B0). The engine about to become active may still
	// carry the drain it was given as a SOURCE at the previous switch,
	// pointing at the engine this switch is about to make standby. Stop it
	// FIRST: between ResumeAccept here and applyTransplant below, every
	// connection this engine accepts is at a clean HTTP/1 boundary the
	// moment it has answered its first request, so the stale drain hands it
	// straight to the engine being switched away from — measured as a
	// ping-pong of 80 connections in 1 of 150 switches. applyTransplant
	// keeps its own StopTransplant, which is idempotent.
	if src, ok := newActive.(interface{ StopTransplant() }); ok {
		src.StopTransplant()
	}
	// celeris#683: list the port's listeners before the resume, so that
	// the wait below can tell the incoming engine's new one from them.
	//
	// While the caller has paused accepting (PauseAccept), the incoming engine
	// is not resumed, so the pause stays in force on the engine that becomes
	// active: it was paused as the standby, and no listener exists to wait
	// for. The outgoing engine is paused below as usual.
	var watch *listenWatch
	if !e.userPaused {
		// Before anything is resumed or committed: bind the sockets of the
		// incoming engine's next listeners (it may need them: it was paused). A
		// failure here leaves the outgoing engine active and accepting, and
		// nothing to undo: no engine was resumed. A standby built a moment ago
		// has its listeners and needs none.
		if rp, ok := newActive.(engine.ResumePreparer); ok && !freshlyBuilt {
			if err := rp.PrepareResume(); err != nil {
				e.freezeState.Unlock()
				e.abortResume(newActive, err)
				return
			}
			e.switchMu.Lock()
			e.ctrl.recordResumeOK()
			e.switchMu.Unlock()
		}
		watch = e.watchIncomingListener(newActive, newStandby, freshlyBuilt)
		if ac, ok := newActive.(engine.AcceptController); ok {
			_ = ac.ResumeAccept()
		}
	}

	if h := switchHoldHook.Load(); h != nil {
		(*h)(SwitchHoldResumed) // tests only (SetSwitchHoldHook)
	}
	eng := newActive
	e.active.Store(&eng)
	e.switchesTotal.Add(1)
	e.switchMu.Lock()
	e.ctrl.recordSwitch(now)
	e.switchMu.Unlock()

	// Active has been committed — release freezeState so concurrent
	// driver acquireDriverFD calls observe the new active and proceed.
	e.freezeState.Unlock()

	// A Shutdown whose mark went up after the read before the resume (above)
	// met this switch past the point where it gives itself up: the incoming
	// engine is committed. Both engines were in their slots before that read,
	// so Shutdown's first read of the slots finds them and raises their flags
	// (the mark is up from Shutdown's first step; for the instant until that
	// raise returns, a flag may not be up yet).
	// Return now, without the listener wait (up to listenWaitBound), the
	// outgoing engine's pause, the drains and the cooldown: Shutdown, waiting
	// for e.mu, then stops both at once.
	if e.shutdownCtx.Load() != nil {
		return
	}

	// celeris#683: the resume above returns before the incoming engine's loops
	// have listened. Where the outgoing engine's pause does not linger, wait for
	// the incoming engine's first, so the port is never left with none and the
	// outgoing listeners have somewhere to steer new connections to
	// (celeris#1794). Bounded, and not under freezeState.
	e.awaitIncomingListener(watch)

	// Pause the old active, and do not wait for it (celeris#662). The
	// sub-engine lingers for about 1.5 s with TCP_DEFER_ACCEPT cleared,
	// serving its SO_REUSEPORT share of new connections, so that a client
	// that completed its handshake on it but had not sent its request yet
	// is promoted and served instead of being reset by the close. Waiting
	// would hold e.mu, and with it Shutdown and the next switch, for that
	// long. Issued here, under e.mu, so any later switch's ResumeAccept of
	// this engine is ordered after it; a resume during the linger restores
	// the option on the same listeners. Inline (not in a goroutine) so unit
	// tests observing pauseCalls right after performSwitch returns see the
	// effect.
	beginSwitchPause(newStandby, newActive, e.userPaused)

	e.logger.Info("engine switch completed",
		"now_active", newActive.Type().String(),
		"now_standby", newStandby.Type().String(),
	)

	// #383: when promoting to io_uring, drain epoll's pinned keep-alives onto it
	// so they actually benefit from io_uring instead of being stranded on the
	// now-standby epoll — the hollow-promotion forfeit measured in #396. Only
	// HTTP/1 conns at a clean, flushed request boundary are moved (see
	// epoll.tryTransplant); H2/h2c/mid-upgrade/detached/driver conns are never
	// touched, so this is safe to run unconditionally.
	if switchWindowHook != nil {
		switchWindowHook(newActive, newStandby)
	}
	e.applyTransplant(newActive, newStandby)

	// Suppress further switches for the cooldown period. The cooldown is
	// tracked as its own freeze reason routed through freezeState so it
	// never clobbers a concurrent user or driver freeze: the thaw at the end
	// of the timer only clears frozen when userFreezes, driverFDs AND any
	// other in-flight cooldown timers have all reached zero. Two overlapping
	// switches therefore can't have one timer thaw while the other still
	// wants the gate held.
	if e.freezeCooldown > 0 {
		e.freezeState.Lock()
		e.cooldownFreezes.Add(1)
		e.frozen.Store(true)
		e.freezeState.Unlock()
		go func() {
			time.Sleep(e.freezeCooldown)
			e.freezeState.Lock()
			e.cooldownFreezes.Add(-1)
			e.maybeThawLocked()
			e.freezeState.Unlock()
		}()
	}
}

// beginPauser is the non-blocking start of an accept pause, which the epoll
// and io_uring sub-engines implement (celeris#662). It is deliberately not
// part of engine.AcceptController.
type beginPauser interface {
	BeginPauseAccept()
}

// beginPause starts eng's accept pause without waiting for its linger to
// end. Test fakes that implement only engine.AcceptController get their
// PauseAccept, as before. The caller holds e.mu.
func beginPause(eng engine.Engine) {
	if bp, ok := eng.(beginPauser); ok {
		bp.BeginPauseAccept()
		return
	}
	if ac, ok := eng.(engine.AcceptController); ok {
		_ = ac.PauseAccept()
	}
}

// handOverPauser is the pause of a sub-engine a switch leaves, which the epoll
// and io_uring sub-engines implement: the other engine takes the port over, so
// a listener with nothing to linger for steers new connections away and waits a
// moment before it closes (celeris#1794).
type handOverPauser interface {
	BeginHandOver()
}

// beginSwitchPause is beginPause for the engine a switch leaves, as a
// hand-over (handOverPauser; not while the caller has paused accepting, when
// nothing takes the port over and the pause is the caller's), with the
// switch's close gate: at the end of its linger the outgoing engine keeps its
// listeners open while the incoming engine is meant to accept and has none
// (its loops could not re-create theirs), so that the port stays served. The
// gate asks the incoming engine whether it is not paused and has no listener,
// so a user's PauseAccept, which pauses both sub-engines, never holds a
// listener open. Nothing is reverted: the incoming engine stays the active
// one, and the outgoing engine's listeners close at the next check after it
// has one. The caller holds e.mu.
func beginSwitchPause(outgoing, incoming engine.Engine, userPaused bool) {
	if gs, ok := outgoing.(engine.CloseGateSetter); ok {
		var fn func() bool
		if lw, ok := incoming.(engine.ListenerWatcher); ok {
			fn = lw.LacksListener
		}
		gs.SetCloseGate(fn)
	}
	if hp, ok := outgoing.(handOverPauser); ok && !userPaused {
		hp.BeginHandOver()
		return
	}
	beginPause(outgoing)
}

// maybeThawLocked clears the frozen gate only when no freeze reason remains —
// no external freezes, no live driver FDs, and no in-flight post-switch
// cooldown timers. Callers must hold freezeState. This is the single chokepoint
// that flips frozen false so independent freeze reasons never clobber each
// other.
func (e *Engine) maybeThawLocked() {
	if e.userFreezes.Load() == 0 && e.driverFDs.Load() == 0 && e.cooldownFreezes.Load() == 0 {
		e.frozen.Store(false)
	}
}

// Abandon implements engine.Abandoner: the shutdown has run out of time with
// handlers still running. It abandons both sub-engines, reading the two slots
// under slotsMu, the leaf that never waits behind a switch, and every standby a
// switch has started (recorded under standbyMu before its Listen starts, so one
// that is still binding and not yet in a slot is reached too, celeris#1573), and
// releases the port hold, so that the address can be bound at once. From then on
// a switch builds and starts no standby. It never waits for Listen or a
// handler. Idempotent.
func (e *Engine) Abandon() {
	// First, before any lock (see the field comment on abandoned).
	e.abandoned.Store(true)
	e.releasePortHold()
	e.slotsMu.Lock()
	primary, secondary := e.primary, e.secondary
	e.slotsMu.Unlock()
	e.standbyMu.Lock()
	subs := make([]engine.Engine, 0, 2+len(e.standbys))
	subs = append(subs, primary, secondary)
	subs = append(subs, e.standbys...)
	e.standbyMu.Unlock()
	for _, sub := range subs {
		if a, ok := sub.(engine.Abandoner); ok {
			a.Abandon()
		}
	}
}

// Shutdown gracefully shuts down both sub-engines.
//
// It first cancels and JOINS the goroutine started by Listen (the evaluation
// loop), so that no controller tick can still be sampling
// telemetry — including the CPU monitor the server closes immediately after
// Shutdown returns — by the time this function completes. Only then are the
// sub-engines shut down. This is purely a join/sequencing concern; it does not
// touch the ACTIVE→DRAINING→SUSPENDED worker lifecycle.
//
// Shutdown also gives back the port New holds for an engine that was never
// started (see New), so an Engine built and not started must be shut down.
//
// It honours ctx while it waits for an in-progress switch. A switch holds mu for
// its lazy standby's build, bind wait and listener wait, which can run for
// seconds, and Shutdown needs mu to take its sub-engine snapshot. If ctx ends
// first, Shutdown cancels the Listen context (which cuts the switch's bind wait
// short and unwinds Listen), returns ctx's error, and leaves the rest to a
// goroutine that is queued for mu: once the switch lets go of it, that
// goroutine marks the engine as shutting down, so no later switch builds a
// standby, and shuts the sub-engines down with the ctx that has ended, which
// is no drain budget (celeris#886 item 15). Shutdown does not join Listen in
// that case.
//
// A Shutdown that gave up leaves one goroutine queued for mu, and a Shutdown
// that follows it (a supervisor retrying) queues none of its own: it waits
// for that goroutine to finish, within its own ctx, so the retries of a
// factory that never returns do not pile goroutines up, and the retry's
// sub-engine Shutdown comes after the late one, so the ctx it hands epoll as
// the drain budget is the one that stays.
//
// ctx ending makes Shutdown return ctx's error on both paths (celeris#886
// item 15), so the caller can tell a Shutdown that was cut short from one that
// finished. Behind a switch, before Shutdown has mu, it returns ctx.Err() and
// leaves the rest to the queued goroutine. Once Shutdown has mu, ctx ending
// while it waits for Listen to unwind does not skip the rest: it still stops
// the sub-engines as it does when Listen unwinds in time, and then returns
// ctx.Err(), joined with any error those sub-engines returned (epoll and
// io_uring return nil). A ctx that ends after Listen has unwound does not
// change the result: that Shutdown finished.
func (e *Engine) Shutdown(ctx context.Context) error {
	// First, before any lock: the mark, then the sub-engines' shutdown flags
	// (every HTTP/1 response from then on carries Connection: close,
	// celeris#884), raised without waiting for e.mu, which a switch holds for
	// its whole run (a standby build waits up to 5 s for its bind): a response
	// written in that wait used to go out keep-alive. See shutdownCtx.
	e.shutdownCtx.Store(&ctx)
	e.raiseSubEngineFlags(ctx)

	// An engine shut down without ever being started still holds its port
	// (celeris#616); an engine that was started gives it back when Listen
	// returns, which this Shutdown makes happen, and also here.
	e.releasePortHold()

	cancel, _ := e.listenHandles()

	// Hand ctx to the sub-engines before the cancel below stops them (again:
	// raiseSubEngineFlags has handed it to every engine it could reach; the
	// call below also reaches one a switch published since):
	// epoll's Shutdown makes it the budget of the send drain its loops run
	// as they stop (celeris#760), and after the cancel it would come too
	// late. Both sub-engines' Shutdown does nothing else, and they are
	// called again, as before, once Listen has returned.
	if !e.lockForShutdown(ctx, cancel) {
		return ctx.Err()
	}
	e.shuttingDown = true
	subs := [2]engine.Engine{e.primary, e.secondary}
	e.mu.Unlock()
	// Read again what Listen published: a Listen that began after the read
	// above published its cancel before it took mu, and it took mu before this
	// Shutdown did, or it will see the flag (celeris#886).
	cancel, done := e.listenHandles()
	for _, sub := range subs {
		if sub != nil {
			_ = sub.Shutdown(ctx)
		}
	}

	if cancel != nil {
		cancel()
	}
	var ctxErr error
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			// Honour the caller's deadline even if Listen is slow to unwind;
			// the ProcStat closed-flag still makes a late Sample safe. The
			// sub-engines are still stopped below, and ctx's error is the
			// result, as when ctx ends behind a switch (lockForShutdown).
			// A Listen that returned at the same moment counts as unwound.
			select {
			case <-done:
			default:
				ctxErr = ctx.Err()
			}
		}
	}

	// Only shut down engines that exist. On the lazy New() path the standby
	// slot is nil if no switch ever built it; cancelling listenCtx (above)
	// already unwound the active engine's Listen goroutine and any lazily
	// started standby Listen goroutine (both share that ctx + wait group).
	e.mu.Lock()
	primary := e.primary
	secondary := e.secondary
	standbyCancels := e.standbyCancels
	e.standbyCancels = nil
	e.mu.Unlock()

	err := stopSubEngines(ctx, primary, secondary, standbyCancels)
	if ctxErr != nil {
		if err == nil {
			return ctxErr
		}
		return errors.Join(ctxErr, err)
	}
	return err
}

// raiseSubEngineFlags is Shutdown's first step after the mark (shutdownCtx):
// it hands ctx to every sub-engine it can reach without e.mu, through their
// Shutdown, which raises the sub-engine's shutdown flag and keeps ctx as its
// drain budget (epoll: two atomic stores; io_uring: the same, then its own
// lock, which no holder keeps across a wait). It reads the two slots under
// slotsMu and every standby a switch has recorded under standbyMu, as Abandon
// does, each lock let go before any sub-engine is called, so no new lock order
// arises and nothing waits for e.mu. A sub-engine's Shutdown may run twice
// (here and once Shutdown has e.mu, and again in stopSubEngines) or on one a
// switch is building, has given up, or paused: it only raises the flag, which
// is never lowered, so that is harmless.
//
// No sub-engine serves without the flag past this point: a standby recorded
// before the read of standbys is in the list, and one recorded after it raises
// its own flag (buildAndStartStandby reads the mark under standbyMu after it
// records, before its Listen starts). A switch that has not resumed its
// incoming engine when the mark goes up gives itself up (performSwitch reads
// the mark before it resumes and commits). The narrow gap left is a switch
// whose read of the mark before the resume came just before the mark went up:
// it goes on to resume and commit the incoming engine, in the few steps
// between that read and active.Store (the resume preparation, the listener
// watch and the resume). That engine's flag is up all the same (it was in its
// slot before that read, so the read of the slots here finds it); the switch
// reads the mark again right after its commit and returns at once, so
// Shutdown, waiting for e.mu, stops both engines without waiting for the rest
// of the switch.
func (e *Engine) raiseSubEngineFlags(ctx context.Context) {
	e.slotsMu.Lock()
	primary, secondary := e.primary, e.secondary
	e.slotsMu.Unlock()
	e.standbyMu.Lock()
	subs := make([]engine.Engine, 0, 2+len(e.standbys))
	subs = append(subs, primary, secondary)
	subs = append(subs, e.standbys...)
	e.standbyMu.Unlock()
	for _, sub := range subs {
		if sub != nil {
			_ = sub.Shutdown(ctx)
		}
	}
}

// stopSubEngines stops what Shutdown's snapshot holds.
//
// celeris#656: it stops the lazily built standbys by name. Cancelling the Listen
// context already unwinds them — their contexts are its children — but holding
// the handle means a standby this engine started is never reachable only
// through a context someone else owns.
func stopSubEngines(ctx context.Context, primary, secondary engine.Engine, standbyCancels []context.CancelFunc) error {
	for _, cancel := range standbyCancels {
		cancel()
	}

	var errs []error
	if primary != nil {
		errs = append(errs, primary.Shutdown(ctx))
	}
	if secondary != nil {
		errs = append(errs, secondary.Shutdown(ctx))
	}
	return errors.Join(errs...)
}

// lockForShutdown takes e.mu for Shutdown, or gives up when ctx ends first
// (celeris#886 item 15), and reports whether the caller now holds e.mu.
//
// An uncontended mu is taken in place. Otherwise one goroutine waits for it, and
// when it has it, either hands it to Shutdown or, if Shutdown has given up
// meanwhile, finishes the shutdown itself with the mu it holds
// (finishShutdownLate). Exactly one of the two happens, so the lock is never
// left held and the goroutine ends when the holder lets go. On giving up it
// cancels the Listen context (cancelListen may be nil): that cuts short the
// bind wait of a standby build that holds mu, and it is what the Shutdown that
// returns ctx's error has in place of the join.
//
// While a goroutine that an earlier give-up left is still queued, no other is
// queued: the caller waits for it (lateIdle), or for ctx. Callers that overlap
// in time each queue their own, so what can pile up is bounded by that
// concurrency, not by the number of calls.
func (e *Engine) lockForShutdown(ctx context.Context, cancelListen context.CancelFunc) bool {
	giveUp := func() bool {
		if cancelListen != nil {
			cancelListen()
		}
		return false
	}
	for {
		e.listenMu.Lock()
		idle := e.lateIdle
		e.listenMu.Unlock()
		if idle != nil {
			select {
			case <-idle:
				continue
			case <-ctx.Done():
				return giveUp()
			}
		}
		if e.mu.TryLock() {
			return true
		}
		got := make(chan struct{})
		abandoned := make(chan struct{})
		go func() {
			e.mu.Lock()
			select {
			case got <- struct{}{}:
			case <-abandoned:
				e.finishShutdownLate(ctx)
			}
		}()
		select {
		case <-got:
			return true
		case <-ctx.Done():
			// Counted before the goroutine can see abandoned, so that it
			// never finishes a late shutdown that was not counted.
			e.listenMu.Lock()
			e.lateShutdowns++
			if e.lateIdle == nil {
				e.lateIdle = make(chan struct{})
			}
			e.listenMu.Unlock()
			close(abandoned)
			return giveUp()
		}
	}
}

// listenHandles returns the cancel and the done channel of the Listen that has
// published them (nil before one has).
func (e *Engine) listenHandles() (cancel context.CancelFunc, done chan struct{}) {
	e.listenMu.Lock()
	defer e.listenMu.Unlock()
	return e.listenCancel, e.listenDone
}

// finishShutdownLate is the part of Shutdown that a Shutdown which gave up on
// its ctx (lockForShutdown) did not do. The caller holds e.mu and finishShutdownLate
// releases it: it marks the engine as shutting down and takes the snapshot
// under mu, as Shutdown does, and stops the sub-engines outside it.
func (e *Engine) finishShutdownLate(ctx context.Context) {
	e.shuttingDown = true
	primary := e.primary
	secondary := e.secondary
	standbyCancels := e.standbyCancels
	e.standbyCancels = nil
	e.mu.Unlock()
	// The give-up cancelled the Listen it had read; one that published its
	// cancel after that read is stopped here (celeris#886).
	if cancel, _ := e.listenHandles(); cancel != nil {
		cancel()
	}
	_ = stopSubEngines(ctx, primary, secondary, standbyCancels)

	e.listenMu.Lock()
	e.lateShutdowns--
	if e.lateShutdowns == 0 {
		close(e.lateIdle)
		e.lateIdle = nil
	}
	e.listenMu.Unlock()
}

// Metrics aggregates metrics from whichever sub-engines exist. On the lazy
// New() path a never-built standby is nil and contributes nothing.
//
// It reads the two slots under slotsMu, a leaf lock, not under mu or
// switchMu. performSwitch holds mu for the whole switch, including the wait
// for the incoming engine's listener (celeris#683), and a Metrics() behind it
// waited out that wait (about the late engine's delay, celeris#886 item 12).
// runEvalLoop holds switchMu across a controller evaluation, which writes
// records through the configured Logger ("engine switch recommended",
// "oscillation lock expired", and the per-tick debug record under
// CELERIS_ADAPTIVE_DEBUG), and performSwitch logs while it holds mu ("engine
// switch completed", "refusing engine switch"; "oscillation detected" comes
// from controller.recordSwitch, which it calls under mu and switchMu). A
// Metrics() on mu or switchMu would deadlock a Logger handler that calls it
// (Server.EngineInfo does) from one of those records, and on switchMu would
// also wait behind every evaluation. slotsMu is held only by the two
// slot-publish blocks in performSwitch and by this method, and nothing is
// logged or called out under it, so a handler may call Metrics() from any
// record.
func (e *Engine) Metrics() engine.EngineMetrics {
	e.slotsMu.Lock()
	primary := e.primary
	secondary := e.secondary
	e.slotsMu.Unlock()

	var pm, sm engine.EngineMetrics
	if primary != nil {
		pm = primary.Metrics()
	}
	if secondary != nil {
		sm = secondary.Metrics()
	}
	// Both sub-engines were built from the same handler + cfg, so their
	// AsyncRoutes counts are identical; take one (not the sum) for the
	// adaptive view. AsyncPromotedConns IS additive — promotions on the
	// old sub-engine during a switch still count.
	asyncRoutes := pm.AsyncRoutes
	if asyncRoutes == 0 {
		asyncRoutes = sm.AsyncRoutes
	}
	// The STANDBY's share of the two connection-lifecycle aggregates
	// (celeris#624). ActiveConnections and CloseCount stay sums — the sum
	// is the public contract and the controller divides it by Workers —
	// but a promotion leaves every pre-switch keep-alive pinned on the
	// standby until the transplant drain moves it, so only the split says
	// which sub-engine a live-gauge step came from. Read from the active
	// pointer rather than the controller's activeIsPrimary, which is
	// switchMu-guarded; a switch concurrent with this call attributes the
	// halves to the other side for one sample, which no cumulative or
	// gauge value depends on. Zero while the lazy standby is unbuilt.
	standby := standbyMetrics(e.active.Load(), primary, secondary, pm, sm)
	// EVERY field below is listed in the order [engine.EngineMetrics]
	// declares them, and every new field must be added here too. This
	// literal silently dropped ten of them (celeris#627): a field absent
	// from it is not "inherited", it is reported as zero, and the adaptive
	// column of nightly 34893230678 duly published engine_workers=0,
	// bytes_read=0 and bytes_written=0 on a cell serving 101 live
	// connections. TestMetricsCarriesEveryFieldReflectively enforces the
	// rule without naming fields, so the next one added cannot be dropped
	// the same way.
	return engine.EngineMetrics{
		RequestCount:      pm.RequestCount + sm.RequestCount,
		ActiveConnections: pm.ActiveConnections + sm.ActiveConnections,
		ErrorCount:        pm.ErrorCount + sm.ErrorCount,
		// The celeris#645 cause split. Every bucket is cumulative and
		// engine-local, so every one of them adds — and because each
		// sub-engine derives its own ErrorCount as the sum of its
		// buckets, summing the buckets here keeps the adaptive total
		// equal to the adaptive parts as well.
		ErrorAcceptFDLimit:    pm.ErrorAcceptFDLimit + sm.ErrorAcceptFDLimit,
		ErrorAcceptCancelled:  pm.ErrorAcceptCancelled + sm.ErrorAcceptCancelled,
		ErrorAcceptOther:      pm.ErrorAcceptOther + sm.ErrorAcceptOther,
		ErrorConnTableCap:     pm.ErrorConnTableCap + sm.ErrorConnTableCap,
		ErrorConnRegister:     pm.ErrorConnRegister + sm.ErrorConnRegister,
		ErrorListenerRecreate: pm.ErrorListenerRecreate + sm.ErrorListenerRecreate,
		ErrorTransplantAdopt:  pm.ErrorTransplantAdopt + sm.ErrorTransplantAdopt,
		ErrorSendPeerGone:     pm.ErrorSendPeerGone + sm.ErrorSendPeerGone,
		ErrorSend:             pm.ErrorSend + sm.ErrorSend,
		ErrorRequestBody:      pm.ErrorRequestBody + sm.ErrorRequestBody,
		ErrorHandler:          pm.ErrorHandler + sm.ErrorHandler,
		AsyncRoutes:           asyncRoutes,
		AsyncPromotedConns:    pm.AsyncPromotedConns + sm.AsyncPromotedConns,
		// Workers is summed, not taken from the active sub-engine: both
		// exist simultaneously (the standby keeps its loops up and keeps
		// serving its pinned keep-alives), so the sum is the divisor that
		// matches the summed ActiveConnections above. It is 0 before Listen
		// and while the lazy standby is unbuilt contributes nothing.
		Workers: pm.Workers + sm.Workers,
		// Cumulative connection-lifecycle and byte totals, additive across
		// a switch exactly like AsyncPromotedConns: each event is
		// attributed to whichever sub-engine owned the connection at the
		// time. CloseCount in particular is what makes engine_closed vs
		// hook_closed comparable on the only engine that can lose a
		// connection to a hand-off (celeris#624).
		AcceptCount:  pm.AcceptCount + sm.AcceptCount,
		CloseCount:   pm.CloseCount + sm.CloseCount,
		BytesRead:    pm.BytesRead + sm.BytesRead,
		BytesWritten: pm.BytesWritten + sm.BytesWritten,
		// The adaptive engine's own counter, not the sub-engines' (neither
		// of them switches).
		AdaptiveSwitches: e.switchesTotal.Load(),
		// The celeris#586 recv-arming witnesses. io_uring-only and
		// cumulative. RecvDoubleArmed and RecvCQEUnaccounted are
		// must-stay-zero defect witnesses, so dropping them here made the
		// adaptive engine report "clean" unconditionally (celeris#627).
		RecvResumeWhileCancelPending: pm.RecvResumeWhileCancelPending + sm.RecvResumeWhileCancelPending,
		RecvResumeWhileRecvInFlight:  pm.RecvResumeWhileRecvInFlight + sm.RecvResumeWhileRecvInFlight,
		RecvArmDeclined:              pm.RecvArmDeclined + sm.RecvArmDeclined,
		RecvDoubleArmed:              pm.RecvDoubleArmed + sm.RecvDoubleArmed,
		RecvCQEUnaccounted:           pm.RecvCQEUnaccounted + sm.RecvCQEUnaccounted,
		// Both are io_uring-only and additive: a detached conn lives on
		// exactly one sub-engine, and window closes are cumulative events.
		DetachedConnections: pm.DetachedConnections + sm.DetachedConnections,
		DetachWindowCloses:  pm.DetachWindowCloses + sm.DetachWindowCloses,
		// io_uring-only and cumulative, so additive across a switch: the
		// epoll sub-engine contributes zero and a ZC send / notif / byte
		// is attributed to whichever sub-engine issued it (celeris#591).
		ZCSendsSubmitted: pm.ZCSendsSubmitted + sm.ZCSendsSubmitted,
		ZCNotifs:         pm.ZCNotifs + sm.ZCNotifs,
		InlineBytes:      pm.InlineBytes + sm.InlineBytes,
		RingBytes:        pm.RingBytes + sm.RingBytes,
		// The standby's share — the only fields here that are NOT sums
		// (celeris#624, celeris#645).
		StandbyActiveConnections: standby.ActiveConnections,
		StandbyCloseCount:        standby.CloseCount,
		// The third of the deliberately-one-sided fields (celeris#645).
		// The buckets above say what went wrong; this says which
		// sub-engine it went wrong on, and only the pair can tell a
		// standby that is losing accepts at the promotion from a
		// promoted engine that is failing sends.
		StandbyErrorCount: standby.ErrorCount,
		// The #383 hand-off ledger. Both halves of a transplant are
		// cumulative and land on opposite sub-engines, so summing them is
		// what makes TransplantDetached - TransplantAdopted the count of
		// conns currently in flight between the two (celeris#624).
		TransplantAdopted:           pm.TransplantAdopted + sm.TransplantAdopted,
		TransplantDetached:          pm.TransplantDetached + sm.TransplantDetached,
		TransplantAdoptSlotOccupied: pm.TransplantAdoptSlotOccupied + sm.TransplantAdoptSlotOccupied,
		// The four silent drop points the residual above used to hide.
		// Cumulative, one per lost-or-recovered hand-off, and a hand-off
		// has exactly one source and one target, so summing the pair is
		// the count of events — never a double count (celeris#624).
		TransplantHandoffRefused: pm.TransplantHandoffRefused + sm.TransplantHandoffRefused,
		TransplantDrainStopped:   pm.TransplantDrainStopped + sm.TransplantDrainStopped,
		TransplantStranded:       pm.TransplantStranded + sm.TransplantStranded,
		TransplantAdoptRefused:   pm.TransplantAdoptRefused + sm.TransplantAdoptRefused,
		CloseMissingConnState:    pm.CloseMissingConnState + sm.CloseMissingConnState,
		// The celeris#657 hand-off loss witnesses. io_uring-only and
		// cumulative, and each event (a stale data CQE, a hand-off) happens
		// on exactly one sub-engine, so the sum counts events once. After a
		// switch the stale CQEs keep arriving on the sub-engine that made
		// the hand-off, which is now the standby: dropping the standby's
		// half would hide exactly the loss these exist to report.
		StaleRecvDataClosed:       pm.StaleRecvDataClosed + sm.StaleRecvDataClosed,
		StaleRecvDataTransplanted: pm.StaleRecvDataTransplanted + sm.StaleRecvDataTransplanted,
		StaleRecvDataUnattributed: pm.StaleRecvDataUnattributed + sm.StaleRecvDataUnattributed,
		TransplantHandoffInFlight: pm.TransplantHandoffInFlight + sm.TransplantHandoffInFlight,
		// The fd-lifetime rule's counters (celeris#657 PR-2), io_uring-only
		// and cumulative. A hold, a reap and a refused double claim each
		// happen on the one sub-engine making the hand-off, so the sum
		// counts each once; like the witnesses above, the standby's half
		// is where a revert's hand-offs are made.
		TransplantHeld:        pm.TransplantHeld + sm.TransplantHeld,
		TransplantReaps:       pm.TransplantReaps + sm.TransplantReaps,
		TransplantReapMisses:  pm.TransplantReapMisses + sm.TransplantReapMisses,
		TransplantHoldRescued: pm.TransplantHoldRescued + sm.TransplantHoldRescued,
		TransplantDoubleClaim: pm.TransplantDoubleClaim + sm.TransplantDoubleClaim,
		// The same rule for the refusals and fallbacks around them: each
		// is an event on the one sub-engine attempting the hand-off.
		TransplantClaimDeferred:   pm.TransplantClaimDeferred + sm.TransplantClaimDeferred,
		TransplantReapFailed:      pm.TransplantReapFailed + sm.TransplantReapFailed,
		TransplantReapUnsupported: pm.TransplantReapUnsupported + sm.TransplantReapUnsupported,
		// The same rule on the close paths (celeris#685): each close is an
		// event on the one sub-engine that owned the connection, and a
		// close of the standby's residue lands on the standby.
		CloseFDDeferred: pm.CloseFDDeferred + sm.CloseFDDeferred,
		CloseFDForced:   pm.CloseFDForced + sm.CloseFDForced,
		// The send buffers a SEND_ZC may still read (celeris#812): a hold,
		// a forced release and a retention at shutdown are each an event
		// on the one sub-engine whose connection it was.
		CloseZCNotifHeld:      pm.CloseZCNotifHeld + sm.CloseZCNotifHeld,
		CloseZCNotifForced:    pm.CloseZCNotifForced + sm.CloseZCNotifForced,
		ShutdownZCBufRetained: pm.ShutdownZCBufRetained + sm.ShutdownZCBufRetained,
		// Gauges of what each sub-engine's workers hold right now: a held
		// buffer is held by one of them, so the engine holds the sum.
		CloseZCNotifHeldNow:   pm.CloseZCNotifHeldNow + sm.CloseZCNotifHeldNow,
		CloseZCNotifHeldBytes: pm.CloseZCNotifHeldBytes + sm.CloseZCNotifHeldBytes,
		// The post-switch sweep (celeris#657 PR-3). Both sub-engines sweep,
		// in opposite directions, and only the one draining runs passes at
		// all, so the pass count sums as a rate. The residual entries are
		// GAUGES, and the sum is the whole adaptive engine's residue: after
		// a switch settles, the outgoing side's is what did not follow it
		// and the incoming side's is zero.
		TransplantSweepPasses:       pm.TransplantSweepPasses + sm.TransplantSweepPasses,
		TransplantResidualDetached:  pm.TransplantResidualDetached + sm.TransplantResidualDetached,
		TransplantResidualH2:        pm.TransplantResidualH2 + sm.TransplantResidualH2,
		TransplantResidualPinned:    pm.TransplantResidualPinned + sm.TransplantResidualPinned,
		TransplantResidualUnstarted: pm.TransplantResidualUnstarted + sm.TransplantResidualUnstarted,
		TransplantResidualBusy:      pm.TransplantResidualBusy + sm.TransplantResidualBusy,
		// The connection limit's residue: an event on the one sub-engine
		// whose accept completed (io_uring only), so the sum counts it once.
		ConnLimitRejected: pm.ConnLimitRejected + sm.ConnLimitRejected,

		// The celeris#607 recv-stall and linked-recv ledger. io_uring-only,
		// so the epoll half contributes zero and a switch simply moves which
		// side is counting.
		//
		// Counts and total durations are cumulative, so they add. The two
		// *MaxNanos fields are NOT: each is the longest SINGLE episode on its
		// sub-engine, and adding two maxima would manufacture an episode
		// nothing observed. That distinction matters here more than most,
		// because #607's whole discriminator is that an episode measured in
		// SECONDS means a connection received nothing while its peer's bytes
		// sat unread — summing two sub-second maxima into a seconds-long one
		// would fabricate exactly the signal the field exists to detect.
		RecvSQFull:                pm.RecvSQFull + sm.RecvSQFull,
		RecvStallEpisodes:         pm.RecvStallEpisodes + sm.RecvStallEpisodes,
		RecvStallNanos:            pm.RecvStallNanos + sm.RecvStallNanos,
		RecvStallMaxNanos:         max(pm.RecvStallMaxNanos, sm.RecvStallMaxNanos),
		RecvLinkedArms:            pm.RecvLinkedArms + sm.RecvLinkedArms,
		RecvLinkedBlockedNanos:    pm.RecvLinkedBlockedNanos + sm.RecvLinkedBlockedNanos,
		RecvLinkedBlockedMaxNanos: max(pm.RecvLinkedBlockedMaxNanos, sm.RecvLinkedBlockedMaxNanos),
	}
}

// standbyMetrics returns the snapshot belonging to the sub-engine that is NOT
// currently active (celeris#624). active is the pointer published by e.active;
// pm and sm are the snapshots already taken from primary and secondary, so the
// split costs no second Metrics() call and no second round of atomic loads —
// and both halves are guaranteed to come from the same pair of snapshots the
// sums were computed from.
//
// Returns the zero snapshot when the active slot is unpublished or matches
// neither sub-engine, which is also what an unbuilt lazy standby yields: a
// standby that does not exist holds no connections.
func standbyMetrics(active *engine.Engine, primary, secondary engine.Engine,
	pm, sm engine.EngineMetrics) engine.EngineMetrics {
	if active == nil {
		return engine.EngineMetrics{}
	}
	switch *active {
	case primary:
		return sm
	case secondary:
		return pm
	}
	return engine.EngineMetrics{}
}

// Type returns the engine type.
func (e *Engine) Type() engine.EngineType {
	return engine.Adaptive
}

// Addr returns the bound listener address.
func (e *Engine) Addr() net.Addr {
	if p := e.addr.Load(); p != nil {
		return *p
	}
	return nil
}

// FreezeSwitching prevents the controller from switching engines.
//
// FreezeSwitching is reference-counted: every call must be matched by a
// corresponding UnfreezeSwitching. The engine remains frozen until every
// external freeze has been released AND every driver-registered FD has been
// unregistered. This makes it safe for benchmarks and drivers to hold
// independent freezes without clobbering each other.
func (e *Engine) FreezeSwitching() {
	e.freezeState.Lock()
	e.userFreezes.Add(1)
	e.frozen.Store(true)
	e.freezeState.Unlock()
}

// UnfreezeSwitching releases one external freeze. The engine only becomes
// thawed when the external freeze count and the driver-FD count both reach
// zero. Calling UnfreezeSwitching more times than FreezeSwitching is a
// no-op (and does NOT unfreeze the engine if drivers still hold FDs).
func (e *Engine) UnfreezeSwitching() {
	e.freezeState.Lock()
	defer e.freezeState.Unlock()
	if e.userFreezes.Add(-1) < 0 {
		e.userFreezes.Store(0)
		return
	}
	e.maybeThawLocked()
}

// acquireDriverFD registers that a driver has attached a FD to the adaptive
// provider. While any driverFDs are live the engine is held frozen — a
// concurrent FreezeSwitching / UnfreezeSwitching can still run in parallel
// but the net frozen state only thaws when both counts reach zero.
func (e *Engine) acquireDriverFD() {
	e.freezeState.Lock()
	e.driverFDs.Add(1)
	e.frozen.Store(true)
	e.freezeState.Unlock()
}

// releaseDriverFD decrements the driver FD count. If no external freezes
// remain either, the engine is thawed.
func (e *Engine) releaseDriverFD() {
	e.freezeState.Lock()
	defer e.freezeState.Unlock()
	if e.driverFDs.Add(-1) < 0 {
		e.driverFDs.Store(0)
		return
	}
	e.maybeThawLocked()
}

// DriverFDCount reports the number of driver FDs currently registered on
// either sub-engine. Exposed for tests and observability.
func (e *Engine) DriverFDCount() int {
	return int(e.driverFDs.Load())
}

// SwitchRejectedCount reports how many engine-switch attempts were blocked
// by outstanding driver FDs, or deferred at the connection limit, since the
// engine started. Monotonic; useful for
// tests asserting that a switch actually happened (or did not).
func (e *Engine) SwitchRejectedCount() uint64 {
	return e.switchRejected.Load()
}

// SetFreezeCooldown sets the duration to suppress further switches after a switch.
// Zero disables the cooldown (default). This prevents oscillation under unstable load.
func (e *Engine) SetFreezeCooldown(d time.Duration) {
	e.freezeCooldown = d
}

// ActiveEngine returns the currently active engine.
func (e *Engine) ActiveEngine() engine.Engine {
	return *e.active.Load()
}

// ConnLimiter returns the server-wide connection limiter of Config.MaxConns
// that both sub-engines share, nil when the user set none.
func (e *Engine) ConnLimiter() *limit.Limiter { return e.limiter }

// ForceSwitch triggers an immediate engine switch (for testing).
func (e *Engine) ForceSwitch() {
	e.performSwitch()
}

// reusePortAddr returns the address a caller-supplied listener owns, and is
// the ONLY source of the bind address on the pre-bound-listener path.
//
// It also fails EARLY — at New(), not at the first switch — for a listener
// whose address the two sub-engines cannot both bind. The adaptive engine
// needs to put two independent sets of SO_REUSEPORT sockets on one address,
// which is a TCP-only arrangement; a Unix-socket listener would start fine on
// the start engine and only blow up later, as a 5-second bind timeout inside
// buildAndStartStandby on the first promotion. Refusing it here turns a latent
// switch-time failure into a startup error the caller can act on.
func reusePortAddr(ln net.Listener) (string, error) {
	a := ln.Addr()
	if a == nil {
		return "", fmt.Errorf("supplied Listener has no address")
	}
	switch a.Network() {
	case "tcp", "tcp4", "tcp6":
		return a.String(), nil
	default:
		return "", fmt.Errorf(
			"adaptive engine needs a TCP listener, got %s listener %q: both sub-engines must bind the same address with SO_REUSEPORT so the switch is transparent; use the std engine for this listener",
			a.Network(), a.String())
	}
}

// listenGapHook, when a test sets it, runs in Listen just before the start
// engine begins to bind: the last moment the port hold has to cover
// (celeris#616). nil in production.
var listenGapHook func(addr string)

// listenBindDeadline is how long Listen waits for the start engine to publish
// its address before it gives up, as a time.Duration in nanoseconds; 0 means
// defaultListenBindDeadline (read it with bindDeadline). A variable only so
// that a test can reach that return without waiting out 20 s (celeris#886
// item 4); nothing else writes it. It is atomic because the test writes it
// while a Listen goroutine of an earlier test may still be running and reading
// it (celeris#886 item 27).
var listenBindDeadline atomic.Int64

const defaultListenBindDeadline = 20 * time.Second

func bindDeadline() time.Duration {
	if d := listenBindDeadline.Load(); d > 0 {
		return time.Duration(d)
	}
	return defaultListenBindDeadline
}

// releasePortHold closes the socket that has held the engine's port since New
// (celeris#616), once. Safe from any goroutine: Listen and Shutdown can both
// call it, and the Swap hands the socket to exactly one of them.
func (e *Engine) releasePortHold() {
	if f := e.portHold.Swap(nil); f != nil {
		_ = f.Close()
	}
}
