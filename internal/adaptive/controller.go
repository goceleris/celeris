//go:build linux

package adaptive

import (
	"log/slog"
	"time"

	"github.com/goceleris/celeris/internal/engine"
)

// The adaptive engine starts on epoll and switches to io_uring under load
// using a DIRECT conns-per-worker policy (no benchmark fingerprinting, no
// CPU monitor required). The thresholds come from the empirical crossover on
// this hardware: epoll and io_uring tie up to ~16 conns/worker; io_uring
// pulls ahead above ~20/worker and keeps scaling while epoll plateaus
// (io_uring ~+14% at 64 conns/worker); epoll wins at ~1 conn (lower latency).
//
// Policy:
//   - On epoll, switch UP to io_uring when conns/worker sustains the up
//     threshold for sustainTicks consecutive ticks, OR snap immediately when
//     conns/worker crosses the heavy-load high-watermark (the fast path). The
//     up threshold depends on the shape of the load (upPoint): 24 under 1000
//     requests a second, and from 1000 up 12 for a small request and response,
//     1.9 for a request that carries a body (at least 2 KiB read per request)
//     and 2 for a connection per request (churn). Every one of these points,
//     the fast path included, is compared with the connections the switch
//     would MOVE: the open connections less detached streams (WebSocket, SSE)
//     and HTTP/2 connections, which stay on epoll and are served there
//     (TelemetrySnapshot.MovableConnsPerWorker). A server that holds only
//     such connections at a high count never switches up: its open
//     connections would all stay on epoll, and only new ones would land on
//     io_uring.
//   - On io_uring, revert DOWN to epoll when conns/worker sustains BELOW the
//     down threshold for sustainTicks ticks, and only after the idle window
//     (defaultIdleWindow). This one counts every open connection of the
//     io_uring engine: it has no count of the ones it could not hand back.
//     The generic up point (12) equals the down threshold and the post-4k and
//     churn up points (1.9 and 2) are under it, so there is no hysteresis
//     band: flapping is bounded by the idle window, the cooldown and the
//     oscillation lock below.
//   - Large-payload workloads (avg bytes/req above largePayloadBytes) are
//     link-bound — the engines tie — so an io_uring switch is suppressed to
//     avoid pointless churn.
//   - A safety revert fires if io_uring is active and the error rate climbs
//     above errorRevertRate, regardless of load, and regardless of the
//     standby-build backoff (celeris#656). The rate counts engine faults, not
//     sends to peers that had already gone away (celeris#856, see
//     revertErrors), per unit of work: the larger of the interval's requests
//     and its connection-seconds, so a streaming workload with a handful of
//     requests is not read as faulty (celeris#886 item 9, see faultRate). An
//     interval with fewer than minRevertFaults faults reads rate 0, so one
//     stray accept error does not revert an engine (celeris#886 item 29).
//
// The oscillation lock (3 switches in 5 min) refuses load-driven down switches
// for at least 5 min, and up switches too when an error-rate revert set it. An
// error-rate revert always goes through.
//
// The unit of every threshold below is connections per loop THE ACTIVE
// SUB-ENGINE STARTED (EngineMetrics.Workers, telemetry.go), not per requested
// worker and not per GOMAXPROCS (celeris#886 item 30 (2)). On a host of alike
// CPUs the started count is the requested one. On a big.LITTLE host the engines
// start one loop per non-little CPU (celeris#1036, #1049): 8 of 12 on msr1. The
// same load then reads 1.5 times higher, and the switch points are 2/3 of the
// connection counts of a 12-loop host: up (24 per loop, two ticks) at 192
// connections on 8 loops, 288 on 12, 384 on 16 (msa2); the fast path (48) at
// 384, 576 and 768. The constants come from one sweep on one host of 16 loops
// (io_uring ahead from about 384 connections, "~24 per worker", commit 72d947c4),
// which cannot tell a per-loop crossover from a total-connections one. Per loop
// is the reading kept, and TestControllerSwitchPointFollowsTheStartedLoops886
// pins the switch points. The load-driven switch back (12 per loop) is on in
// production on the epoll-start path (loadDownRevert and connSwitchEnabled),
// so on a host of 8 loops it needs fewer than 96 connections and on one of 16
// loops fewer than 192, counted over the ACTIVE sub-engine only (see
// evaluate), AND an idle window (see defaultIdleWindow): without the window
// two ticks under those counts were enough, and a 5 s gap between two requests
// sent a server that had moved to io_uring back to epoll.

type controllerState struct {
	activeIsPrimary bool
	lastSwitch      time.Time
	switchTimes     [6]time.Time
	switchIdx       int
	switchCount     int
	locked          bool
	lockUntil       time.Time

	// upTicks / downTicks count consecutive evaluations that satisfy the
	// switch-up / switch-down condition; a normal switch needs sustainTicks
	// of them, the heavy-load fast path needs only one. Reset on a switch
	// (recordSwitch) and whenever the condition lapses.
	upTicks   int
	downTicks int

	// faultSwitch says the last evaluate that recommended a switch did so
	// because the active engine is erroring (the error-rate safety revert), not
	// because of load. Set by evaluate on every call, read by the eval tick under
	// switchMu: a fault-driven switch is never deferred for the connection limit.
	faultSwitch bool

	// buildFailures counts consecutive failed lazy standby builds, and
	// buildRetryAt is when evaluate may next recommend a LOAD-driven switch
	// after the last of them (celeris#656). Without it the controller, whose
	// load has not changed, recommends the same failing build on the very next
	// tick. Neither touches lastSwitch or switchTimes: nothing switched, so the
	// cooldown and the oscillation lock must not count it. Neither gates the
	// io_uring error-rate safety revert, which evaluate decides above them.
	buildFailures int
	buildRetryAt  time.Time

	// resumeFailures counts consecutive switches aborted because the incoming
	// engine could not prepare its listeners (Engine.abortResume), and
	// resumeRetryAt is when evaluate may recommend a switch again after the last
	// of them: a fixed resumeBackoff, which holds off the io_uring error-rate
	// revert too, since the revert is the switch that resumes epoll and the
	// condition that made it fail has not changed. Like the build backoff it
	// touches neither lastSwitch nor switchTimes.
	resumeFailures int
	resumeRetryAt  time.Time

	// cancelBlockLogged: the Warn that the switch back is held for want of an
	// async-cancel answer has been written (once per controller).
	cancelBlockLogged bool

	// lastRecommendedFault says the last switch evaluate RECOMMENDED was the
	// error-rate safety revert (true) and not a load-driven switch (false). It is
	// written only by evaluate, where it recommends a switch, and cleared when
	// the oscillation lock expires; the one reader is the lock check in evaluate:
	// a lock that follows an error revert holds epoll too (no up switch back onto
	// the engine that just erred), while a lock that follows a load-driven switch
	// lets an up switch through. Kept in the padding after the bool above, so the
	// fields before it do not move; the idle ring follows it.
	lastRecommendedFault bool

	// The idle ring (observeIdle): one sample a tick of the cumulative request
	// and payload byte counts of both sub-engines, the newest idleN of them, so
	// the activity of the LAST idleWindow can be read (idleLongEnough). Written
	// and read under switchMu, like the rest of this struct. idleOK is false
	// until the first observation after a switch (recordSwitch) or while the
	// window is off.
	idleRing [idleRingLen]idleSample
	idleHead int // next slot to write
	idleN    int // samples held, at most idleRingLen
	idleOK   bool
}

// idleSample is the cumulative activity of both sub-engines at one tick.
type idleSample struct {
	t           time.Time
	reqs, bytes uint64
}

// idleRingLen is the most samples the ring holds: one a second for the 60 s
// window plus slack. A ring too short for the window (a test with finer steps)
// finds no sample old enough, so the server reads not idle: the safe side.
const idleRingLen = 128

// resumeBackoff is how long evaluate recommends no switch after one was aborted
// because the incoming engine could not prepare its listeners. Fixed, not
// growing: an engine that is erroring is retried every resumeBackoff at the
// latest (never every tick, never stopped for good).
const resumeBackoff = 30 * time.Second

// The idle window of the switch back (v1.6.0). A server on
// io_uring goes back to epoll only after it has been IDLE for defaultIdleWindow:
// over that time, summed over both sub-engines, no more than idleMaxRequestsPerSec
// requests a second and idleMaxBytesPerSec payload bytes a second on average.
// The window slides: it is the last defaultIdleWindow, so a long idle builds no
// credit for load that starts after it. Traffic of any kind counts as activity,
// WebSocket and HTTP/2 pings included (RequestCount is the engines' data
// receives). So a gap between requests, the 5 s between two benchmark cells, load
// that is still running and clients that keep pinging never send it back, which
// is what v1.5.11 did (it stayed on io_uring), and a server whose open
// connections send nothing is back on epoll as at start. The floors let a health check or a probe every few seconds count as
// idle: under them the window would never close and the switch back would be off.
// All three are SOFT figures chosen by reasoning (60 s is twelve times the 5 s
// gap and twice the cooldown), not measured.
const (
	defaultIdleWindow     = 60 * time.Second
	idleMaxRequestsPerSec = 1.0
	idleMaxBytesPerSec    = 16 << 10
)

// A failed lazy standby build backs off for standbyBuildBackoffBase, doubling
// with each consecutive failure up to standbyBuildBackoffMax (celeris#656).
// The backoff holds off the load-driven switches only; evaluate decides the
// io_uring error-rate safety revert above it.
const (
	standbyBuildBackoffBase = 30 * time.Second
	standbyBuildBackoffMax  = 10 * time.Minute
)

type controller struct {
	primary   engine.Engine // epoll  (low-conns winner / starting engine)
	secondary engine.Engine // io_uring (high-conns winner)
	sampler   TelemetrySampler
	state     controllerState

	evalInterval time.Duration
	cooldown     time.Duration

	upThreshold       float64 // conns/worker: epoll → io_uring
	downThreshold     float64 // conns/worker: io_uring → epoll (the switch back also needs the idle window)
	highWatermark     float64 // conns/worker: heavy-load fast-path snap
	largePayloadBytes float64 // avg bytes/req above which io_uring is suppressed
	errorRevertRate   float64 // io_uring fault rate (see revertErrors) above which we revert to epoll
	sustainTicks      int     // consecutive ticks required for a normal switch

	// The shape-dependent up points (v1.6.0 retune, see upPoint). A zero
	// genericUpThreshold turns the whole table off and upThreshold alone is the
	// up point, as in 528964e6; newController leaves it off so the older tests
	// exercise the 24 and 48 alone, and enableShapeUpPoints (called by New) sets
	// the production values. The constants come from the epoll against io_uring
	// curves run on msa2-server (16 loops) and msr1 (8 loops).
	genericUpThreshold  float64 // conns/worker: up point of a small-payload workload at or above shapeRPSFloor
	post4kUpThreshold   float64 // conns/worker: up point of a request that carries a body (post4kMinReadBytes)
	churnUpThreshold    float64 // conns/worker: up point of a connection-per-request workload (churnMaxReqsPerConn)
	shapeRPSFloor       float64 // requests/s below which only upThreshold (24) and highWatermark (48) apply
	post4kMinReadBytes  float64 // bytes READ per request from which a request is the post-4k class
	churnMaxReqsPerConn float64 // requests per accepted connection under which a load is the churn class

	// connSwitchEnabled gates the two LOAD-driven switches, the conns-per-worker
	// UP switch (epoll→io_uring) and, with loadDownRevert, the switch back.
	// Production sets it true ONLY on the epoll-start path with io_uring viable
	// and a non-h2c protocol: there, a sustained high-concurrency ramp should
	// promote NEW connections to io_uring (it wins from ~12 conns/worker for h1
	// small payloads above 1000 requests a second, 24 below), and a sustained idle (idleWindow) sends new connections
	// back to epoll. It is false when io_uring is the start engine (nothing
	// better to switch up to, and so no switch back to undo), when io_uring is
	// unviable, or for h2c. The always-on error-revert below is independent of
	// this flag. The engine sets it directly from the profile in New().
	connSwitchEnabled bool

	// loadDownRevert gates the LOAD-driven io_uring→epoll switch back
	// (evaluateDown). It is ON in production, within connSwitchEnabled's scope.
	// The switch moves where NEW connections land. Idle HTTP/1.1 keep-alive
	// connections are handed to epoll. The others stay on io_uring and are
	// served there. Driver FDs freeze the controller instead, see evaluate. The
	// always-on error-revert is independent of this flag. The switch back is
	// also held while the active io_uring engine got no async-cancel answer
	// (asyncCancelBlocksSwitchBack). It also needs the server to have been idle
	// for idleWindow (observeIdle). newController defaults it true and New()
	// leaves it so.
	loadDownRevert bool

	// idleWindow is how long the server must stay idle (see defaultIdleWindow)
	// before the load-driven switch back is recommended. Zero turns the window
	// off: the switch back then needs only sustainTicks ticks under
	// downThreshold, as in 528964e6. newController leaves it zero so the
	// conns-per-worker unit tests exercise the thresholds alone; New() sets the
	// production value with loadDownRevert.
	idleWindow            time.Duration
	idleMaxRequestsPerSec float64
	idleMaxBytesPerSec    float64

	logger *slog.Logger
}

func newController(primary, secondary engine.Engine, sampler TelemetrySampler, logger *slog.Logger) *controller {
	return &controller{
		primary:      primary,
		secondary:    secondary,
		sampler:      sampler,
		evalInterval: 1 * time.Second,
		cooldown:     30 * time.Second,
		// Thresholds from the epoll-vs-io_uring sweep: io_uring overtakes epoll
		// at ~24 conns/worker for h1 small payloads (was 20); the heavy-load
		// fast-path snaps only well past the crossover (48); large payloads are
		// link-bound (engines tie) above 8 KB so suppress the switch there.
		upThreshold:       24.0,
		downThreshold:     12.0,
		highWatermark:     48.0,
		largePayloadBytes: 8192.0,
		errorRevertRate:   0.05,
		sustainTicks:      2,
		// Both default ON so the conns-per-worker unit tests exercise the policy;
		// the production New() path sets connSwitchEnabled from the kernel/feature
		// profile and leaves loadDownRevert on.
		connSwitchEnabled: true,
		loadDownRevert:    true,
		logger:            logger,
		state: controllerState{
			activeIsPrimary: true,
		},
	}
}

// The production shape constants (see controller.genericUpThreshold). Per loop
// the active sub-engine started, the same unit as every other threshold here.
const (
	// genericUpThreshold: io_uring is ahead of epoll, or ties, from 12
	// connections per loop on both hosts for a small request and a small
	// response, and a build left on epoll from 12 is 4 to 5 per cent under v1.5.11
	// on msa2-server for the StreamWriter rows (candidate epoll over fresh v1.5.11
	// epoll 0.962 at 12, 0.953 at 16).
	defaultGenericUpThreshold = 12.0
	// post-4k (a 4 KiB request body): io_uring is ahead from 1 connection per
	// loop on msa2-server; on msr1 there is no loss at 2 and 4 (the floors there
	// are 26 and 22 per cent, so unresolved, not shown equal). The point is 1.9:
	// no measured count lies between 1.9 and 2, and 32 connections on 16 loops
	// (exactly 2.0, the cell the point exists for) is then off the edge, where one
	// connection short would reset the count.
	defaultPost4kUpThreshold = 1.9
	// churn (one request per connection, closed after it): io_uring is ahead at 1
	// to 2 per loop on msa2-server and at every count on msr1.
	defaultChurnUpThreshold = 2.0
	// defaultShapeRPSFloor keeps an idle keep-alive pool and a streaming
	// workload (a few long requests) on the old points: the lowest load that must
	// switch is 15,271 requests/s (msr1 driver-pg-read-range), the idle and paced
	// rows of the acceptance run are 0.1 to 1.
	defaultShapeRPSFloor = 1000.0
	// defaultPost4kMinReadBytes: bytes READ per request, request side only, so a
	// large response does not classify as a body (the 8 KiB read+written limit,
	// largePayloadBytes, is checked first and unchanged).
	defaultPost4kMinReadBytes = 2048.0
	// defaultChurnMaxReqsPerConn: a connection that carries fewer than two requests.
	defaultChurnMaxReqsPerConn = 2.0
)

// enableShapeUpPoints sets the production shape constants. New calls it; the
// older tests leave the table off.
func (c *controller) enableShapeUpPoints() {
	c.genericUpThreshold = defaultGenericUpThreshold
	c.post4kUpThreshold = defaultPost4kUpThreshold
	c.churnUpThreshold = defaultChurnUpThreshold
	c.shapeRPSFloor = defaultShapeRPSFloor
	c.post4kMinReadBytes = defaultPost4kMinReadBytes
	c.churnMaxReqsPerConn = defaultChurnMaxReqsPerConn
}

// upPoint is the conns per loop at which a sustained switch up is recommended
// for this snapshot. The 8 KiB read+written limit and the fast path are not
// part of it: evaluateUp checks the limit first and the fast path stays 48.
//
// With the table off, or under shapeRPSFloor requests a second (the floor itself
// counts as above it), it is
// upThreshold (24), as before. Above the floor it is the lowest of the classes
// the snapshot is in: churn (fewer than churnMaxReqsPerConn requests per accepted
// connection), post-4k (at least post4kMinReadBytes read per request), and the
// generic point otherwise. Never above upThreshold. A pure function of one
// snapshot, no state, no setter: nothing can change a class from outside.
func (c *controller) upPoint(snap TelemetrySnapshot) float64 {
	if c.genericUpThreshold <= 0 || snap.ThroughputRPS < c.shapeRPSFloor {
		return c.upThreshold
	}
	p := c.genericUpThreshold
	if c.churnUpThreshold > 0 && snap.AcceptRate > 0 && snap.ThroughputRPS < c.churnMaxReqsPerConn*snap.AcceptRate {
		p = min(p, c.churnUpThreshold)
	}
	if c.post4kUpThreshold > 0 && snap.BytesReadPerReq >= c.post4kMinReadBytes {
		p = min(p, c.post4kUpThreshold)
	}
	return min(p, c.upThreshold)
}

// evaluate decides whether a switch is warranted given the current load. It
// returns true when the engine should switch to its standby. The decision is
// driven entirely by conns-per-worker (with payload-size and error-rate
// refinements); the frozen check, oscillation lock and cooldown gate it.
func (c *controller) evaluate(now time.Time, frozen bool) bool {
	c.state.faultSwitch = false
	// The idle ring takes a sample every tick, frozen or not, in cooldown or not:
	// it measures what the server did, not what the controller may do.
	c.observeIdle(now)
	if frozen {
		return false
	}

	inLock := false // locked with io_uring active: only the error-rate revert may go on
	if c.state.locked {
		if now.Before(c.state.lockUntil) {
			// Locked. On io_uring the load-driven switch back is refused, below,
			// after the error-rate revert, which always goes through. On epoll the
			// only switch evaluate can recommend is the UP switch, and that one
			// goes on through the cooldown and evaluateUp below, with the sustain
			// count: a load that stays high does not wait out the lock on the
			// slower engine. An up taken inside the lock is recorded like any
			// switch, so it re-arms the lock when it is the third switch within
			// 5 min. The one exception is a lock that follows an error-rate
			// revert: epoll stays held, with no up switch back onto the engine
			// that just erred.
			if c.activeEngine().Type() == engine.IOUring {
				inLock = true
			} else if c.state.lastRecommendedFault {
				return false
			}
		} else {
			c.state.locked = false
			c.state.lastRecommendedFault = false
			if lockPad98Keep == nil { // never true: only keeps lockPad98 in the binary (lockpad_98_linux.go)
				lockPad98()
			}
			c.logger.Info("oscillation lock expired")
		}
	}

	if !c.state.lastSwitch.IsZero() && now.Sub(c.state.lastSwitch) < c.cooldown {
		return false
	}

	// The connections counted are the ACTIVE engine's, per loop it started. The
	// switch moves the connections that are between requests (keep-alives) and
	// new connections land on the other engine; detached streams (WebSocket,
	// SSE) and HTTP/2 and h2c connections stay where they are. The switch up
	// therefore counts what the switch would move and leaves those out
	// (MovableConnsPerWorker); the switch back counts every connection of the
	// io_uring engine. Connections a paused engine still holds are in neither
	// count, but their traffic is still activity for the idle window
	// (activityTotals sums both sub-engines), so clients that keep sending
	// hold the switch back. Connections that cannot move for a passing reason
	// (a request still being read, a response still being sent) are counted in;
	// a detached stream the server has just ended is counted in until its close
	// finishes. Keep-alives still on the standby when the up switch lands are
	// not in the count.
	//
	// Sample on EVERY tick that gets this far, before any of the celeris#656
	// backoff below can return: liveSampler is delta-based against the previous
	// sample (telemetry.go), so a tick that skips it widens the next tick's
	// window to the whole skipped span and smears a fresh error burst across it.
	active := c.activeEngine()
	snap := c.sampler.Sample(active)
	// Two counts, on purpose. The switch UP decides on what it would move: the
	// open connections less detached streams and HTTP/2 connections, which stay
	// on epoll whatever happens (MovableConnsPerWorker). The switch BACK decides
	// on every open connection of the io_uring engine (ConnsPerWorker): io_uring
	// has no such count, and the raw count is the side that keeps the server on
	// io_uring longer.
	rawCPW := snap.ConnsPerWorker
	upCPW := snap.MovableConnsPerWorker()

	if active.Type() == engine.IOUring {
		// Safety error-revert is ALWAYS active, independent of connSwitchEnabled
		// AND of the standby-build backoff below: if io_uring starts erroring on
		// this deployment, fall back to epoll. It is decided here, above the
		// backoff, because on the io_uring-start path (New sets connSwitchEnabled
		// false there, which gates both load-driven switches) it is the ONLY
		// switch evaluate can ever recommend: a backoff over it would leave an
		// erroring engine serving for as long as standbyBuildBackoffMax. A
		// revert whose epoll standby build
		// keeps failing therefore keeps retrying — the failed build is bounded
		// work that leaves nothing behind, and there is no other way back.
		if snap.ErrorRate > c.errorRevertRate {
			if now.Before(c.state.resumeRetryAt) {
				// The last switch was aborted: the incoming engine could not
				// listen. Held for resumeBackoff, then tried again.
				return false
			}
			c.state.downTicks = 0
			c.state.upTicks = 0
			c.state.faultSwitch = true
			c.state.lastRecommendedFault = true
			c.logSwitch("io_uring", "epoll", "error-rate safety revert", snap)
			return true
		}
		if inLock {
			// The oscillation lock refuses the load-driven switch back.
			return false
		}
	}

	// celeris#656: hold off the LOAD-driven switches while a failed lazy standby
	// build backs off. The load that asked for the build has not changed, so
	// without this the controller recommends the same failing build on the very
	// next tick.
	if now.Before(c.state.buildRetryAt) || now.Before(c.state.resumeRetryAt) {
		return false
	}

	if active.Type() == engine.IOUring {
		if !c.connSwitchEnabled || !c.loadDownRevert {
			// The load-driven switch back is off where connSwitchEnabled is
			// (the io_uring-start path, an unviable io_uring, h2c). Only the
			// error-revert above moves us there.
			return false
		}
		if c.asyncCancelBlocksSwitchBack(active) {
			// The active io_uring engine got no async-cancel answer, so it
			// cannot hand a connection back to epoll: the switch back is not
			// recommended. The error-revert above is not held by this.
			c.state.downTicks = 0
			c.state.upTicks = 0
			return false
		}
		if c.evaluateDown(now, snap, rawCPW) {
			c.state.lastRecommendedFault = false
			return true
		}
		return false
	}
	// epoll active.
	if !c.connSwitchEnabled {
		return false
	}
	if c.evaluateUp(snap, upCPW) {
		c.state.lastRecommendedFault = false
		return true
	}
	return false
}

// evaluateUp runs while epoll is active and considers a switch UP to io_uring.
// cpw is the movable count per loop (TelemetrySnapshot.MovableConnsPerWorker):
// every up point, the fast path and the shape table alike, is compared with the
// connections the switch would move, not with the streams that stay on epoll.
func (c *controller) evaluateUp(snap TelemetrySnapshot, cpw float64) bool {
	// Large payloads are link-bound: the engines tie, so never switch up.
	// Keep upTicks pinned at zero so a later small-payload burst restarts the
	// sustain count from scratch.
	largePayload := snap.BytesPerReq >= c.largePayloadBytes

	switch {
	case !largePayload && cpw >= c.highWatermark:
		// Heavy-load fast path: snap immediately on a single tick.
		c.state.upTicks++
		c.state.downTicks = 0
		c.logSwitch("epoll", "io_uring", "heavy-load fast path", snap)
		return true
	case !largePayload && cpw >= c.upPoint(snap):
		c.state.upTicks++
		c.state.downTicks = 0
		if c.state.upTicks >= c.sustainTicks {
			c.logSwitch("epoll", "io_uring", "sustained high load", snap)
			return true
		}
	default:
		c.state.upTicks = 0
	}
	c.state.downTicks = 0
	return false
}

// asyncCancelAnswerer is what an io_uring sub-engine says about the kernel's
// answer to the async-cancel probe (iouring.Engine.AsyncCancelFlags). An engine
// that does not have it (epoll, a unit test's mock) is not held.
type asyncCancelAnswerer interface{ AsyncCancelFlags() bool }

// switchBackBlockedByNoCancel reports whether eng is an io_uring engine that
// has no async-cancel answer. Without the flags its hand-off cannot reap an
// armed recv, so a connection it holds stays on it, and the switch back to
// epoll would leave idle keep-alives pinned to a paused engine for good. A
// kernel that rejects the flags never gets an io_uring engine; the case this
// holds is a 5.19+ kernel whose probe got no answer.
func switchBackBlockedByNoCancel(eng engine.Engine) bool {
	if eng == nil || eng.Type() != engine.IOUring {
		return false
	}
	a, ok := eng.(asyncCancelAnswerer)
	return ok && !a.AsyncCancelFlags()
}

// asyncCancelBlocksSwitchBack is switchBackBlockedByNoCancel for evaluate, which
// says so once per controller in the log, not on every tick.
func (c *controller) asyncCancelBlocksSwitchBack(active engine.Engine) bool {
	if !switchBackBlockedByNoCancel(active) {
		return false
	}
	if !c.state.cancelBlockLogged {
		c.state.cancelBlockLogged = true
		c.logger.Warn("not switching back to epoll: the io_uring engine has no async-cancel answer, so it cannot hand its connections back")
	}
	return true
}

// evaluateDown runs while io_uring is active and considers a revert to epoll
// for load. The error-rate safety revert is decided in evaluate, above every
// load check, so it is not repeated here.
func (c *controller) evaluateDown(now time.Time, snap TelemetrySnapshot, cpw float64) bool {
	if cpw < c.downThreshold {
		c.state.downTicks++
		if c.state.downTicks >= c.sustainTicks && c.idleLongEnough(now) {
			c.state.upTicks = 0
			reason := "sustained low load"
			if c.idleWindow > 0 {
				reason = "sustained idle"
			}
			c.logSwitch("io_uring", "epoll", reason, snap)
			return true
		}
	} else {
		c.state.downTicks = 0
	}
	c.state.upTicks = 0
	return false
}

// activityTotals is the cumulative request count and payload byte count
// (BytesRead + BytesWritten) of both sub-engines. The standby counts: after an
// up switch the keep-alive connections that stayed on epoll are still served by
// it, and a detached WebSocket or SSE connection moves bytes: RequestCount counts
// the engines' data receives, so each frame it receives counts as one request
// here, and a heartbeat counts as activity.
// A lazy standby slot that is not built yet is nil.
func (c *controller) activityTotals() (reqs, bytes uint64) {
	for _, e := range [2]engine.Engine{c.primary, c.secondary} {
		if e == nil {
			continue
		}
		m := e.Metrics()
		reqs += m.RequestCount
		bytes += m.BytesRead + m.BytesWritten
	}
	return reqs, bytes
}

// observeIdle records one activity sample a tick. It runs once a tick, and only
// while it can matter: the idle window is on and io_uring is the active engine.
// The server is idle when, over the last idleWindow, it did no more than the
// floors allow on average: a window that slides, so a long idle builds no credit
// for load that starts after it (idleLongEnough reads the ring).
func (c *controller) observeIdle(now time.Time) {
	st := &c.state
	if c.idleWindow <= 0 || !c.loadDownRevert || !c.connSwitchEnabled || c.activeEngine().Type() != engine.IOUring {
		st.idleOK = false
		return
	}
	reqs, bytes := c.activityTotals()
	if !st.idleOK {
		st.idleHead, st.idleN, st.idleOK = 0, 0, true
	}
	st.idleRing[st.idleHead] = idleSample{t: now, reqs: reqs, bytes: bytes}
	st.idleHead = (st.idleHead + 1) % idleRingLen
	if st.idleN < idleRingLen {
		st.idleN++
	}
}

// idleLongEnough reports whether the server has been idle for the whole window:
// the newest sample is at least idleWindow after a sample the ring still holds,
// and the requests and payload bytes between that sample and the newest are no
// more than the floors times the time between them. The reference is the newest
// sample that is at least idleWindow old, so the interval is the last window
// (up to one tick more). With the window off (zero) it is always true.
func (c *controller) idleLongEnough(_ time.Time) bool {
	if c.idleWindow <= 0 {
		return true
	}
	st := &c.state
	if !st.idleOK || st.idleN < 2 {
		return false
	}
	at := func(k int) idleSample { return st.idleRing[(st.idleHead-1-k+2*idleRingLen)%idleRingLen] } // k = 0 is the newest
	end := at(0)
	for k := 1; k < st.idleN; k++ {
		s := at(k)
		age := end.t.Sub(s.t)
		if age < c.idleWindow {
			continue
		}
		secs := age.Seconds()
		return float64(satSub(end.reqs, s.reqs)) <= c.idleMaxRequestsPerSec*secs &&
			float64(satSub(end.bytes, s.bytes)) <= c.idleMaxBytesPerSec*secs
	}
	return false
}

func (c *controller) activeEngine() engine.Engine {
	if c.state.activeIsPrimary {
		return c.primary
	}
	return c.secondary
}

// logSwitch logs a recommended switch. conns_per_worker is the raw figure (every
// open connection per loop); movable_conns_per_worker is the one the switch up
// compared (it equals the raw figure when nothing is counted out), with the
// connections it left out and kept in alongside.
func (c *controller) logSwitch(from, to, reason string, snap TelemetrySnapshot) {
	args := make([]any, 0, 24+2*len(errorBucketNames))
	args = append(args,
		"from", from,
		"to", to,
		"reason", reason,
		"conns_per_worker", snap.ConnsPerWorker,
		"movable_conns_per_worker", snap.MovableConnsPerWorker(),
		"non_movable_connections", max(snap.NonMovableConnections, 0),
		"movable_connections", snap.MovableConnections(),
		"bytes_per_req", snap.BytesPerReq,
		"error_rate", snap.ErrorRate,
		"rate_denominator", snap.RateDenominator,
		"conn_seconds", snap.ConnSeconds,
		"active_connections", snap.ActiveConnections,
	)
	// One attr per bucket that grew in the interval, so a revert can be
	// attributed to a bucket after the fact (celeris#886). The attrs are not
	// parts of a sum: error_rate leaves error_send_peer_gone out (revertErrors)
	// and the line carries it all the same.
	for i := range errorBucketNames {
		if d := snap.ErrorDelta[i]; d != 0 {
			args = append(args, errorBucketNames[i], d)
		}
	}
	c.logger.Info("engine switch recommended", args...)
}

// recordSwitch updates controller state after a switch has been performed.
func (c *controller) recordSwitch(now time.Time) {
	c.state.activeIsPrimary = !c.state.activeIsPrimary
	// The engine that just became active is measured from now on, not from
	// the last time it was sampled (celeris#856, liveSampler.Rebase).
	if r, ok := c.sampler.(interface{ Rebase(engine.Engine) }); ok {
		if act := c.activeEngine(); act != nil {
			r.Rebase(act)
		}
	}
	c.state.lastSwitch = now
	c.state.upTicks = 0
	c.state.downTicks = 0
	c.state.idleOK = false // the idle window runs from the first tick after a switch

	c.state.switchTimes[c.state.switchIdx%len(c.state.switchTimes)] = now
	c.state.switchIdx++
	if c.state.switchCount < len(c.state.switchTimes) {
		c.state.switchCount++
	}

	// Oscillation detection: 3+ switches in 5 minutes → lock for 5 minutes.
	if c.state.switchCount >= 3 {
		oldest := c.state.switchTimes[(c.state.switchIdx-3)%len(c.state.switchTimes)]
		if now.Sub(oldest) < 5*time.Minute {
			c.state.locked = true
			c.state.lockUntil = now.Add(5 * time.Minute)
			c.logger.Warn("oscillation detected, locking switches", "until", c.state.lockUntil)
		}
	}
}

// recordStandbyBuildFailure updates controller state after a lazy standby
// build failed and the switch was abandoned, and returns how long evaluate
// now holds off the load-driven switches (celeris#656); the error-rate safety
// revert is never held off. The sustain count restarts too, so a sustained
// ramp must be seen again after the backoff.
func (c *controller) recordStandbyBuildFailure(now time.Time) time.Duration {
	c.state.buildFailures++
	backoff := standbyBuildBackoffMax
	// The shift is bounded: 30s<<5 is already past the cap, and an unbounded
	// count of failures over a long uptime would overflow it.
	if n := c.state.buildFailures - 1; n < 5 {
		backoff = min(standbyBuildBackoffBase<<n, standbyBuildBackoffMax)
	}
	c.state.buildRetryAt = now.Add(backoff)
	c.state.upTicks = 0
	c.state.downTicks = 0
	return backoff
}

// recordResumeFailure updates controller state after a switch was aborted
// because the incoming engine could not prepare its listeners, and returns how
// long evaluate recommends no switch. Nothing switched, so activeIsPrimary, the
// cooldown and the oscillation lock do not move. The sustain count restarts, so
// a sustained ramp must be seen again after the backoff.
func (c *controller) recordResumeFailure(now time.Time) time.Duration {
	c.state.resumeFailures++
	c.state.resumeRetryAt = now.Add(resumeBackoff)
	c.state.upTicks = 0
	c.state.downTicks = 0
	return resumeBackoff
}

// recordResumeOK clears the count of aborted switches once an incoming engine
// has prepared its listeners.
func (c *controller) recordResumeOK() {
	c.state.resumeFailures = 0
}

// recordStandbyBuilt clears the build backoff once a lazy standby has started.
func (c *controller) recordStandbyBuilt() {
	c.state.buildFailures = 0
	c.state.buildRetryAt = time.Time{}
}
