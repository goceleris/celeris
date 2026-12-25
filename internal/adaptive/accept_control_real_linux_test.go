//go:build linux

package adaptive

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/epoll"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// httpGet is one request on a fresh connection. It returns an error when the
// dial, the write or the read fails or times out.
func httpGet(addr string, within time.Duration) error {
	c, err := net.DialTimeout("tcp", addr, within)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	return roundTrip(c, bufio.NewReader(c), within)
}

// roundTrip sends one request on c and reads the response.
func roundTrip(c net.Conn, br *bufio.Reader, within time.Duration) error {
	_ = c.SetDeadline(time.Now().Add(within))
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		return err
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// notAccepting fails the test unless a new connection to addr is refused or
// gets no answer: what a paused engine owes a new client.
func notAccepting(t *testing.T, addr, when string) {
	t.Helper()
	if err := httpGet(addr, 400*time.Millisecond); err == nil {
		t.Fatalf("%s: a new connection was served while accepting is paused", when)
	}
}

// accepting waits for a new connection to be served: a resume re-creates the
// listen sockets on the loops' own threads, after the call returns.
func accepting(t *testing.T, addr, when string) {
	t.Helper()
	var err error
	for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(25 * time.Millisecond) {
		if err = httpGet(addr, time.Second); err == nil {
			return
		}
	}
	t.Fatalf("%s: no connection was served after the resume: %v", when, err)
}

// keepAlive is an open HTTP/1.1 connection.
type keepAlive struct {
	c  net.Conn
	br *bufio.Reader
}

func dialKeepAlive(t *testing.T, addr string) *keepAlive {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	k := &keepAlive{c: c, br: bufio.NewReader(c)}
	if err := k.do(); err != nil {
		t.Fatalf("first request: %v", err)
	}
	return k
}

func (k *keepAlive) do() error { return roundTrip(k.c, k.br, 2*time.Second) }

// listenerCount is how many TCP LISTEN sockets are on port.
func listenerCount(t *testing.T, addr string) int {
	t.Helper()
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(p)
	set, err := listenInodes(port)
	if err != nil {
		skipOrFailUpswitch662(t, "cannot list listening sockets here: %v", err)
	}
	return len(set)
}

// settledListeners waits for the number of listeners on addr to be want, and
// checks that it stays there: a standby that a resume had wrongly resumed
// would add its own, a moment later.
func settledListeners(t *testing.T, addr string, want int, when string) {
	t.Helper()
	var n int
	for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(10 * time.Millisecond) {
		if n = listenerCount(t, addr); n == want {
			break
		}
	}
	if n != want {
		t.Fatalf("%s: %d listeners on the port, want %d", when, n, want)
	}
	time.Sleep(300 * time.Millisecond)
	if n = listenerCount(t, addr); n != want {
		t.Fatalf("%s: %d listeners on the port a moment later, want %d", when, n, want)
	}
}

// epollPair is an adaptive engine over two real epoll sub-engines, which need
// no io_uring: primary is active and listening, the standby is built, has
// listened and is paused, as it is after a switch. The sub-engines have two
// workers each and no TCP_DEFER_ACCEPT linger, so a pause is immediate.
type epollPair struct {
	e                *Engine
	primary, standby *epoll.Engine
	addr             string
	listeners        int // LISTEN sockets of the active engine alone
}

func newEpollPair(t *testing.T, h stream.Handler) *epollPair {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfg := resource.Config{
		Addr:               addr,
		Protocol:           engine.HTTP1,
		DisableDeferAccept: true,
		Resources:          resource.Resources{Workers: 2},
		// Two engines on one address is the point of the pair, as for the
		// adaptive engine's own sub-engines (celeris#1589).
		ReusePort: true,
	}.WithDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	start := func() *epoll.Engine {
		eng, err := epoll.New(cfg, h)
		if err != nil {
			cancel()
			t.Fatalf("epoll.New: %v", err)
		}
		wg.Go(func() { _ = eng.Listen(ctx) })
		for dl := time.Now().Add(10 * time.Second); eng.Addr() == nil; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(dl) {
				cancel()
				t.Fatal("epoll engine did not bind")
			}
		}
		return eng
	}
	p := &epollPair{addr: addr}
	p.primary, p.standby = start(), start()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	if err := p.standby.PauseAccept(); err != nil {
		t.Fatalf("standby PauseAccept: %v", err)
	}
	p.e = newFromEngines(p.primary, p.standby, newSyntheticSampler(), cfg)
	p.e.ctrl.cooldown = 0
	p.listeners = listenerCount(t, addr)
	if p.listeners == 0 {
		t.Fatal("no listeners on the port")
	}
	return p
}

func (p *epollPair) activeIs(t *testing.T, want *epoll.Engine, when string) {
	t.Helper()
	if got := p.e.ActiveEngine(); got != engine.Engine(want) {
		t.Fatalf("%s: wrong engine is active", when)
	}
}

// A pause on a real pair of engines stops new connections and keeps served
// the one that is open; it survives a switch in each direction; a resume
// serves again and leaves the standby paused.
func TestAcceptControlReal_PauseAcrossSwitchBothDirections(t *testing.T) {
	p := newEpollPair(t, respHandler{})
	e, addr := p.e, p.addr
	ka := dialKeepAlive(t, addr)
	accepting(t, addr, "before the first pause")

	for _, dir := range []struct {
		name         string
		from, to     *epoll.Engine
		wantListener int
	}{
		{"primary to standby", p.primary, p.standby, p.listeners},
		{"standby to primary", p.standby, p.primary, p.listeners},
	} {
		when := dir.name
		p.activeIs(t, dir.from, when+": before")
		if err := e.PauseAccept(); err != nil {
			t.Fatalf("%s: PauseAccept: %v", when, err)
		}
		notAccepting(t, addr, when+": after the pause")
		if err := ka.do(); err != nil {
			t.Fatalf("%s: an open connection was not served during the pause: %v", when, err)
		}

		e.ForceSwitch()
		p.activeIs(t, dir.to, when+": after the switch")
		notAccepting(t, addr, when+": after the switch")
		if err := ka.do(); err != nil {
			t.Fatalf("%s: an open connection was not served across the switch: %v", when, err)
		}
		if n := listenerCount(t, addr); n != 0 {
			t.Fatalf("%s: %d listeners on the port under a pause that a switch crossed", when, n)
		}

		if err := e.ResumeAccept(); err != nil {
			t.Fatalf("%s: ResumeAccept: %v", when, err)
		}
		accepting(t, addr, when)
		settledListeners(t, addr, dir.wantListener, when+": after the resume")
		if err := ka.do(); err != nil {
			t.Fatalf("%s: an open connection was not served after the resume: %v", when, err)
		}
	}
}

func TestAcceptControlReal_PauseTwiceResumeWithoutPause(t *testing.T) {
	p := newEpollPair(t, respHandler{})
	e, addr := p.e, p.addr

	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept without a pause: %v", err)
	}
	settledListeners(t, addr, p.listeners, "a resume without a pause")
	accepting(t, addr, "a resume without a pause")

	for i := range 2 {
		if err := e.PauseAccept(); err != nil {
			t.Fatalf("PauseAccept #%d: %v", i+1, err)
		}
	}
	notAccepting(t, addr, "after two pauses")
	if err := e.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	accepting(t, addr, "after two pauses and a resume")
	settledListeners(t, addr, p.listeners, "after two pauses and a resume")
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("a second ResumeAccept: %v", err)
	}
	settledListeners(t, addr, p.listeners, "after a second resume")
}

// Pause and Resume from several goroutines, with switches running, on real
// sub-engines under -race: nothing deadlocks or double-closes, and a resume at
// the end serves again.
func TestAcceptControlReal_ConcurrentPauseResumeAndSwitch(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: runs for several seconds") // the mock-engine twin runs in -short
	}
	p := newEpollPair(t, respHandler{})
	e, addr := p.e, p.addr

	var wg sync.WaitGroup
	stop := make(chan struct{})
	worker := func(f func()) {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					f()
				}
			}
		})
	}
	for range 2 {
		worker(func() { _ = e.PauseAccept() })
		worker(func() { _ = e.ResumeAccept(); time.Sleep(time.Millisecond) })
	}
	worker(func() { e.ForceSwitch(); time.Sleep(5 * time.Millisecond) })

	done := make(chan struct{})
	go func() {
		time.Sleep(1500 * time.Millisecond)
		close(stop)
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("deadlock: Pause, Resume and ForceSwitch did not finish")
	}

	if err := e.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	accepting(t, addr, "after the storm")
	settledListeners(t, addr, p.listeners, "after the storm")
}

// The default linger is kept: with TCP_DEFER_ACCEPT on, a pause on the
// adaptive engine takes about the sub-engines' linger, and two sub-engines do
// not double it.
func TestAcceptControlReal_PauseKeepsTheLinger(t *testing.T) {
	if testing.Short() {
		t.Skip("takes the 1.5 s linger")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	linger := deferlinger.Linger()
	if linger <= 0 {
		t.Fatal("the default linger is off: this test needs the 1.5 s pause")
	}
	e, err := New(resource.Config{Addr: addr, Protocol: engine.HTTP1, Resources: resource.Resources{Workers: 2}}, respHandler{}, nil)
	if err != nil {
		skipOrFailUpswitch662(t, "adaptive.New unsupported here: %v", err)
	}
	got, stop := listenAndAwaitBind890(t, e)
	defer stop()
	accepting(t, got, "before the pause")

	t0 := time.Now()
	if err := e.PauseAccept(); err != nil {
		t.Fatal(err)
	}
	took := time.Since(t0)
	if took < linger*8/10 {
		t.Errorf("PauseAccept took %v, want about the %v linger", took, linger)
	}
	if took > linger+3*time.Second {
		t.Errorf("PauseAccept took %v, far over the %v linger", took, linger)
	}
	notAccepting(t, got, "after the pause")
	if err := e.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	accepting(t, got, "after the resume")
}

// The default engine, built by New, the way Server builds it. It starts on
// epoll; the io_uring standby is built by the first switch, and a switch that
// would build it while accepting is paused is refused. Both directions of a
// switch under a pause then run on the built standby. Skips where io_uring is
// not available (a container without it).
func TestAcceptControlReal_DefaultEngineSwitchesUnderAPause(t *testing.T) {
	e, addr, stop := newBoundAdaptiveH(t, respHandler{}, false)
	defer stop()
	// Only the test switches. On io_uring a pause cancels each worker's accept,
	// which the engine counts as an error (error_accept_cancelled); on a server
	// this quiet, a controller tick that falls between the pause and ForceSwitch
	// reads that as an error rate, reverts to epoll, and ForceSwitch then goes
	// back to io_uring (celeris#1817). Frozen, the controller does not switch;
	// ForceSwitch still does.
	e.FreezeSwitching()
	ka := dialKeepAlive(t, addr)

	// Paused with no standby built: the switch that needs one is refused.
	if err := e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	notAccepting(t, addr, "paused on the start engine")
	if err := ka.do(); err != nil {
		t.Fatalf("an open connection was not served during the pause: %v", err)
	}
	start := e.ActiveEngine().Type()
	e.ForceSwitch()
	if got := e.ActiveEngine().Type(); got != start {
		t.Fatalf("a switch that needs a new standby went ahead under a pause: %v -> %v", start, got)
	}
	e.slotsMu.Lock()
	built := e.primary != nil && e.secondary != nil
	e.slotsMu.Unlock()
	if built {
		t.Fatal("a standby was built under a pause")
	}
	notAccepting(t, addr, "after the refused switch")
	if err := e.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	accepting(t, addr, "after the first resume")

	// Build the standby with an ordinary switch, and go back: both exist.
	forceSwitchTo(t, e, otherEngine(start))
	e.ForceSwitch()
	if got := e.ActiveEngine().Type(); got != start {
		t.Fatalf("switch back left %v active, want %v", got, start)
	}
	time.Sleep(100 * time.Millisecond)
	accepting(t, addr, "after the switch back")

	// A pause across a switch, each direction, with a connection that was open
	// before the pause.
	for range 2 {
		from := e.ActiveEngine().Type()
		when := fmt.Sprintf("%v to %v", from, otherEngine(from))
		open := dialKeepAlive(t, addr)
		if err := e.PauseAccept(); err != nil {
			t.Fatalf("%s: PauseAccept: %v", when, err)
		}
		notAccepting(t, addr, when+": paused")
		e.ForceSwitch()
		if got := e.ActiveEngine().Type(); got != otherEngine(from) {
			t.Fatalf("%s: a switch under a pause left %v active", when, got)
		}
		notAccepting(t, addr, when+": after the switch")
		if err := open.do(); err != nil {
			t.Fatalf("%s: an open connection was not served across the switch: %v", when, err)
		}
		if err := e.ResumeAccept(); err != nil {
			t.Fatalf("%s: ResumeAccept: %v", when, err)
		}
		accepting(t, addr, when+": resumed")
	}
}
