//go:build linux

package iouring

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// Item 98, the close gate: the engine an adaptive switch pauses keeps its
// listeners open at the end of its linger while the engine the switch made
// active is meant to accept and has no listener, so the port stays served.
// These tests use two real engines on one port, as a switch does: x is the
// outgoing one, y the incoming one.

type warnLines98 struct {
	n atomic.Int64
	// cancelGaveUp counts the Warn of a listener closed with its accept still
	// armed (noteListenCancelGaveUp): such a socket can stay in the group
	// after the close and take connections nobody accepts.
	cancelGaveUp atomic.Int64
}

func (h *warnLines98) Enabled(context.Context, slog.Level) bool { return true }
func (h *warnLines98) Handle(_ context.Context, r slog.Record) error {
	// Only the held-listener line: the engine's own start-up Warns (a worker
	// count capped by RLIMIT_MEMLOCK, a pin outcome) are not what is counted.
	if r.Level == slog.LevelWarn && strings.Contains(r.Message, "keeps its listeners open") {
		h.n.Add(1)
	}
	if r.Level == slog.LevelWarn && strings.Contains(r.Message, "did not end before the socket was closed") {
		h.cancelGaveUp.Add(1)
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
	t.Logf("CLOSEGATE98 ENTRY: %s", leaveBySwitch98(x.e))
	return fail
}

// leaveBySwitch98 pauses e as the adaptive engine pauses the engine a switch
// leaves: a hand-over (BeginHandOver, celeris#1794), and says so. An engine
// without one is paused by BeginPauseAccept: the paired proof of celeris#1794
// runs this file against main too.
func leaveBySwitch98(e *Engine) string {
	if h, ok := any(e).(interface{ BeginHandOver() }); ok {
		h.BeginHandOver()
		return "hand-over"
	}
	e.BeginPauseAccept()
	return "pause"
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
			counts := func() (int, int) { return x.e.ListenerCount(), y.e.ListenerCount() }
			served, probes := 0, 0
			holdT0 := time.Now()
			for end := time.Now().Add(900 * time.Millisecond); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
				probes++
				if p := probeOnce98(addr, holdT0, counts); p.kind == "OK" {
					served++
				} else {
					t.Logf("CLOSEGATE98 HOLDFAIL engine=io_uring case=%s %s", c.name, p)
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
			// probe in between is refused. Each probe records how it ended and both
			// listener counts, and a sampler records each change of the counts, all
			// timed from the lift, so a failure says what happened.
			fail.Store(false)
			t0 := time.Now()
			tr := traceListeners98(t0, counts)
			var seen []probe98
			closed := false
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				p := probeOnce98(addr, t0, counts)
				seen = append(seen, p)
				if p.kind != "OK" {
					trace := tr.end()
					gi, modelled := capweight.Info(addr)
					t.Logf("CLOSEGATE98 FAIL engine=io_uring case=%s workers=%d/%d %s", c.name, nx, ny, p)
					t.Logf("CLOSEGATE98 TRACE case=%s listeners (out=outgoing, in=incoming) from the lift: %s", c.name, trace)
					t.Logf("CLOSEGATE98 PROBES case=%s the last probes: %s", c.name, lastProbes98(seen, 6))
					t.Logf("CLOSEGATE98 STATE case=%s LISTEN sockets on the port now %d; capweight modelled=%v %+v; outgoing cancel give-ups %d; incoming listen failures %d",
						c.name, listenersOn98(t, addr), modelled, gi, x.warns.cancelGaveUp.Load(), y.e.Metrics().ErrorListenerRecreate)
					t.Fatalf("a connection was not served while the listeners changed hands: %s at the %s, %.1f ms after the fault was lifted (listeners outgoing %d incoming %d before the dial, %d and %d after): %s",
						p.kind, p.step, ms98(p.at), p.nx, p.ny, p.nx2, p.ny2, p.err)
				}
				if y.e.ListenerCount() == ny && x.e.ListenerCount() == 0 {
					closed = true
					break
				}
			}
			trace := tr.end()
			t.Logf("CLOSEGATE98 DONE engine=io_uring case=%s workers=%d/%d probes=%d closed=%v trace: %s", c.name, nx, ny, len(seen), closed, trace)
			if !closed {
				t.Fatalf("after the fault was lifted: incoming %d listeners, outgoing %d (want %d and 0)", y.e.ListenerCount(), x.e.ListenerCount(), ny)
			}
			if !getOK98(addr) {
				t.Error("the port does not answer once the incoming engine listens alone")
			}
			// ListenerCount drops when a worker's close begins (closed98); the
			// kernel's table is read once the workers say they closed, and then
			// without a retry: a socket left behind fails.
			if !eventually98(time.Second, func() bool { return closed98(x.e) }) {
				t.Error("the outgoing workers did not finish closing their listeners")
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
	if !eventually98(3*time.Second, func() bool { return x.e.ListenerCount() == 0 && closed98(x.e) }) {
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

// closed98 reports whether every worker of a paused engine has closed its
// listener: the engine's own signal (the one PauseAccept waits on), set after
// the close(2). ListenerCount is not that signal: a worker stops counting when
// its close begins, so that the close gate of the other engine never counts on
// a listener that is going away, and the socket listens until the accept has
// been cancelled, its queue served and the socket shut down.
func closed98(e *Engine) bool {
	for _, w := range workers662(e) {
		if !w.listenFDClosed.Load() && !w.exited.Load() {
			return false
		}
	}
	return true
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

// probe98 is how one probe of the close-gate test ended: getOK98's exchange
// (dial 1 s, one request, read 5 s), with the stage it ended at, the kind of
// ending, its times from the test's zero and both engines' listener counts
// before the dial and at the end.
//
// What a kind says, for a probe while the listeners change hands: RESET, the
// connection was queued (or half-open) on a listener that closed; REFUSED, no
// listener of the group was LISTENing; EOF, a connection was accepted and then
// closed without an answer; TIMEOUT, nothing accepted it (a socket left in the
// group after its close, or a stalled engine).
type probe98 struct {
	kind     string        // OK, REFUSED, RESET, EOF, TIMEOUT, STATUS-<code> or OTHER
	step     string        // dial, write or read: the stage it ended at
	err      string        // the error, "" for OK
	lport    int           // the client's local port, 0 when the dial failed
	at, took time.Duration // dial start from the zero, and how long the probe took
	nx, ny   int           // outgoing and incoming listener counts before the dial
	nx2, ny2 int           // and when the probe ended
}

func (p probe98) String() string {
	return fmt.Sprintf("kind=%s step=%s at=+%.1fms took=%.1fms lport=%d listeners_before out=%d in=%d listeners_after out=%d in=%d err=%q",
		p.kind, p.step, ms98(p.at), ms98(p.took), p.lport, p.nx, p.ny, p.nx2, p.ny2, p.err)
}

func ms98(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// probeOnce98 is getOK98 with the record of how it ended (probe98).
func probeOnce98(addr string, t0 time.Time, counts func() (int, int)) probe98 {
	p := probe98{at: time.Since(t0)}
	p.nx, p.ny = counts()
	start := time.Now()
	end := func(kind, step string, err error) probe98 {
		p.took = time.Since(start)
		p.nx2, p.ny2 = counts()
		p.kind, p.step = kind, step
		if err != nil {
			p.err = err.Error()
		}
		return p
	}
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return end(errKind98(err), "dial", err)
	}
	defer func() { _ = c.Close() }()
	if a, ok := c.LocalAddr().(*net.TCPAddr); ok {
		p.lport = a.Port
	}
	if _, err := c.Write([]byte(queuedReq662)); err != nil {
		return end(errKind98(err), "write", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return end(errKind98(err), "read", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return end("STATUS-"+strconv.Itoa(resp.StatusCode), "read", nil)
	}
	return end("OK", "read", nil)
}

// errKind98 names the ending of a failed dial, write or read.
func errKind98(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "REFUSED"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "RESET"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "EOF"
	case errors.Is(err, os.ErrDeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "TIMEOUT"
	}
	return "OTHER"
}

// listenerTrace98 samples both engines' listener counts about every half
// millisecond and keeps each change with its time from t0.
type listenerTrace98 struct {
	mu    sync.Mutex
	lines []string
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
}

func traceListeners98(t0 time.Time, counts func() (int, int)) *listenerTrace98 {
	tr := &listenerTrace98{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(tr.done)
		px, py := -1, -1
		for {
			x, y := counts()
			if x != px || y != py {
				tr.mu.Lock()
				tr.lines = append(tr.lines, fmt.Sprintf("+%.1fms out=%d in=%d", ms98(time.Since(t0)), x, y))
				tr.mu.Unlock()
				px, py = x, y
			}
			select {
			case <-tr.stop:
				return
			default:
			}
			time.Sleep(500 * time.Microsecond)
		}
	}()
	return tr
}

// end stops the sampler and returns the changes it saw. Idempotent.
func (tr *listenerTrace98) end() string {
	tr.once.Do(func() { close(tr.stop) })
	<-tr.done
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return strings.Join(tr.lines, ", ")
}

// lastProbes98 formats the last n probes, oldest first.
func lastProbes98(ps []probe98, n int) string {
	if len(ps) > n {
		ps = ps[len(ps)-n:]
	}
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = "[" + p.String() + "]"
	}
	return strings.Join(out, " ")
}
