//go:build linux

package iouring

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// Item 98, the close gate: the engine an adaptive switch pauses keeps its
// listeners open at the end of its linger while the engine the switch made
// active is meant to accept and has no listener, so the port stays served.
// These tests use two real engines on one port, as a switch does: x is the
// outgoing one, y the incoming one.

type warnLines98 struct{ n atomic.Int64 }

func (h *warnLines98) Enabled(context.Context, slog.Level) bool { return true }
func (h *warnLines98) Handle(_ context.Context, r slog.Record) error {
	// Only the held-listener line: the engine's own start-up Warns (a worker
	// count capped by RLIMIT_MEMLOCK, a pin outcome) are not what is counted.
	if r.Level == slog.LevelWarn && strings.Contains(r.Message, "keeps its listeners open") {
		h.n.Add(1)
	}
	return nil
}
func (h *warnLines98) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *warnLines98) WithGroup(string) slog.Handler      { return h }

type eng98 struct {
	e      *Engine
	cancel context.CancelFunc
	exited chan struct{}
	warns  *warnLines98
}

func (g *eng98) stop(t *testing.T) {
	t.Helper()
	g.cancel()
	select {
	case <-g.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("engine did not stop within 10s")
	}
}

// startOn98 starts an io_uring engine with two workers (fewer under a low
// RLIMIT_MEMLOCK) on addr, which another engine of the test may share
// (ReusePort). A host without a usable io_uring skips, or fails under
// CELERIS_REQUIRE_UPSWITCH (skipOrFail656), as the other rigs do.
func startOn98(t *testing.T, addr string, disableDefer bool) *eng98 {
	t.Helper()
	warns := &warnLines98{}
	e, cancel, done := startRingRetried662(t, func() (*Engine, error) {
		return New(resource.Config{
			Addr:               addr,
			Protocol:           engine.HTTP1,
			Resources:          resource.Resources{Workers: 2},
			Logger:             slog.New(warns),
			DisableDeferAccept: disableDefer,
			ReusePort:          true,
		}.WithDefaults(), idleRespHandler662{})
	})
	g := &eng98{e: e, cancel: cancel, exited: make(chan struct{}), warns: warns}
	go func() {
		<-done
		close(g.exited)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-g.exited:
		case <-time.After(10 * time.Second):
			t.Error("engine did not stop within 10s")
		}
	})
	return g
}

func pickAddr98(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

// switchState98 sets the state of a switch whose incoming engine failed to
// listen: x and y listen, y is paused (closes its listeners), then resumed with
// listen(2) failing on every worker; x gets the gate and begins its pause.
func switchState98(t *testing.T, x, y *eng98) (fail *atomic.Bool) {
	t.Helper()
	if err := y.e.PauseAccept(); err != nil {
		t.Fatalf("y.PauseAccept: %v", err)
	}
	fail = &atomic.Bool{}
	fail.Store(true)
	f := func(int) error {
		if fail.Load() {
			return errors.New("injected: listen failed")
		}
		return nil
	}
	listenFault.Store(&f)
	t.Cleanup(func() { listenFault.Store(nil) })
	if err := y.e.ResumeAccept(); err != nil {
		t.Fatalf("y.ResumeAccept: %v", err)
	}
	if !eventually98(5*time.Second, func() bool { return y.e.Metrics().ErrorListenerRecreate >= uint64(len(workers662(y.e))) }) {
		t.Fatalf("the incoming engine's listen failures were not counted")
	}
	x.e.SetCloseGate(y.e.LacksListener)
	x.e.BeginPauseAccept()
	return fail
}

// TestCloseGateKeepsThePortServedUntilTheIncomingEngineListens: x keeps its
// listeners open past the end of its linger while y has none (the port answers
// at every probe), counts and logs the extension once, and closes at the next
// check after y listens again, still without a refused connection, leaving no
// listener or descriptor.
//
// It needs two io_uring workers per engine. A single worker has no listener
// group of its own to steer new connections within (capweight registers none
// for one loop), so a connection that arrives while x closes can be reset
// (celeris#1794), and no user runs that shape: Config.Workers below 2 is
// refused and a one-CPU host gets 2. The one-worker shape comes from the
// runner's 8 MiB RLIMIT_MEMLOCK, so the test skips there, naming it; CI runs
// it in its own step with memlock raised and skipping forbidden.
func TestCloseGateKeepsThePortServedUntilTheIncomingEngineListens(t *testing.T) {
	if maxW := MaxWorkersForMemlock(); maxW >= 0 && maxW < resource.MinWorkers {
		skipOrFail656(t, "RLIMIT_MEMLOCK funds %d io_uring worker per engine, the test needs %d "+
			"(raise it: `ulimit -l unlimited`, or run as root; celeris#1794)", maxW, resource.MinWorkers)
	}
	oldBase, oldMax, oldRe := listenRetryBase, listenRetryMax, holdRecheck
	listenRetryBase, listenRetryMax, holdRecheck = 80*time.Millisecond, 160*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { listenRetryBase, listenRetryMax, holdRecheck = oldBase, oldMax, oldRe })
	for _, c := range []struct {
		name         string
		disableDefer bool
	}{{"NoLinger", true}, {"Linger", false}} {
		t.Run(c.name, func(t *testing.T) {
			old := deferlinger.SetLinger(200 * time.Millisecond)
			t.Cleanup(func() { deferlinger.SetLinger(old) })
			fds0 := openFDs98(t)
			addr := pickAddr98(t)
			x := startOn98(t, addr, c.disableDefer)
			y := startOn98(t, addr, c.disableDefer)
			nx, ny := len(workers662(x.e)), len(workers662(y.e)) // each engine may be capped differently by RLIMIT_MEMLOCK
			t.Logf("workers: outgoing %d, incoming %d", nx, ny)
			if !getOK98(addr) {
				t.Fatal("premise: the port does not answer")
			}
			fail := switchState98(t, x, y)
			if !y.e.LacksListener() {
				t.Fatal("premise: the incoming engine reports a listener, or is paused")
			}

			// Well past the linger: x holds, the port answers at every probe.
			served, probes := 0, 0
			for end := time.Now().Add(900 * time.Millisecond); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
				probes++
				if getOK98(addr) {
					served++
				}
			}
			if served != probes {
				t.Errorf("the port answered %d of %d probes while the incoming engine had no listener", served, probes)
			}
			if got := x.e.ListenerCount(); got != nx {
				t.Errorf("outgoing ListenerCount = %d, want %d: it must keep its listeners open", got, nx)
			}
			if got := x.e.CloseGateExtensions(); got == 0 {
				t.Error("no extension was counted")
			}
			if got := x.warns.n.Load(); got != 1 {
				t.Errorf("held-listener log lines = %d, want 1 per period", got)
			}
			for _, l := range workers662(y.e) {
				if l.exited.Load() {
					t.Errorf("incoming worker %d ended", l.id)
				}
			}

			// The fault is lifted: y listens, x closes at its next check, and no
			// probe in between is refused.
			fail.Store(false)
			closed := false
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				if !getOK98(addr) {
					t.Fatal("a connection was not served while the listeners changed hands")
				}
				if y.e.ListenerCount() == ny && x.e.ListenerCount() == 0 {
					closed = true
					break
				}
			}
			if !closed {
				t.Fatalf("after the fault was lifted: incoming %d listeners, outgoing %d (want %d and 0)", y.e.ListenerCount(), x.e.ListenerCount(), ny)
			}
			if !getOK98(addr) {
				t.Error("the port does not answer once the incoming engine listens alone")
			}
			if n := listenersOn98(t, addr); n != ny {
				t.Errorf("LISTEN sockets on the port = %d, want %d (the incoming engine's)", n, ny)
			}
			x.stop(t)
			y.stop(t)
			if !eventually98(3*time.Second, func() bool { return openFDs98(t) <= fds0 }) {
				t.Errorf("descriptors %d after both engines ended, %d before", openFDs98(t), fds0)
			}
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				t.Errorf("the port is not free after both engines ended: %v", err)
			} else {
				_ = ln.Close()
			}
		})
	}
}

// TestCloseGateDoesNotHoldWhileTheIncomingEngineIsPaused: an incoming engine
// that is paused (a user's PauseAccept pauses both sub-engines) is not meant to
// accept, so it never lacks a listener and the outgoing engine closes at the end
// of its linger as it always did.
func TestCloseGateDoesNotHoldWhileTheIncomingEngineIsPaused(t *testing.T) {
	old := deferlinger.SetLinger(150 * time.Millisecond)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
	addr := pickAddr98(t)
	x := startOn98(t, addr, false)
	y := startOn98(t, addr, false)
	if err := y.e.PauseAccept(); err != nil {
		t.Fatalf("y.PauseAccept: %v", err)
	}
	if y.e.ListenerCount() != 0 || y.e.LacksListener() {
		t.Fatalf("premise: a paused engine has %d listeners and LacksListener %v, want 0 and false", y.e.ListenerCount(), y.e.LacksListener())
	}
	x.e.SetCloseGate(y.e.LacksListener)
	x.e.BeginPauseAccept()
	if !eventually98(3*time.Second, func() bool { return x.e.ListenerCount() == 0 }) {
		t.Fatalf("the outgoing engine still has %d listeners: a paused incoming engine must not hold them", x.e.ListenerCount())
	}
	if got := x.e.CloseGateExtensions(); got != 0 {
		t.Errorf("extensions = %d, want 0", got)
	}
	if n := listenersOn98(t, addr); n != 0 {
		t.Errorf("LISTEN sockets on the port = %d under a pause of both engines, want 0", n)
	}
}

// TestShutdownDuringAnExtendedLinger: a shutdown while the listeners are held
// open ends them at once (the gate is never asked once the context is
// cancelled), Listen returns promptly and nothing is left.
func TestShutdownDuringAnExtendedLinger(t *testing.T) {
	oldBase, oldMax, oldRe := listenRetryBase, listenRetryMax, holdRecheck
	listenRetryBase, listenRetryMax, holdRecheck = 80*time.Millisecond, 160*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { listenRetryBase, listenRetryMax, holdRecheck = oldBase, oldMax, oldRe })
	old := deferlinger.SetLinger(150 * time.Millisecond)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
	fds0 := openFDs98(t)
	addr := pickAddr98(t)
	x := startOn98(t, addr, false)
	y := startOn98(t, addr, false)
	_ = switchState98(t, x, y)
	if !eventually98(5*time.Second, func() bool { return x.e.CloseGateExtensions() > 0 }) {
		t.Fatal("premise: the outgoing engine never held its listeners")
	}
	t0 := time.Now()
	x.cancel()
	select {
	case <-x.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the outgoing engine did not stop within 5s of its shutdown")
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Errorf("Listen returned %v after the cancel", d)
	}
	if got := x.e.ListenerCount(); got != 0 {
		t.Errorf("outgoing listeners after its shutdown = %d", got)
	}
	y.stop(t)
	if !eventually98(3*time.Second, func() bool { return openFDs98(t) <= fds0 }) {
		t.Errorf("descriptors %d after both engines ended, %d before", openFDs98(t), fds0)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Errorf("the port is not free after both engines ended: %v", err)
	} else {
		_ = ln.Close()
	}
}

// TestListenerCountAndLacksListener: the count follows the workers' listeners,
// and LacksListener is true only for an engine that is not paused and has none.
func TestListenerCountAndLacksListener(t *testing.T) {
	oldBase, oldMax := listenRetryBase, listenRetryMax
	listenRetryBase, listenRetryMax = 80*time.Millisecond, 160*time.Millisecond
	t.Cleanup(func() { listenRetryBase, listenRetryMax = oldBase, oldMax })
	addr := pickAddr98(t)
	x := startOn98(t, addr, true)
	nw := len(workers662(x.e))
	if x.e.ListenerCount() != nw || x.e.LacksListener() {
		t.Fatalf("running: count %d, lacks %v, want %d and false", x.e.ListenerCount(), x.e.LacksListener(), nw)
	}
	if err := x.e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	if x.e.ListenerCount() != 0 || x.e.LacksListener() {
		t.Fatalf("paused: count %d, lacks %v, want 0 and false", x.e.ListenerCount(), x.e.LacksListener())
	}
	var fail atomic.Bool
	fail.Store(true)
	f := func(int) error {
		if fail.Load() {
			return errors.New("injected")
		}
		return nil
	}
	listenFault.Store(&f)
	t.Cleanup(func() { listenFault.Store(nil) })
	if err := x.e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	if !eventually98(3*time.Second, func() bool { return x.e.LacksListener() }) {
		t.Fatalf("resumed with every listen failing: count %d, lacks %v, want 0 and true", x.e.ListenerCount(), x.e.LacksListener())
	}
	fail.Store(false)
	if !eventually98(3*time.Second, func() bool { return x.e.ListenerCount() == nw && !x.e.LacksListener() }) {
		t.Fatalf("fault lifted: count %d, lacks %v, want %d and false", x.e.ListenerCount(), x.e.LacksListener(), nw)
	}
}

// listenersOn98 is the number of TCP LISTEN sockets on addr's port, from
// /proc/net/tcp and tcp6.
func listenersOn98(t *testing.T, addr string) int {
	t.Helper()
	_, ps, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(ps)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(":%04X", port)
	n := 0
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n")[1:] {
			fs := strings.Fields(line)
			if len(fs) > 3 && fs[3] == "0A" && strings.HasSuffix(fs[1], want) {
				n++
			}
		}
	}
	return n
}
