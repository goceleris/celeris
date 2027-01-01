//go:build linux

package adaptive_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/adaptive"
	"github.com/goceleris/celeris/internal/probe"
	"github.com/goceleris/celeris/middleware/sse"
	"github.com/goceleris/celeris/middleware/websocket"
)

// Item 98, merge conditions 1 and 6: the switch back to epoll with the
// long-lived classes live, and many switch cycles.
//
// Every test here needs a real io_uring (the VM of Docker Desktop has none:
// these skip there, through the package's one gate, so a skip fails the CI job
// that sets CELERIS_REQUIRE_UPSWITCH=1). They run on the cluster or in CI.
//
// The classes: an HTTP/1 keep-alive connection, an h2c connection
// (prior knowledge), a WebSocket connection, an SSE stream, and a driver FD
// (a socketpair registered through WorkerLoop(n).RegisterConn). Each is held
// open by a pump that exchanges one message every 50 to 100 ms and counts what
// it saw; a test reads the counters to say "served before, during and after".
// The first four never block a switch and are never moved by one; the driver
// FD freezes the controller in both directions, which a test shows by a refused
// switch with the FD served before, during and after the refusal.
//
// The rig opens a long-lived connection AFTER the up switch, so that it sits on
// io_uring, then switches back, holds longer than the 1.5 s linger and
// exercises it (R1 section 6): no test before these put a long-lived
// connection on io_uring and switched back.

const (
	// hold98 is longer than the 1.5 s linger of the outgoing engine's listeners
	// (deferlinger.DefaultLinger) and the 1 s wake of a paused io_uring worker.
	hold98 = 2500 * time.Millisecond
	// rigWorkers98 keeps the load of the classes (a handful of connections)
	// well under the switch back's 12 connections per loop.
	rigWorkers98 = 2
)

// ---------------------------------------------------------------------------
// the rig

type rig98 struct {
	t    *testing.T
	s    *celeris.Server
	ae   *adaptive.Engine
	addr string
}

// requireIOUring98 skips (fails under CELERIS_REQUIRE_UPSWITCH=1) where no
// io_uring can be used.
func requireIOUring98(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("item 98 switch back integration test")
	}
	if !probe.Probe().IOUringTier.Available() {
		adaptive.SkipOrFailUpswitch662(t, "io_uring unavailable (tier none): the switch back needs both sub-engines")
	}
}

// startRig98 starts a celeris server on the Adaptive engine with routes for
// every class, and freezes the controller: a test releases it only to let the
// controller itself switch back (controllerSwitchBack98).
func startRig98(t *testing.T) *rig98 {
	t.Helper()
	requireIOUring98(t)
	s := celeris.New(celeris.Config{
		Engine:          celeris.Adaptive,
		Workers:         rigWorkers98,
		ShutdownTimeout: 3 * time.Second,
		Addr:            "127.0.0.1:0",
	})
	s.GET("/ka", func(c *celeris.Context) error { return c.String(200, "ok") })
	s.GET("/ws", websocket.New(websocket.Config{Handler: func(c *websocket.Conn) {
		for {
			mt, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			if err := c.WriteMessage(mt, msg); err != nil {
				return
			}
		}
	}}))
	s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for i := 1; ; i++ {
			select {
			case <-c.Context().Done():
				return
			case <-tick.C:
			}
			if err := c.Send(sse.Event{ID: strconv.Itoa(i), Data: "x"}); err != nil {
				return
			}
		}
	}}))

	// Two routes for idle_window_real_98_linux_test.go: an SSE stream that sends
	// 4 KiB events while eventsBig98 is set and one byte otherwise (egress only),
	// and a WebSocket that reads and discards (ingress only), answering "ping".
	s.GET("/events-big", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		big := strings.Repeat("y", 4096)
		for i := 1; ; i++ {
			select {
			case <-c.Context().Done():
				return
			case <-tick.C:
			}
			data := "x"
			if eventsBig98.Load() {
				data = big
			}
			if err := c.Send(sse.Event{ID: strconv.Itoa(i), Data: data}); err != nil {
				return
			}
		}
	}}))
	s.GET("/wsink", websocket.New(websocket.Config{Handler: func(c *websocket.Conn) {
		for {
			mt, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			if string(msg) == "ping" {
				if err := c.WriteMessage(mt, []byte("pong")); err != nil {
					return
				}
			}
		}
	}}))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithContext(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Error("the server did not stop within 30 s")
			}
		})
	}
	t.Cleanup(stop)

	var addr net.Addr
	for range 1500 {
		select {
		case err := <-done:
			t.Fatalf("the adaptive server did not start: %v", err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), time.Second); err == nil {
				_ = c.Close()
				addr = a
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if addr == nil {
		t.Fatal("the adaptive server never answered")
	}
	ae, ok := s.EventLoopProvider().(*adaptive.Engine)
	if !ok {
		t.Fatalf("the engine is %T, want *adaptive.Engine", s.EventLoopProvider())
	}
	if got := ae.ActiveEngine().Type().String(); got != "epoll" {
		t.Fatalf("the adaptive engine started on %s; these tests start on epoll (CELERIS_ADAPTIVE_START=%q)", got, os.Getenv("CELERIS_ADAPTIVE_START"))
	}
	ae.FreezeSwitching() // only the test (ForceSwitch, or controllerSwitchBack98) switches
	return &rig98{t: t, s: s, ae: ae, addr: addr.String()}
}

func (r *rig98) active() string { return r.ae.ActiveEngine().Type().String() }

// up switches to io_uring (a forced switch, which ignores the freeze) and
// waits out the outgoing epoll's linger. It skips, or fails under
// CELERIS_REQUIRE_UPSWITCH=1, where the io_uring standby cannot come up.
func (r *rig98) up() {
	r.t.Helper()
	r.ae.ForceSwitch()
	if got := r.active(); got != "io_uring" {
		adaptive.SkipOrFailUpswitch662(r.t, "the io_uring standby did not come up here: the forced switch left %s active", got)
	}
	time.Sleep(hold98)
}

// forceBack is a forced switch to epoll that must land.
func (r *rig98) forceBack() {
	r.t.Helper()
	r.ae.ForceSwitch()
	if got := r.active(); got != "epoll" {
		r.t.Fatalf("the forced switch back left %s active", got)
	}
	time.Sleep(hold98)
}

// forceUp is a forced switch to io_uring that must land (the standby exists).
func (r *rig98) forceUp() {
	r.t.Helper()
	r.ae.ForceSwitch()
	if got := r.active(); got != "io_uring" {
		r.t.Fatalf("the forced switch up left %s active", got)
	}
	time.Sleep(hold98)
}

// controllerSwitchBack98 lets the CONTROLLER switch back: it clears the
// cooldown and the lock, thaws the controller, and waits for its decision (two
// one-second ticks under the 12 per loop threshold), then freezes it again. It
// fails unless the switch count went up by exactly one without a ForceSwitch.
func controllerSwitchBack98(t *testing.T, r *rig98, within time.Duration) time.Duration {
	t.Helper()
	idleTrivial98(r)
	before := r.ae.Metrics().AdaptiveSwitches
	rejected := r.ae.SwitchRejectedCount()
	r.ae.TuneControllerForTest(0)
	start := time.Now()
	r.ae.UnfreezeSwitching()
	deadline := start.Add(within)
	for r.active() != "epoll" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	took := time.Since(start)
	r.ae.FreezeSwitching()
	if r.active() != "epoll" {
		t.Fatalf("the controller did not switch back within %v: active %s, active conns %d on %d loops, switches %d (was %d), rejected %d (was %d)",
			within, r.active(), r.ae.ActiveEngine().Metrics().ActiveConnections, r.ae.ActiveEngine().Metrics().Workers,
			r.ae.Metrics().AdaptiveSwitches, before, r.ae.SwitchRejectedCount(), rejected)
	}
	if got := r.ae.Metrics().AdaptiveSwitches; got != before+1 {
		t.Fatalf("switches %d after the controller's switch back, want %d", got, before+1)
	}
	time.Sleep(hold98) // the outgoing io_uring's linger and more
	return took
}

// idleTrivial98 makes the idle window of the switch back trivially met: a 1 s
// window and floors no pump of these tests reaches. The tests of this file
// judge what a switch back does to a live connection (served before, during and
// after), not when the controller fires it, and their pumps send a request every
// 50 ms, which is above the production floor of one request a second: with the
// production window they would wait for an idle that their own pumps prevent.
// The rule itself is judged by idle_window_real_98_linux_test.go.
func idleTrivial98(r *rig98) {
	r.ae.SetIdleForTest(time.Second, 1e9, 1e12)
}

// ---------------------------------------------------------------------------
// the classes

type class98 interface {
	name() string
	open(r *rig98) error
	// step is one exchange; any error is a connection that was not served.
	step() error
	close()
	// counted: the connection is in the engines' connection counts (a driver
	// FD is not).
	counted() bool
}

// h1Class98 is an HTTP/1 keep-alive connection.
type h1Class98 struct {
	c  net.Conn
	br *bufio.Reader
}

func (*h1Class98) name() string  { return "h1" }
func (*h1Class98) counted() bool { return true }
func (h *h1Class98) open(r *rig98) error {
	c, err := net.DialTimeout("tcp", r.addr, 3*time.Second)
	if err != nil {
		return err
	}
	h.c, h.br = c, bufio.NewReader(c)
	return h.step()
}
func (h *h1Class98) step() error {
	_ = h.c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(h.c, "GET /ka HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	resp, err := http.ReadResponse(h.br, nil)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || resp.Close {
		return fmt.Errorf("status %d close=%v", resp.StatusCode, resp.Close)
	}
	return nil
}
func (h *h1Class98) close() {
	if h.c != nil {
		_ = h.c.Close()
	}
}

// h2cClass98 is one h2c connection (prior knowledge): a Transport of its own,
// so it owns exactly one TCP connection.
type h2cClass98 struct {
	tr    *http.Transport
	addr  string
	dials atomic.Int32
}

func (*h2cClass98) name() string  { return "h2c" }
func (*h2cClass98) counted() bool { return true }
func (h *h2cClass98) open(r *rig98) error {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	// The Transport re-dials a connection that died, which would hide it: the
	// dials are counted and a second one is an error.
	h.tr = &http.Transport{Protocols: p, DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
		h.dials.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, network, a)
	}}
	h.addr = r.addr
	return h.step()
}
func (h *h2cClass98) step() error {
	req, err := http.NewRequest("GET", "http://"+h.addr+"/ka", nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := h.tr.RoundTrip(req.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("roundtrip: %w", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || resp.ProtoMajor != 2 {
		return fmt.Errorf("status %d proto %d, want 200 over HTTP/2", resp.StatusCode, resp.ProtoMajor)
	}
	if n := h.dials.Load(); n != 1 {
		return fmt.Errorf("the h2c connection was re-dialled (%d dials): the first one did not survive", n)
	}
	return nil
}
func (h *h2cClass98) close() {
	if h.tr != nil {
		h.tr.CloseIdleConnections()
	}
}

// wsClass98 is a WebSocket connection to an echo handler, driven with raw
// frames (a minimal client: masked text frames under 126 bytes).
type wsClass98 struct {
	c  net.Conn
	br *bufio.Reader
	n  int
}

func (*wsClass98) name() string  { return "websocket" }
func (*wsClass98) counted() bool { return true }
func (w *wsClass98) open(r *rig98) error {
	c, err := net.DialTimeout("tcp", r.addr, 3*time.Second)
	if err != nil {
		return err
	}
	w.c, w.br = c, bufio.NewReader(c)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	key := base64.StdEncoding.EncodeToString([]byte("item98-ws-key-16"))
	if _, err := io.WriteString(c, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: "+key+"\r\nSec-WebSocket-Version: 13\r\n\r\n"); err != nil {
		return err
	}
	resp, err := http.ReadResponse(w.br, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != 101 {
		return fmt.Errorf("upgrade status %d, want 101", resp.StatusCode)
	}
	return w.step()
}
func (w *wsClass98) step() error {
	w.n++
	msg := "m" + strconv.Itoa(w.n)
	_ = w.c.SetDeadline(time.Now().Add(5 * time.Second))
	mask := [4]byte{1, 2, 3, 4}
	frame := []byte{0x81, 0x80 | byte(len(msg)), mask[0], mask[1], mask[2], mask[3]}
	for i := range len(msg) {
		frame = append(frame, msg[i]^mask[i%4])
	}
	if _, err := w.c.Write(frame); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	var h [2]byte
	if _, err := io.ReadFull(w.br, h[:]); err != nil {
		return fmt.Errorf("read header: %w", err)
	}
	n := int(h[1] & 0x7f)
	if h[0]&0x0f != 1 || h[1]&0x80 != 0 || n >= 126 {
		return fmt.Errorf("unexpected frame header %x", h)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(w.br, buf); err != nil {
		return fmt.Errorf("read payload: %w", err)
	}
	if string(buf) != msg {
		return fmt.Errorf("echo %q, want %q", buf, msg)
	}
	return nil
}
func (w *wsClass98) close() {
	if w.c != nil {
		_ = w.c.Close()
	}
}

// sseClass98 is an SSE stream; each step reads the next event, whose id must
// follow the last one with no gap (an event lost across a switch shows up as
// one).
type sseClass98 struct {
	c    net.Conn
	br   *bufio.Reader
	last int
}

func (*sseClass98) name() string  { return "sse" }
func (*sseClass98) counted() bool { return true }
func (s *sseClass98) open(r *rig98) error {
	c, err := net.DialTimeout("tcp", r.addr, 3*time.Second)
	if err != nil {
		return err
	}
	s.c = c
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "GET /events HTTP/1.1\r\nHost: x\r\nAccept: text/event-stream\r\n\r\n"); err != nil {
		return err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	s.br = bufio.NewReader(resp.Body)
	return s.step()
}
func (s *sseClass98) step() error {
	_ = s.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		line, err := s.br.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		if !strings.HasPrefix(line, "id: ") {
			continue
		}
		id, err := strconv.Atoi(strings.TrimSpace(line[4:]))
		if err != nil {
			return fmt.Errorf("bad id line %q", line)
		}
		if id != s.last+1 {
			return fmt.Errorf("event %d after %d: an event was lost or repeated", id, s.last)
		}
		s.last = id
		return nil
	}
}
func (s *sseClass98) close() {
	if s.c != nil {
		_ = s.c.Close()
	}
}

// driverClass98 is a driver FD: one end of a socketpair registered on worker 0
// of the ACTIVE engine through the adaptive provider (which freezes the
// controller for as long as it is registered). A step writes from the peer
// and reads what the engine delivers, then writes through the engine and reads
// it at the peer.
type driverClass98 struct {
	ae    *adaptive.Engine
	local int
	peer  *os.File
	wl    interface {
		Write(fd int, data []byte) error
		UnregisterConn(fd int) error
	}
	recv   chan []byte
	closed chan struct{}
	n      int
}

func (*driverClass98) name() string  { return "driver" }
func (*driverClass98) counted() bool { return false }
func (d *driverClass98) open(r *rig98) error {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	for _, fd := range pair {
		if err := unix.SetNonblock(fd, true); err != nil {
			_ = unix.Close(pair[0])
			_ = unix.Close(pair[1])
			return err
		}
	}
	d.ae, d.local = r.ae, pair[0]
	d.peer = os.NewFile(uintptr(pair[1]), "driver-peer")
	d.recv = make(chan []byte, 64)
	d.closed = make(chan struct{})
	wl := r.ae.WorkerLoop(0)
	d.wl = wl
	if err := wl.RegisterConn(d.local,
		func(b []byte) { d.recv <- append([]byte(nil), b...) },
		func(error) { close(d.closed) }); err != nil {
		_ = unix.Close(d.local)
		_ = d.peer.Close()
		return err
	}
	return d.step()
}
func (d *driverClass98) step() error {
	d.n++
	out := []byte("ping" + strconv.Itoa(d.n))
	_ = d.peer.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := d.peer.Write(out); err != nil {
		return fmt.Errorf("peer write: %w", err)
	}
	var got []byte
	for len(got) < len(out) {
		select {
		case b := <-d.recv:
			got = append(got, b...)
		case <-time.After(5 * time.Second):
			return fmt.Errorf("onRecv delivered %q of %q in 5 s", got, out)
		}
	}
	if string(got) != string(out) {
		return fmt.Errorf("onRecv delivered %q, want %q", got, out)
	}
	back := []byte("pong" + strconv.Itoa(d.n))
	if err := d.wl.Write(d.local, back); err != nil {
		return fmt.Errorf("WorkerLoop.Write: %w", err)
	}
	buf := make([]byte, len(back))
	if _, err := io.ReadFull(d.peer, buf); err != nil {
		return fmt.Errorf("peer read: %w", err)
	}
	if string(buf) != string(back) {
		return fmt.Errorf("peer read %q, want %q", buf, back)
	}
	return nil
}

// close unregisters the FD, waits for onClose, and closes both ends.
func (d *driverClass98) close() {
	if d.wl == nil {
		return
	}
	_ = d.wl.UnregisterConn(d.local)
	select {
	case <-d.closed:
	case <-time.After(5 * time.Second):
	}
	_ = unix.Close(d.local)
	_ = d.peer.Close()
	d.wl = nil
}

// ---------------------------------------------------------------------------
// the pump: one goroutine per connection, one step every 50 ms

type pump98 struct {
	c     class98
	ok    atomic.Int64
	errs  atomic.Int64
	first atomic.Value // string, the first error
	stop  chan struct{}
	done  chan struct{}
}

func startPump98(c class98) *pump98 {
	p := &pump98{c: c, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		for {
			select {
			case <-p.stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			if err := c.step(); err != nil {
				if p.errs.Add(1) == 1 {
					p.first.Store(err.Error())
				}
				return // the connection is dead; the counter says so
			}
			p.ok.Add(1)
		}
	}()
	return p
}

func (p *pump98) halt() {
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
	<-p.done
}

func (p *pump98) firstErr() string {
	s, _ := p.first.Load().(string)
	return s
}

// openAll98 opens every class on r and starts its pump. A class that fails to
// open fails the test.
func openAll98(t *testing.T, r *rig98, cs ...class98) []*pump98 {
	t.Helper()
	var ps []*pump98
	for _, c := range cs {
		if err := c.open(r); err != nil {
			for _, p := range ps {
				p.halt()
				p.c.close()
			}
			c.close()
			t.Fatalf("open %s: %v", c.name(), err)
		}
		ps = append(ps, startPump98(c))
	}
	return ps
}

func closeAll98(ps []*pump98) {
	for _, p := range ps {
		p.halt()
	}
	for _, p := range ps {
		p.c.close()
	}
}

// served98 fails the test unless every pump made progress (at least 3 exchanges)
// since the last call for the same phase, and none has failed. phase names
// where in the run the claim is made.
func served98(t *testing.T, ps []*pump98, phase string) {
	t.Helper()
	start := make([]int64, len(ps))
	for i, p := range ps {
		start[i] = p.ok.Load()
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		all := true
		for i, p := range ps {
			if p.errs.Load() != 0 {
				t.Fatalf("%s: the %s connection failed: %s (after %d exchanges)", phase, p.c.name(), p.firstErr(), p.ok.Load())
			}
			if p.ok.Load()-start[i] < 3 {
				all = false
			}
		}
		if all {
			return
		}
		if time.Now().After(deadline) {
			for i, p := range ps {
				if p.ok.Load()-start[i] < 3 {
					t.Fatalf("%s: the %s connection made %d exchanges in 15 s: it is not being served", phase, p.c.name(), p.ok.Load()-start[i])
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// noErrors98 fails the test if any pump saw an error.
func noErrors98(t *testing.T, ps []*pump98, phase string) {
	t.Helper()
	for _, p := range ps {
		if n := p.errs.Load(); n != 0 {
			t.Errorf("%s: the %s connection failed %d time(s), first: %s", phase, p.c.name(), n, p.firstErr())
		}
	}
}

// ---------------------------------------------------------------------------
// one test per class: opened after the up switch, switched back by the controller

func runClass98(t *testing.T, mk func() class98) {
	r := startRig98(t)
	r.up()
	c := mk()
	ps := openAll98(t, r, c)
	defer closeAll98(ps)
	served98(t, ps, "on io_uring, before the switch back")
	if c.counted() {
		if n := r.ae.ActiveEngine().Metrics().ActiveConnections; n < 1 {
			t.Fatalf("the %s connection is on io_uring but the active engine counts %d connections", c.name(), n)
		}
	}

	took := controllerSwitchBack98(t, r, 20*time.Second)
	t.Logf("%s: the controller switched back after %v with the connection live", c.name(), took.Round(10*time.Millisecond))
	served98(t, ps, "just after the switch back (the io_uring is lingering or paused)")

	// Longer than the linger, and more than one idle cycle of the paused worker.
	time.Sleep(hold98)
	served98(t, ps, "paused io_uring, after the linger")
	if _, isH1 := c.(*h1Class98); isH1 {
		// An idle HTTP/1 keep-alive is not a long-lived class: the reverse
		// transplant moves it to the engine the switch back made active, where
		// it is served (served98 above) and counted.
		if n := r.ae.ActiveEngine().Metrics().ActiveConnections; n < 1 {
			t.Errorf("the h1 keep-alive should have moved to the active epoll (it counts %d connections)", n)
		}
	} else if c.counted() {
		if n := r.ae.Metrics().StandbyActiveConnections; n < 1 {
			t.Errorf("the %s connection should still be on the paused io_uring (standby counts %d connections)", c.name(), n)
		}
	}
	time.Sleep(hold98)
	served98(t, ps, "paused io_uring, a second hold")

	// And again the other way: the paused engine becomes active under it.
	r.forceUp()
	served98(t, ps, "io_uring active again")
	r.forceBack()
	served98(t, ps, "epoll active again, io_uring paused again")
	closeAll98(ps)
	noErrors98(t, ps, "at the end")
	t.Logf("%s: %d exchanges, switches %d", c.name(), ps[0].ok.Load(), r.ae.Metrics().AdaptiveSwitches)
}

func TestSwitchBackServesH1KeepAlive98(t *testing.T) {
	runClass98(t, func() class98 { return &h1Class98{} })
}

func TestSwitchBackServesH2C98(t *testing.T) {
	runClass98(t, func() class98 { return &h2cClass98{} })
}

func TestSwitchBackServesWebSocket98(t *testing.T) {
	runClass98(t, func() class98 { return &wsClass98{} })
}

func TestSwitchBackServesSSE98(t *testing.T) {
	runClass98(t, func() class98 { return &sseClass98{} })
}

// TestDriverFDFreezesBothDirections98: a driver FD in the event-loop mode
// keeps today's freeze in both directions. Registered on io_uring, it holds
// the controller (it does not recommend) and a forced switch back is refused,
// and the FD is served before, during and after the refusal and through the
// linger; unregistered, the controller switches back. Registered on epoll,
// the forced switch up is refused the same way.
func TestDriverFDFreezesBothDirections98(t *testing.T) {
	r := startRig98(t)
	r.up()

	// On io_uring.
	d := &driverClass98{}
	ps := openAll98(t, r, d)
	defer closeAll98(ps)
	served98(t, ps, "driver FD on io_uring, before the attempt")
	if n := r.ae.DriverFDCount(); n != 1 {
		t.Fatalf("DriverFDCount = %d, want 1", n)
	}
	rejected := r.ae.SwitchRejectedCount()
	switches := r.ae.Metrics().AdaptiveSwitches
	r.ae.ForceSwitch()
	if r.active() != "io_uring" || r.ae.SwitchRejectedCount() != rejected+1 {
		t.Fatalf("forced switch back with a driver FD: active %s, rejected %d (was %d): want it refused", r.active(), r.ae.SwitchRejectedCount(), rejected)
	}
	served98(t, ps, "driver FD on io_uring, just after the refused switch back")
	// The controller is frozen by the FD: with the load low and the cooldown
	// off it still does not switch, across four ticks and more than the linger.
	r.ae.TuneControllerForTest(0)
	r.ae.UnfreezeSwitching() // the user freeze goes; the driver's stays
	time.Sleep(4 * time.Second)
	r.ae.FreezeSwitching()
	if r.active() != "io_uring" || r.ae.Metrics().AdaptiveSwitches != switches {
		t.Fatalf("the controller switched with a driver FD registered: active %s, switches %d (was %d)", r.active(), r.ae.Metrics().AdaptiveSwitches, switches)
	}
	served98(t, ps, "driver FD on io_uring, during the freeze")

	closeAll98(ps) // unregisters the FD
	noErrors98(t, ps, "driver FD on io_uring")
	if n := r.ae.DriverFDCount(); n != 0 {
		t.Fatalf("DriverFDCount = %d after unregister, want 0", n)
	}
	controllerSwitchBack98(t, r, 20*time.Second)

	// On epoll: a driver FD refuses the forced switch up.
	d2 := &driverClass98{}
	ps2 := openAll98(t, r, d2)
	defer closeAll98(ps2)
	served98(t, ps2, "driver FD on epoll, before the attempt")
	rejected = r.ae.SwitchRejectedCount()
	r.ae.ForceSwitch()
	if r.active() != "epoll" || r.ae.SwitchRejectedCount() != rejected+1 {
		t.Fatalf("forced switch up with a driver FD: active %s, rejected %d (was %d): want it refused", r.active(), r.ae.SwitchRejectedCount(), rejected)
	}
	time.Sleep(hold98)
	served98(t, ps2, "driver FD on epoll, after the refused switch up")
	closeAll98(ps2)
	noErrors98(t, ps2, "driver FD on epoll")
}

// ---------------------------------------------------------------------------
// ruling 3: high load that stays after the up switch

// TestNoSwitchBackWhileLoadStaysHighAfterUpSwitch98: keep-alives that are open
// on epoll when the up switch lands follow it onto io_uring (the transplant)
// and keep the active engine's load above 12 per loop; with the controller
// live and no cooldown, no switch back fires for as long as the load stays.
// The control: the same server with the load taken away switches back.
func TestNoSwitchBackWhileLoadStaysHighAfterUpSwitch98(t *testing.T) {
	r := startRig98(t)
	loops := 0
	{
		m := r.ae.ActiveEngine().Metrics()
		loops = max(m.Workers, 1)
	}
	threshold := 12 * loops
	conns := 2*threshold + 8
	var cs []class98
	for range conns {
		cs = append(cs, &h1Class98{})
	}
	ps := openAll98(t, r, cs...)
	defer closeAll98(ps)
	served98(t, ps, "keep-alives on epoll")

	r.up()
	// The keep-alives follow the switch onto io_uring (the drain): wait until
	// the active engine counts more than the threshold. If they do not, the
	// premise of this cell failed, and so the test says so instead of passing.
	deadline := time.Now().Add(20 * time.Second)
	var onIOU int64
	for time.Now().Before(deadline) {
		onIOU = r.ae.ActiveEngine().Metrics().ActiveConnections
		if onIOU > int64(threshold)+4 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if onIOU <= int64(threshold)+4 {
		t.Fatalf("only %d of %d keep-alives followed the up switch onto io_uring (the switch back's threshold is %d on %d loops): the cell cannot show a held load",
			onIOU, conns, threshold, loops)
	}
	t.Logf("%d of %d keep-alives on io_uring, threshold %d on %d loops", onIOU, conns, threshold, loops)

	switches := r.ae.Metrics().AdaptiveSwitches
	idleTrivial98(r) // the held load is what is under test here, not the idle window
	r.ae.TuneControllerForTest(0)
	r.ae.UnfreezeSwitching()
	end := time.Now().Add(12 * time.Second) // twelve ticks, six times the sustain
	for time.Now().Before(end) {
		if r.active() != "io_uring" || r.ae.Metrics().AdaptiveSwitches != switches {
			t.Fatalf("the controller switched back with %d connections on io_uring (threshold %d): active %s, switches %d (was %d)",
				r.ae.ActiveEngine().Metrics().ActiveConnections, threshold, r.active(), r.ae.Metrics().AdaptiveSwitches, switches)
		}
		time.Sleep(200 * time.Millisecond)
	}
	served98(t, ps, "the load held on io_uring")
	r.ae.FreezeSwitching()
	noErrors98(t, ps, "the load held on io_uring")

	// The control: take the load away (keep three connections) and the
	// controller switches back.
	for i := 3; i < len(ps); i++ {
		ps[i].halt()
		ps[i].c.close()
	}
	controllerSwitchBack98(t, r, 30*time.Second)
	served98(t, ps[:3], "the control, after the load fell")
}

// ---------------------------------------------------------------------------
// the cycle test

// resources98 is what a long run must not grow.
type resources98 struct {
	fds, rings, goroutines int
}

func sampleResources98(t *testing.T) resources98 {
	t.Helper()
	runtime.GC()
	time.Sleep(500 * time.Millisecond)
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	s := resources98{fds: len(ents), goroutines: runtime.NumGoroutine()}
	for _, e := range ents {
		if link, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.Contains(link, "io_uring") {
			s.rings++
		}
	}
	return s
}

// TestSwitchCyclesWithLongLivedClasses98 cycles the server up and down many
// times (CELERIS_CYCLES98, default 8) with an HTTP/1 keep-alive, an h2c, a
// WebSocket and an SSE connection open throughout, each pumped every 50 ms.
// Every cycle: a forced switch up; the four served; a driver FD registered,
// the forced switch back REFUSED, the FD served before, during and after, then
// unregistered; the controller's own switch back with every class live; the
// four served; a driver FD registered on epoll and the forced switch up
// refused the same way. At the end: no connection saw an error, and the file
// descriptors, the rings and the goroutines are where they were after the
// second cycle.
func TestSwitchCyclesWithLongLivedClasses98(t *testing.T) {
	r := startRig98(t)
	cycles := 8
	if v := os.Getenv("CELERIS_CYCLES98"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cycles = n
		}
	}
	ps := openAll98(t, r, &h1Class98{}, &h2cClass98{}, &wsClass98{}, &sseClass98{})
	defer closeAll98(ps)
	served98(t, ps, "before the first switch")

	driverCheck := func(phase, want string) {
		t.Helper()
		d := &driverClass98{}
		dp := openAll98(t, r, d)
		served98(t, dp, phase+": driver FD before the attempt")
		rejected := r.ae.SwitchRejectedCount()
		r.ae.ForceSwitch()
		if r.active() != want || r.ae.SwitchRejectedCount() != rejected+1 {
			closeAll98(dp)
			t.Fatalf("%s: forced switch with a driver FD: active %s (want %s), rejected %d (was %d): want it refused",
				phase, r.active(), want, r.ae.SwitchRejectedCount(), rejected)
		}
		served98(t, dp, phase+": driver FD after the refused switch")
		served98(t, ps, phase+": the long-lived classes through the refused switch")
		closeAll98(dp)
		noErrors98(t, dp, phase+": driver FD")
	}

	var base resources98
	for i := 1; i <= cycles; i++ {
		before := r.ae.Metrics().AdaptiveSwitches
		r.ae.ForceSwitch()
		if r.active() != "io_uring" {
			adaptive.SkipOrFailUpswitch662(t, "cycle %d: the forced switch up left %s active", i, r.active())
		}
		time.Sleep(hold98)
		served98(t, ps, fmt.Sprintf("cycle %d, io_uring active", i))
		driverCheck(fmt.Sprintf("cycle %d on io_uring", i), "io_uring")
		controllerSwitchBack98(t, r, 20*time.Second)
		served98(t, ps, fmt.Sprintf("cycle %d, the controller switched back", i))
		driverCheck(fmt.Sprintf("cycle %d on epoll", i), "epoll")
		if got := r.ae.Metrics().AdaptiveSwitches; got != before+2 {
			t.Fatalf("cycle %d: %d switches, want 2 (forced up, controller back)", i, got-before)
		}
		if i == 2 {
			base = sampleResources98(t)
			t.Logf("after cycle 2: fds=%d rings=%d goroutines=%d", base.fds, base.rings, base.goroutines)
		}
	}
	noErrors98(t, ps, "at the end")
	end := sampleResources98(t)
	t.Logf("after cycle %d: fds=%d rings=%d goroutines=%d (cycle 2: fds=%d rings=%d goroutines=%d)",
		cycles, end.fds, end.rings, end.goroutines, base.fds, base.rings, base.goroutines)
	if cycles > 2 {
		if end.rings != base.rings {
			t.Errorf("rings %d, was %d after cycle 2: a ring leaked or was not released", end.rings, base.rings)
		}
		if end.fds > base.fds+4 {
			t.Errorf("file descriptors %d, was %d after cycle 2", end.fds, base.fds)
		}
		if end.goroutines > base.goroutines+20 {
			t.Errorf("goroutines %d, was %d after cycle 2", end.goroutines, base.goroutines)
		}
	}
	// Read, not judged: the engines' own error counters (a peer that left, an
	// accept that was cancelled) are not request errors; the pumps are.
	m := r.ae.Metrics()
	t.Logf("engine counters over %d cycles: errors=%d accept_other=%d accept_cancelled=%d send=%d listener_recreate=%d",
		cycles, m.ErrorCount, m.ErrorAcceptOther, m.ErrorAcceptCancelled, m.ErrorSend, m.ErrorListenerRecreate)
	if m.ErrorListenerRecreate != 0 {
		t.Errorf("a listener could not be re-created %d time(s): a resume lost a listener", m.ErrorListenerRecreate)
	}
}
