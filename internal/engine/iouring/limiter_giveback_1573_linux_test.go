//go:build linux

package iouring

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/portcheck"
	"github.com/goceleris/celeris/internal/resource"
)

// The Config.MaxConns slot of a connection that a marked worker takes and
// closes (celeris#1573). A worker takes a slot (TryAcquire) before it calls
// accept4, so every connection it takes on the stop path owes exactly one
// give-back. Engine.Abandon raises Worker.abandoned first, and the two places
// that accept on the stop path read it around the registration:
//
//   - before it (the mark is up when accept4 has returned): the descriptor is
//     closed, nothing is registered, and the slot is given back by an explicit
//     releaseConn that celeris#1573 added, in drainQueueAtShutdown (the
//     shutdown's drain of the accept queue) and in acceptQueuedOnPause (the
//     pause's pass over the accept queue);
//   - after it (the mark went up while the connection was being registered):
//     closeConnsFrom closes it through closeConn, and the slot goes back at
//     finishClose or, when the close is deferred, at the close loop of
//     Worker.shutdown.
//
// The cells below force each of the four states and assert, once the worker
// has ended, that the limiter's count is zero (a slot taken and not given
// back leaves it above zero, one given back twice leaves it below) and that no
// server-side socket of the listener's port is left open (a descriptor
// closed by nobody). Neither assertion is read in the instant Listen returns:
// Engine.Abandon makes Listen return while a worker that was not stuck is
// still closing, so both are polled to their final value, with a bound.
//
// Three tags name what a log line says. GIVEBACK1573 limiter and GIVEBACK1573
// descriptors are the two assertions above. GIVEBACK1573 setup is an engine
// that did not start, and GIVEBACK1573 not exercised is a state the cell did
// not reach: both fail the cell, so a cell that passes has run the path it
// names, and says so in one GIVEBACK1573 EXERCISED line.
//
// The engine has two workers (resource.MinWorkers: Config.Validate refuses
// one), sharing one limiter, the server-wide Config.MaxConns. The cells drive
// the first worker only: the second worker's listener is kept empty (a
// connection that the kernel hands to it is taken from its queue by the test),
// so that its stop path has nothing to take.
//
// A worker runs one TryAcquire and one accept4 per queued connection with no
// test seam between them. The drain's "before the registration" cell therefore
// parks the worker inside accept4 itself: the listening socket is made
// blocking and its queue emptied behind the worker's back (the drain read the
// queue's length once, at its start), so the drain's second accept4 waits with
// its slot taken. The mark is then stored (the store Engine.Abandon makes
// first; its later SHUT_RD of the listener would end the accept4 with an error
// and take the failed-accept branch instead) and a client connects, which
// returns the accept4 into the branch under test. No production code is
// changed.

// giveBackMax1573 is Config.MaxConns of the cells below; giveBackQueued1573
// and giveBackPausedQueued1573 are the connections waiting in the first
// worker's listener queue when the drain and the pause pass run.
const (
	giveBackMax1573          = 4
	giveBackQueued1573       = 6
	giveBackPausedQueued1573 = 3
)

// giveBack1573 is one cell's engine and the state its hooks share with the
// test goroutine.
type giveBack1573 struct {
	run  *engineRun896
	tcp  *net.TCPAddr
	limP atomic.Pointer[limit.Limiter]

	// The worker the cell drives and the other one, with their listeners.
	target   atomic.Pointer[Worker]
	a, b     *Worker
	afd, bfd int

	// OnConnect calls onReg once, on the worker thread, for the first
	// connection registered by a function whose name contains phase, while
	// armed. A registration in the drain or the pause pass is the only
	// OnConnect call after the worker is armed: the listener's accept is
	// cancelled and nothing else accepts.
	phase string
	onReg func()
	armed atomic.Bool
	once  sync.Once

	lfd atomic.Int64 // the listener of the first worker, seen by cancelAcceptSeam

	exercised    atomic.Bool
	hits         atomic.Int64 // calls of the hook or the pause seam that count
	queuedAtSeam atomic.Int64 // the first worker's queue length when its stop path began
	countAtSeam  atomic.Int64 // the limiter's count when the first worker reached cancelAccept
	countAtReg   atomic.Int64 // ... when onReg ran, or when the pause pass was held after accept4
}

// inFrame1573 reports whether a function whose name contains name is on the
// calling goroutine's stack.
func inFrame1573(name string) bool {
	pc := make([]uintptr, 48)
	n := runtime.Callers(2, pc)
	frames := runtime.CallersFrames(pc[:n])
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, name) {
			return true
		}
		if !more {
			return false
		}
	}
}

func (g *giveBack1573) onConnect(string) {
	if !g.armed.Load() || g.onReg == nil || !inFrame1573(g.phase) {
		return
	}
	g.once.Do(func() {
		g.hits.Add(1)
		g.onReg()
	})
}

// exercisedAt1573 records that the path the cell names was reached, in one log
// line that a run's reader and the workflow look for.
func (g *giveBack1573) exercisedAt1573(t *testing.T, format string, args ...any) {
	t.Helper()
	g.exercised.Store(true)
	t.Logf("GIVEBACK1573 EXERCISED %s: %s", t.Name(), fmt.Sprintf(format, args...))
}

// startGiveBack1573 starts an io_uring engine of two workers with
// Config.MaxConns set. The listeners have no TCP_DEFER_ACCEPT, so a connection
// is in an accept queue from its handshake. release frees whatever a hook of
// the test holds. An engine that does not start fails the cell with the tag
// GIVEBACK1573 setup, never a skip; the one skip is a host whose RLIMIT_MEMLOCK
// funds fewer than two workers (a failure under CELERIS_REQUIRE_IOURING_WORKERS=1),
// which each top-level test checks before its first t.Run (needWorkers895), because
// the `unit` job's package step allows a skipped top-level test by name and cannot
// allow a subtest.
func startGiveBack1573(t *testing.T, g *giveBack1573, release func()) string {
	t.Helper()
	addr := freeAddr639(t)
	var run *engineRun896
	_, _, err := retryRingENOMEM(func() error {
		e, err := New(resource.Config{
			Addr:               addr,
			Engine:             engine.IOUring,
			Protocol:           engine.Auto,
			AsyncHandlers:      true,
			DisableDeferAccept: true,
			OnConnect:          g.onConnect,
			Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
			Resources:          resource.Resources{Workers: resource.MinWorkers, MaxConns: giveBackMax1573},
		}, &pauseRouteHandler1573{})
		if err != nil {
			if isRingStartPressure(err) {
				return err
			}
			t.Fatalf("GIVEBACK1573 setup: New: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done, returned := listenAsync896(ctx, e)
		run = &engineRun896{e: e, cancel: cancel, done: done, returned: returned}
		for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); {
			if e.Addr() != nil {
				return nil
			}
			select {
			case lerr := <-done:
				cancel()
				return lerr
			case <-time.After(time.Millisecond):
			}
		}
		cancel()
		<-done
		t.Fatalf("GIVEBACK1573 setup: engine on %s never published an address", addr)
		return nil
	})
	if err != nil {
		t.Fatalf("GIVEBACK1573 setup: engine start on %s: %v", addr, err)
	}
	run.reapAtCleanup(t, release)
	g.run = run
	lim := run.e.ConnLimiter()
	if lim == nil || lim.Max() != giveBackMax1573 {
		t.Fatalf("GIVEBACK1573 setup: limiter = %v, want one of %d", lim, giveBackMax1573)
	}
	g.limP.Store(lim)
	tcp, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		t.Fatalf("GIVEBACK1573 setup: resolve %s: %v", addr, err)
	}
	g.tcp = tcp
	run.e.mu.Lock()
	ws := append([]*Worker(nil), run.e.workers...)
	run.e.mu.Unlock()
	if len(ws) != resource.MinWorkers {
		// RLIMIT_MEMLOCK capped the request (capWorkersToMemlock): a host skip, and a
		// failure under CELERIS_REQUIRE_IOURING_WORKERS=1. Any other count is a setup error.
		if maxW := MaxWorkersForMemlock(); maxW >= 0 && maxW < resource.MinWorkers {
			skipOrFail656(t, "RLIMIT_MEMLOCK funds %d io_uring workers, the engine has %d, the test needs %d "+
				"(raise it: `ulimit -l unlimited`, or run as root)", maxW, len(ws), resource.MinWorkers)
		}
		t.Fatalf("GIVEBACK1573 setup: the engine has %d workers, want %d", len(ws), resource.MinWorkers)
	}
	g.a, g.b = ws[0], ws[1]
	g.target.Store(g.a)
	for _, p := range []struct {
		w  *Worker
		fd *int
	}{{g.a, &g.afd}, {g.b, &g.bfd}} {
		r := p.w.listenRef.Load()
		if r == nil {
			t.Fatalf("GIVEBACK1573 setup: worker %d has no listener", p.w.id)
		}
		*p.fd = r.fd
	}
	return addr
}

// stealFromOther1573 takes every connection out of the second worker's
// listener queue and closes it.
func (g *giveBack1573) stealFromOther1573() {
	for portcheck.AcceptQueueLen(g.bfd) > 0 {
		fd, _, err := unix.Accept4(g.bfd, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
		if err != nil {
			return
		}
		_ = unix.Close(fd)
	}
}

// dialToFirst1573 connects clients that send nothing until the first worker's
// listener queue holds need of them. The kernel splits connections between the
// two listeners of the port, so each one that lands on the second is taken from
// its queue. With every slot taken the workers accept none of them.
func (g *giveBack1573) dialToFirst1573(t *testing.T, addr string, need int) {
	t.Helper()
	for i := 0; i < 200 && portcheck.AcceptQueueLen(g.afd) < need; i++ {
		c, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatalf("GIVEBACK1573 not exercised: dial %d: %v", i, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		time.Sleep(5 * time.Millisecond)
		g.stealFromOther1573()
	}
	time.Sleep(100 * time.Millisecond)
	g.stealFromOther1573()
	if n := portcheck.AcceptQueueLen(g.afd); n < need {
		t.Fatalf("GIVEBACK1573 not exercised: the first worker's listener queue holds %d, want at least %d", n, need)
	}
}

// waitFor1573 polls cond for up to d.
func waitFor1573(d time.Duration, cond func() bool) bool {
	for dl := time.Now().Add(d); time.Now().Before(dl); time.Sleep(2 * time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

// abandon1573 runs Engine.Abandon on a goroutine of its own while a hook
// holds the worker, so that an Abandon that waited for the worker could not
// deadlock the test, and frees the hook when Abandon has returned (or after
// 2 s, which is reported).
func (g *giveBack1573) abandon1573(t *testing.T, release func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		g.run.e.Abandon()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Errorf("Engine.Abandon did not return within 2 s while a worker was held in a hook")
	}
	release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Errorf("Engine.Abandon did not return within 10 s of the hook's release")
	}
}

// settled1573 is what every cell asserts after the worker has ended: Listen
// returned, then the limiter's count reaches zero and stays there, and no
// server-side socket of the listener's port is open. A cell that reached its
// end without recording that it exercised its path fails.
func (g *giveBack1573) settled1573(t *testing.T) {
	t.Helper()
	lim := g.limP.Load()
	t.Logf("giveback1573 %s: %s; first worker's queue %d and limiter count %d when its stop path began, %d at the held connection",
		t.Name(), describeEngine896(g.run.e), g.queuedAtSeam.Load(), g.countAtSeam.Load(), g.countAtReg.Load())
	select {
	case err := <-g.run.done:
		if err != nil {
			t.Errorf("GIVEBACK1573 listen: Listen returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Errorf("GIVEBACK1573 listen: Listen did not return within 15 s of the stop")
	}
	if !waitFor1573(10*time.Second, func() bool { return lim.Count() == 0 }) {
		t.Errorf("GIVEBACK1573 limiter: the count is %d 10 s after the worker was marked and stopped, want 0 (a slot taken for a connection that was closed was not given back)", lim.Count())
	} else {
		time.Sleep(200 * time.Millisecond)
		if n := lim.Count(); n != 0 {
			t.Errorf("GIVEBACK1573 limiter: the count reached 0 and is %d 200 ms later (a slot was given back twice)", n)
		}
	}
	if !waitFor1573(10*time.Second, func() bool { return len(serverSideFDs959(t, g.tcp)) == 0 }) {
		t.Errorf("GIVEBACK1573 descriptors: %d server-side socket(s) of %s are still open 10 s after the worker was marked and stopped (a descriptor nobody closed)",
			len(serverSideFDs959(t, g.tcp)), g.tcp)
	}
	if !g.exercised.Load() {
		t.Fatalf("GIVEBACK1573 not exercised: the cell ended without reaching the path it names")
	}
}

// seamFn1573 is cancelAcceptSeam for a cell: when the first worker reaches
// cancelAccept it reads the state, gives back the slots the test took behind
// the workers' backs and arms the OnConnect hook. blockListener makes the
// listener blocking (the drain's parked accept4).
func (g *giveBack1573) seamFn1573(blockListener bool, inSeam chan struct{}) func(*Worker, int) {
	var seamOnce sync.Once
	return func(w *Worker, lfd int) {
		if w != g.target.Load() {
			return
		}
		seamOnce.Do(func() {
			lim := g.limP.Load()
			n := lim.Count()
			g.countAtSeam.Store(n)
			g.queuedAtSeam.Store(int64(portcheck.AcceptQueueLen(lfd)))
			g.lfd.Store(int64(lfd))
			if blockListener {
				_ = unix.SetNonblock(lfd, false) // the drain's accept4 on an empty queue waits
			}
			for ; n > 0; n-- {
				lim.Release()
			}
			g.armed.Store(true)
			close(inSeam)
		})
	}
}

// takeSlots1573 takes every slot of the limiter behind the workers' backs, so
// that the connections that arrive are not accepted: a worker finds none and
// gates.
func takeSlots1573(t *testing.T, lim *limit.Limiter) {
	t.Helper()
	for i := 0; i < giveBackMax1573; i++ {
		if !lim.TryAcquire() {
			t.Fatalf("GIVEBACK1573 not exercised: could not take slot %d", i)
		}
	}
}

// TestLimiterGiveBack1573Drain: the shutdown's drain of the accept queue
// (drainQueueAtShutdown) with Config.MaxConns set and the mark raised.
//
// The slots are taken behind the workers' backs, so the connections that
// arrive are not accepted (the workers gate at the limit and arm no accept),
// then Engine.Shutdown and the cancel of Listen's context send the workers to
// stopAccepting. cancelAccept's test seam gives the slots back before the
// first worker's drain, which therefore finds the limit free and the queue
// full.
//
//   - mark-before-registration: the first connection is registered (its
//     OnConnect call is the hook), the queue is emptied behind the worker, and
//     the worker's second accept4 waits on the blocking listener with its slot
//     taken. The mark is raised and one more client connects: accept4 returns
//     with the mark up, and the explicit releaseConn of celeris#1573 is the
//     only give-back of that slot. Without it the count stays at 1.
//   - mark-after-registration: the first connection's OnConnect call holds the
//     worker while the test runs Engine.Abandon, so the mark is up when the
//     registration ends and closeConnsFrom closes the connection. The close
//     loop of Worker.shutdown is a second route that gives the slot back, so
//     removing closeConnsFrom does not turn this cell red; a slot given back
//     twice or never does.
func TestLimiterGiveBack1573Drain(t *testing.T) {
	needWorkers895(t, resource.MinWorkers)
	t.Run("mark-before-registration", func(t *testing.T) { giveBackDrain1573(t, true) })
	t.Run("mark-after-registration", func(t *testing.T) { giveBackDrain1573(t, false) })
}

func giveBackDrain1573(t *testing.T, before bool) {
	g := &giveBack1573{phase: "drainQueueAtShutdown"}
	inSeam := make(chan struct{})
	reached := make(chan struct{}) // onReg has run
	releaseHook := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHook) }) }
	var stolen atomic.Int64

	if before {
		g.onReg = func() {
			// The queue's length was read once at the start of the drain: empty
			// the queue now, so the next accept4 has nothing to take.
			lfd := int(g.lfd.Load())
			n := portcheck.AcceptQueueLen(lfd)
			for i := n; i > 0; i-- {
				fd, _, err := unix.Accept4(lfd, unix.SOCK_CLOEXEC)
				if err != nil {
					break
				}
				_ = unix.Close(fd)
				stolen.Add(1)
			}
			g.countAtReg.Store(g.limP.Load().Count())
			close(reached)
		}
	} else {
		g.onReg = func() {
			g.countAtReg.Store(g.limP.Load().Count())
			close(reached)
			<-releaseHook
		}
	}
	setCancelAcceptSeam1229(t, g.seamFn1573(before, inSeam))
	addr := startGiveBack1573(t, g, release)
	lim := g.limP.Load()
	if before {
		// Whatever state the test ended in, a drain parked in accept4 on the
		// blocking listener is woken: Engine.Abandon's shutdown of the listener
		// ends every accept4 waiting on it (with an error, which releases the
		// slot and ends the pass), and the mark stops any pass after it. It is
		// idempotent and waits for nothing. A connection follows, for an accept4
		// that was not yet waiting.
		t.Cleanup(func() {
			g.run.e.Abandon()
			if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				_ = c.Close()
			}
		})
	}

	takeSlots1573(t, lim)
	g.dialToFirst1573(t, addr, giveBackQueued1573)
	time.Sleep(300 * time.Millisecond) // the workers see the queue and find no slot

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	if err := g.run.e.Shutdown(sctx); err != nil {
		t.Fatalf("GIVEBACK1573 setup: Shutdown: %v", err)
	}
	g.run.cancel()
	select {
	case <-inSeam:
	case <-time.After(10 * time.Second):
		t.Fatalf("GIVEBACK1573 not exercised: the first worker never reached cancelAccept (%s)", describeEngine896(g.run.e))
	}
	if n := g.countAtSeam.Load(); n != giveBackMax1573 {
		t.Fatalf("GIVEBACK1573 not exercised: the limiter counted %d when the drain was about to begin, want %d (the slots taken behind the workers' backs)", n, giveBackMax1573)
	}
	if n := g.queuedAtSeam.Load(); n < giveBackQueued1573 {
		t.Fatalf("GIVEBACK1573 not exercised: the first worker's queue held %d when its drain was about to begin, want at least %d", n, giveBackQueued1573)
	}
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatalf("GIVEBACK1573 not exercised: the drain registered no connection (%s)", describeEngine896(g.run.e))
	}

	if before {
		// The drain's second accept4 holds its slot and waits: one slot for the
		// registered connection, one for the accept4 in progress (the second
		// worker's stop path may hold one for an instant: at least).
		if !waitFor1573(5*time.Second, func() bool { return lim.Count() >= 2 }) {
			t.Fatalf("GIVEBACK1573 not exercised: the limiter counted %d, want at least 2 (the registered connection and the accept4 in progress)", lim.Count())
		}
		time.Sleep(150 * time.Millisecond)
		if n := lim.Count(); n < 2 {
			t.Fatalf("GIVEBACK1573 not exercised: the limiter counted %d after the pause, want at least 2", n)
		}
		parked := lim.Count()
		g.target.Load().abandoned.Store(true) // the first store of Engine.Abandon
		// A client that connects: the kernel hands it to one of the two
		// listeners, so up to five try, until the parked accept4 returns (the
		// second worker's listener may still be in the group).
		returned := false
		for i := 0; i < 5 && !returned; i++ {
			x, err := net.DialTimeout("tcp", addr, 5*time.Second)
			if err != nil {
				t.Fatalf("GIVEBACK1573 not exercised: the connection that returns the accept4: %v", err)
			}
			defer func() { _ = x.Close() }()
			returned = waitFor1573(time.Second, func() bool { return lim.Count() < parked })
		}
		// The accept4 returns with the mark up: the worker leaves the pass, and
		// with it the slot of the accept4 in progress.
		if !returned {
			t.Fatalf("GIVEBACK1573 not exercised: the limiter still counts %d after the mark and five connections, the parked accept4 did not return", lim.Count())
		}
		g.exercisedAt1573(t, "the drain took a connection at MaxConns %d (queue %d at its start), registered %d (OnConnect in drainQueueAtShutdown), %d more taken from the queue behind it, its next accept4 was parked holding a slot (count %d), the mark was stored and a connection returned the accept4 into the marked branch; count then %d",
			giveBackMax1573, g.queuedAtSeam.Load(), g.hits.Load(), stolen.Load(), parked, lim.Count())
	} else {
		if n := g.countAtReg.Load(); n != 1 {
			t.Fatalf("GIVEBACK1573 not exercised: the limiter counted %d while the first connection was being registered, want 1", n)
		}
		g.abandon1573(t, release)
		g.exercisedAt1573(t, "the drain took a connection at MaxConns %d (queue %d at its start), registered %d (OnConnect in drainQueueAtShutdown, count %d), and Engine.Abandon ran before its registration ended",
			giveBackMax1573, g.queuedAtSeam.Load(), g.hits.Load(), g.countAtReg.Load())
	}
	g.settled1573(t)
}

// TestLimiterGiveBack1573Pause: the pause's pass over the accept queue
// (acceptQueuedOnPause) with Config.MaxConns set and the mark raised. The
// slots are taken behind the workers' backs as in the drain's cell, and
// BeginPauseAccept sends the workers to closeListenerAfterDrain (the listeners
// have no TCP_DEFER_ACCEPT, so there is no linger), whose cancelAccept seam
// gives them back before the first worker's pass.
//
//   - mark-before-registration: acceptPauseSeam holds the pass between accept4
//     and the registration, with the connection's slot taken (the count is at
//     least 1), while the test runs Engine.Abandon. The explicit releaseConn of
//     celeris#1573 is the only give-back of that slot. Without it the count
//     stays at 1.
//   - mark-after-registration: the connection's OnConnect call holds the worker
//     while the test runs Engine.Abandon: closeConnsFrom closes it (an
//     accounting check, as in the drain's cell).
func TestLimiterGiveBack1573Pause(t *testing.T) {
	needWorkers895(t, resource.MinWorkers)
	t.Run("mark-before-registration", func(t *testing.T) { giveBackPause1573(t, true) })
	t.Run("mark-after-registration", func(t *testing.T) { giveBackPause1573(t, false) })
}

func giveBackPause1573(t *testing.T, before bool) {
	g := &giveBack1573{phase: "acceptQueuedOnPause"}
	inSeam := make(chan struct{})
	reached := make(chan struct{}) // the pass is held (before) or onReg has run (after)
	hold := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(hold) }) }

	if before {
		var passOnce sync.Once
		passSeam := func() {
			passOnce.Do(func() {
				g.hits.Add(1)
				g.countAtReg.Store(g.limP.Load().Count())
				close(reached)
				<-hold
			})
		}
		acceptPauseSeam.Store(&passSeam)
		t.Cleanup(func() { acceptPauseSeam.Store(nil) })
	} else {
		g.onReg = func() {
			g.countAtReg.Store(g.limP.Load().Count())
			close(reached)
			<-hold
		}
	}
	setCancelAcceptSeam1229(t, g.seamFn1573(false, inSeam))
	addr := startGiveBack1573(t, g, release)
	lim := g.limP.Load()

	takeSlots1573(t, lim)
	g.dialToFirst1573(t, addr, giveBackPausedQueued1573)
	time.Sleep(300 * time.Millisecond) // the workers see the queue and find no slot

	g.run.e.BeginPauseAccept()
	select {
	case <-inSeam:
	case <-time.After(10 * time.Second):
		t.Fatalf("GIVEBACK1573 not exercised: the first worker never reached the pause's cancelAccept (%s)", describeEngine896(g.run.e))
	}
	if n := g.countAtSeam.Load(); n != giveBackMax1573 {
		t.Fatalf("GIVEBACK1573 not exercised: the limiter counted %d when the pause pass was about to begin, want %d (the slots taken behind the workers' backs)", n, giveBackMax1573)
	}
	if n := g.queuedAtSeam.Load(); n < giveBackPausedQueued1573 {
		t.Fatalf("GIVEBACK1573 not exercised: the first worker's queue held %d when its pass was about to begin, want at least %d", n, giveBackPausedQueued1573)
	}
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatalf("GIVEBACK1573 not exercised: the pause's pass took no connection (%s)", describeEngine896(g.run.e))
	}
	if n := g.countAtReg.Load(); n < 1 {
		t.Fatalf("GIVEBACK1573 not exercised: the limiter counted %d while the first connection was held, want at least 1 (its slot)", n)
	}
	g.run.cancel()
	time.Sleep(100 * time.Millisecond)
	g.abandon1573(t, release)
	if before {
		// The pass is released into the marked branch: its give-back takes the
		// slot of the held connection off the count.
		waitFor1573(2*time.Second, func() bool { return lim.Count() == 0 })
		g.exercisedAt1573(t, "acceptQueuedOnPause took a connection at MaxConns %d (queue %d at its start; %d seam hit), held between accept4 and the mark check with its slot taken (count %d), Engine.Abandon ran, the pass was released into the marked branch; count then %d",
			giveBackMax1573, g.queuedAtSeam.Load(), g.hits.Load(), g.countAtReg.Load(), lim.Count())
	} else {
		g.exercisedAt1573(t, "acceptQueuedOnPause took a connection at MaxConns %d (queue %d at its start), registered %d (OnConnect in acceptQueuedOnPause, count %d), and Engine.Abandon ran before its registration ended",
			giveBackMax1573, g.queuedAtSeam.Load(), g.hits.Load(), g.countAtReg.Load())
	}
	g.settled1573(t)
}
