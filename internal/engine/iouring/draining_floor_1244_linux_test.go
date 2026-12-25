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
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/drainclock"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// celeris#1244. The contract of the first 250 ms of the send drain (celeris#595,
// #806, #1169), pinned with the drain's clock held: a worker that has a response
// going out serves on for the floor, listener open, so
//
//   - a conn the kernel has held back (TCP_DEFER_ACCEPT) and the worker has not
//     accepted, whose first request arrives after the shutdown began, is
//     accepted and answered, with Connection: close;
//   - a conn the worker has accepted and heard nothing from, likewise, and its
//     idle and silent neighbours stay open until the floor is over, and get their
//     FIN then.
//
// test/server's A-deferred-draining and A-accepted-draining pin the same through
// Server.Shutdown, with a time.Sleep(50 ms) for "a little into the drain": a
// test goroutine starved past the floor (250 ms) sent into a closed listener and
// was reset (a reset 287 ms after the drain began on main, 1 run in 20 to 1 in
// 100 with CPU hogs on one CPU). Here the floor cannot pass on its own:
// the drain reads its clock from drainclock (celeris#1176), and the clock is
// held at the instant of the cancel until the test moves it. The request goes in
// when every worker has finished its first pass of the drain (sendDrainSeam: the
// pass's snapshot and the floor's start are taken by then), however long the
// machine took to get there, and what it is answered with does not depend on the
// time it took.

// heldClock1244 is the drain's clock for these tests: the real monotonic clock
// until freeze, and then the instant it was frozen at, plus what advance added.
type heldClock1244 struct {
	epoch time.Time
	held  atomic.Int64 // 0: running
}

func (c *heldClock1244) mono() int64 { return int64(time.Since(c.epoch)) + 1 }

func (c *heldClock1244) read() drainclock.Reading {
	m := c.held.Load()
	if m == 0 {
		m = c.mono()
	}
	return drainclock.Reading{Wall: time.Now().UnixNano(), Mono: m}
}

func (c *heldClock1244) freeze()                 { c.held.Store(c.mono()) }
func (c *heldClock1244) advance(d time.Duration) { c.held.Add(int64(d)) }
func (c *heldClock1244) thaw()                   { c.held.Store(0) }

// bigCount1244 is a handler that serves /big (the response nobody reads) and
// counts the requests for it, on top of holdHandler896's /ping.
type bigCount1244 struct {
	*holdHandler896
	big atomic.Int64
}

func (h *bigCount1244) HandleStream(ctx context.Context, s *stream.Stream) error {
	if s.Path == "/big" {
		h.big.Add(1)
	}
	return h.holdHandler896.HandleStream(ctx, s)
}

// startDraining1244 starts an HTTP/1 io_uring engine on addr with h. A start
// that fails only on ring ENOMEM is retried, as start896's is.
func startDraining1244(t *testing.T, addr string, workers int, disableDefer bool, h stream.Handler) *engineRun896 {
	t.Helper()
	var run *engineRun896
	_, _, err := retryRingENOMEM(func() error {
		e, err := New(resource.Config{
			Addr:               addr,
			Engine:             engine.IOUring,
			Protocol:           engine.HTTP1,
			DisableDeferAccept: disableDefer,
			Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
			Resources:          resource.Resources{Workers: workers},
		}, h)
		if err != nil {
			skipOrFail656(t, "New: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done, returned := listenAsync896(ctx, e)
		for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); {
			if e.Addr() != nil {
				run = &engineRun896{e: e, cancel: cancel, done: done, returned: returned}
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
		t.Fatalf("engine on %s never published an address", addr)
		return nil
	})
	if err != nil {
		if ioUringUnavailable639(err) {
			skipUnlessIOUringUnusable(t, err)
		}
		t.Fatalf("engine start on %s: %v", addr, err)
	}
	run.reapAtCleanup(t, nil)
	return run
}

// foreign1244 is a worker of another engine that called the seam while a rig's
// hook was installed (the seam is process-wide), as its own thread saw it at the
// first call. Only a worker in a shutdown drain calls the seam, so its context
// is cancelled and its engine's Listen, which waits for it, has not returned.
type foreign1244 struct {
	id        int
	engine    *atomic.Pointer[context.Context] // &engine.drainBudget: tells the engines apart
	addr      net.Addr
	handler   string // its handler's type: tells which test started the engine
	shutdown  bool   // Engine.Shutdown handed over its budget; else only Listen's context was cancelled
	abandoned bool
	draining  bool
	conns     int
	pending   bool // a send pending at the first call
	calls     int  // passes of its drain seen
}

// conn1244 is one conn of a rig's worker as the worker's own thread saw it at its
// first pass of the drain.
type conn1244 struct {
	peer    string // "" where the engine records none (a fixed file)
	pending bool   // a send pending
}

// connsOf1244 reads w's conns on w's own thread. A conn whose lock is held counts
// as pending, as in hasPendingSends.
func connsOf1244(w *Worker) []conn1244 {
	var out []conn1244
	for _, fd := range w.liveConns {
		cs := w.conns[fd]
		if cs == nil {
			continue
		}
		c := conn1244{peer: cs.remoteAddr, pending: true}
		if mu := cs.detachMu; mu == nil {
			c.pending = connSendInFlight(cs)
		} else if mu.TryLock() {
			c.pending = connSendInFlight(cs)
			mu.Unlock()
		}
		out = append(out, c)
	}
	return out
}

// drainRig1244 is a started engine with stalled responses on its workers, a
// clock that can be held, and a seam that says when every worker is past the
// first pass of its drain.
type drainRig1244 struct {
	t       *testing.T
	run     *engineRun896
	addr    string
	clk     *heldClock1244
	ready   chan struct{} // closed when every worker has made two passes of the drain
	pending map[*Worker]bool
	conns   map[*Worker][]conn1244 // of the rig's workers, at the same pass
	nW      *atomic.Int64          // the hook's
	foreign map[*Worker]*foreign1244
	mu      sync.Mutex
	stall   []net.Conn
}

const stalled1244 = 16

func newDrainRig1244(t *testing.T, disableDefer bool) *drainRig1244 {
	t.Helper()
	r := &drainRig1244{t: t, ready: make(chan struct{}), pending: map[*Worker]bool{}, conns: map[*Worker][]conn1244{}, foreign: map[*Worker]*foreign1244{}}
	r.clk = &heldClock1244{epoch: time.Now()}
	// First registered, so run last: what the seam saw up to the end.
	t.Cleanup(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.logForeignLocked1244("at the end of the test")
	})

	// Restored last: after the engine has been stopped (its reap is registered
	// by the start below), and the seams are process-wide.
	restoreClock := drainclock.SetSeam(r.clk.read)
	t.Cleanup(restoreClock)

	var nW atomic.Int64 // set once the engine has started
	h := &bigCount1244{holdHandler896: newHoldHandler896(true)}
	// The handler is this rig's alone, and a worker has it before it runs.
	hook := r.hook(h, &nW)
	sendDrainSeam.Store(&hook)
	t.Cleanup(func() { sendDrainSeam.Store(nil) })

	r.addr = freeAddr639(t)
	r.run = startDraining1244(t, r.addr, 2, disableDefer, h)
	nW.Store(int64(len(r.run.e.workers)))

	// Registered after the start, so it runs before the engine's reap: the
	// drain ends when the clock runs again and the stalled conns are gone.
	t.Cleanup(func() {
		r.clk.thaw()
		for _, c := range r.stall {
			_ = c.Close()
		}
	})

	// Stalled responses: 16 clients with a 4 KiB receive buffer ask for 32 MiB
	// and read nothing, so that every worker has a send pending (the kernel
	// gives one of the two workers none of the 16 with p = 2^-15).
	d := net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
		return rc.Control(func(fd uintptr) { _ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) })
	}}
	for range stalled1244 {
		c, err := d.Dial("tcp", r.addr)
		if err != nil {
			t.Fatalf("dial a stalled client: %v", err)
		}
		r.stall = append(r.stall, c)
		if _, err := io.WriteString(c, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatalf("write a stalled client's request: %v", err)
		}
	}
	// A wait for progress, not a bound on speed: the instrumented worker under
	// CPU hogs on one CPU serves these at a few a second.
	for dl := time.Now().Add(120 * time.Second); h.big.Load() < stalled1244; time.Sleep(time.Millisecond) {
		if time.Now().After(dl) {
			t.Fatalf("%d of %d stalled requests served after 120 s", h.big.Load(), stalled1244)
		}
	}
	return r
}

func (r *drainRig1244) dial() net.Conn {
	r.t.Helper()
	c, err := net.DialTimeout("tcp", r.addr, 2*time.Second)
	if err != nil {
		r.t.Fatalf("dial: %v", err)
	}
	r.t.Cleanup(func() { _ = c.Close() })
	return c
}

// beginDrain holds the clock at this instant, cancels Listen's context and
// waits until every worker is past the first pass of its drain. The floor does
// not run out meanwhile, whatever it takes.
func (r *drainRig1244) beginDrain() {
	r.t.Helper()
	r.clk.freeze()
	r.run.cancel()
	// A worker with no send pending exits at its first pass and never makes a
	// second, so the wait looks for it too, and says so.
	for dl := time.Now().Add(60 * time.Second); ; time.Sleep(time.Millisecond) {
		r.checkPremise()
		select {
		case <-r.ready:
			return
		default:
		}
		if time.Now().After(dl) {
			r.t.Fatal("the workers were not both in their drain 60 s after the cancel")
		}
	}
}

// hook returns what the rig puts in the seam. own is the handler of the rig's
// engine and nW its number of workers, 0 until it has started.
func (r *drainRig1244) hook(own stream.Handler, nW *atomic.Int64) func(*Worker) {
	var (
		passes = map[*Worker]int{}
		once   sync.Once
	)
	r.nW = nW
	return func(w *Worker) {
		r.mu.Lock()
		if w.handler != own {
			r.sawForeignLocked1244(w)
			r.mu.Unlock()
			return
		}
		passes[w]++
		if passes[w] == 1 {
			r.pending[w] = w.hasPendingSends()
			r.conns[w] = connsOf1244(w)
		}
		all := int64(len(passes)) >= nW.Load()
		for _, n := range passes {
			all = all && n >= 2
		}
		r.mu.Unlock()
		if all {
			once.Do(func() { close(r.ready) })
		}
	}
}

// sawForeignLocked1244 records a worker of another engine. It runs on that
// worker's thread, with r.mu held, and logs nothing: the test goroutine does.
func (r *drainRig1244) sawForeignLocked1244(w *Worker) {
	f := r.foreign[w]
	if f == nil {
		f = &foreign1244{
			id:        w.id,
			engine:    w.drainBudget,
			addr:      w.listenAddr,
			handler:   fmt.Sprintf("%T", w.handler),
			shutdown:  w.drainBudget != nil && w.drainBudget.Load() != nil,
			abandoned: w.abandoned.Load(),
			draining:  w.draining,
			conns:     len(w.liveConns),
			pending:   w.hasPendingSends(),
		}
		r.foreign[w] = f
	}
	f.calls++
}

// logWorkersLocked1244 logs, for each of the rig's workers, how many of the
// stalled conns it held and how many of those had a send pending, at its first
// pass of the drain. r.mu is held by the caller; it is released while the workers
// that have not made that pass are waited for (10 s at most). Test goroutine.
func (r *drainRig1244) logWorkersLocked1244() {
	r.t.Helper()
	for dl := time.Now().Add(10 * time.Second); int64(len(r.pending)) < r.nW.Load() && time.Now().Before(dl); {
		r.mu.Unlock()
		time.Sleep(time.Millisecond)
		r.mu.Lock()
	}
	stalled := map[string]bool{}
	for _, c := range r.stall {
		stalled[c.LocalAddr().String()] = true
	}
	for w, p := range r.pending {
		var held, sending, noPeer int
		for _, c := range r.conns[w] {
			switch {
			case c.peer == "":
				noPeer++
			case stalled[c.peer]:
				held++
				if c.pending {
					sending++
				}
			}
		}
		r.t.Logf("the rig's worker %d at its first pass of the drain: %d of the %d stalled conns, a send pending on %d of them; %d conns in all, %d with no recorded peer; a send pending on the worker: %v",
			w.id, held, len(r.stall), sending, len(r.conns[w]), noPeer, p)
	}
	if seen, want := int64(len(r.pending)), r.nW.Load(); seen < want {
		r.t.Logf("%d of the rig's %d workers never made a first pass of the drain", want-seen, want)
	}
}

// logForeignLocked1244 logs the other engines' workers the seam has seen. Test
// goroutine, r.mu held.
func (r *drainRig1244) logForeignLocked1244(when string) {
	r.t.Helper()
	for w, f := range r.foreign {
		r.t.Logf("%s: a worker of another engine called the drain seam: worker=%p id=%d engine=%p addr=%v handler=%s draining=%v Shutdown=%v abandoned=%v conns=%d sendPending=%v calls=%d",
			when, w, f.id, f.engine, f.addr, f.handler, f.draining, f.shutdown, f.abandoned, f.conns, f.pending, f.calls)
	}
}

// checkPremise ends the test if one of the rig's workers had no send pending at
// its first pass of the drain: then the cell has nothing to say of a worker that
// has a response going out. A worker holds none of the stalled conns with
// p = 2^-stalled1244, so one of the two does with p = 2^-15.
func (r *drainRig1244) checkPremise() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for w, p := range r.pending {
		if !p {
			r.logWorkersLocked1244()
			r.logForeignLocked1244("the premise failed")
			r.t.Fatalf("worker %d had no send pending when its drain began: the premise of the cell is not met (p = 2^-%d)", w.id, stalled1244-1)
		}
	}
}

// waitConns returns once the engine counts n open conns (the stalled ones
// included), so that every conn a cell dialed is in a worker's table: a conn
// still in the accept queue when the floor is over would get a reset, not a FIN.
func (r *drainRig1244) waitConns(n int64) {
	r.t.Helper()
	for dl := time.Now().Add(60 * time.Second); r.run.e.Metrics().ActiveConnections < n; time.Sleep(time.Millisecond) {
		if time.Now().After(dl) {
			r.t.Fatalf("the engine counts %d conns after 60 s, want %d", r.run.e.Metrics().ActiveConnections, n)
		}
	}
}

const (
	get1244 = "GET /ping HTTP/1.1\r\nHost: x\r\n\r\n"
	// floor1244 is the floor of the send drain, as a literal and not as
	// shutdownSendDrainNanos: a test that read the constant would follow a floor
	// of 0 or of 500 ms and see nothing (with the clock held the floor is never
	// over, whatever its length). The held clock is advanced to just under it,
	// where the contract says the worker serves on, and then past it, where it
	// closes: both sides of the one number.
	floor1244 = 250 * time.Millisecond
	// conns1244 is how many conns of each kind a cell uses, so that a regression
	// that fails some of the conns of a drain, and not all (a counter, a race),
	// fails here, in one run.
	conns1244 = 8
)

// answered1244 reads the response to a first request and returns its body.
func answered1244(t *testing.T, c net.Conn, what string) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("%s: a first request inside the floor of the send drain, with a send pending: %v, want it answered with Connection: close", what, err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "ok" || !resp.Close {
		t.Errorf("%s: status %d body %q Connection: close %v, want 200, \"ok\" and close", what, resp.StatusCode, body, resp.Close)
	}
}

// fin1244 reads c until it fails, within d, and returns how: nil is a FIN.
func fin1244(c net.Conn, d time.Duration) error {
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := c.Read(make([]byte, 1))
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func isTimeout1244(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// TestDrainingFloorRigCountsOnlyItsOwnWorkers1244: the seam is process-wide, so
// a worker of another engine that is still in its drain calls the rig's hook
// too. It has nothing of the rig's, no send pending, and its id can be one of
// the rig's. The premise is about the rig's workers: it is recorded apart, and
// does not count towards "every worker is in its drain".
func TestDrainingFloorRigCountsOnlyItsOwnWorkers1244(t *testing.T) {
	r := &drainRig1244{t: t, ready: make(chan struct{}), pending: map[*Worker]bool{}, conns: map[*Worker][]conn1244{}, foreign: map[*Worker]*foreign1244{}}
	own := newHoldHandler896(false)
	var nW atomic.Int64
	nW.Store(2)
	hook := r.hook(own, &nW)
	sending := func(id int) *Worker { // one of the rig's, a response going out
		return &Worker{id: id, handler: own, conns: []*connState{{sending: true}}, liveConns: []int{0}}
	}
	w0, w1 := sending(0), sending(1)
	other := &Worker{id: 1, handler: newHoldHandler896(false)}
	ready := func() bool {
		select {
		case <-r.ready:
			return true
		default:
			return false
		}
	}

	hook(other)
	hook(w0)
	hook(w1)
	hook(w0)
	hook(other)
	r.checkPremise() // ends the test if other is taken for one of the rig's
	if ready() {
		t.Error("ready before the second pass of the rig's second worker")
	}
	hook(w1)
	if !ready() {
		t.Error("not ready after two passes of each of the rig's workers")
	}
	if _, ok := r.pending[other]; ok || len(r.pending) != 2 {
		t.Errorf("%d workers counted as the rig's (the other engine's among them: %v), want its 2", len(r.pending), ok)
	}
	if f := r.foreign[other]; f == nil || f.id != 1 || f.pending || f.calls != 2 {
		t.Errorf("the other engine's worker is recorded as %+v, want id 1, no send pending, 2 calls", f)
	}
}

// TestDrainingFloorAnswersADeferredConn1244 is test/server's A-deferred-draining
// with the floor held: the first request of conns the kernel holds back
// (TCP_DEFER_ACCEPT), sent just under the floor of the drain, when every worker
// is past the first pass of its drain, is accepted and answered, with
// Connection: close, whatever the machine's speed.
//
// The conns are dialed once the drain has begun, so that the kernel's hold (1 s,
// the worker's TCP_DEFER_ACCEPT) starts then and a cell that the machine made
// slow cannot have had them accepted before the request: that is asserted, from
// the engine's count of open conns, right before the writes, and is a PREMISE
// failure, not a pass, when it does not hold. A listener closed at the first
// pass refuses the connect.
func TestDrainingFloorAnswersADeferredConn1244(t *testing.T) {
	r := newDrainRig1244(t, false)
	r.beginDrain()
	r.clk.advance(floor1244 - time.Millisecond)
	var held []net.Conn
	for try := 1; ; try++ {
		base := r.run.e.Metrics().ActiveConnections
		held = held[:0]
		for range conns1244 {
			c, err := net.DialTimeout("tcp", r.addr, 2*time.Second)
			if err != nil {
				t.Fatalf("a connect just under the floor of the send drain, with a send pending: %v, want it accepted by the kernel (the listener is open for the floor)", err)
			}
			t.Cleanup(func() { _ = c.Close() })
			held = append(held, c)
		}
		if n := r.run.e.Metrics().ActiveConnections; n == base {
			break
		} else if try == 3 {
			t.Fatalf("PREMISE: the engine counts %d open conns, %d before the %d connects: it accepted a conn that has sent nothing (TCP_DEFER_ACCEPT) after %d tries", n, base, conns1244, try)
		}
		for _, c := range held {
			_ = c.Close()
		}
	}
	for _, c := range held {
		if _, err := io.WriteString(c, get1244); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range held {
		answered1244(t, c, fmt.Sprintf("deferred %d", i))
	}
}

// TestDrainingFloorAnswersAnAcceptedConn1244 is A-accepted-draining with the
// floor held. Just under the floor (249 ms of the drain's clock) the first request
// of each of 8 accepted conns is answered with Connection: close, the silent and
// the idle conns beside them are open; 2 ms later, past the floor, they get their
// FIN. The floor is a literal 250 ms: a floor of 0 closes them at the first pass
// and fails the first half, one of 500 ms leaves them open and fails the second.
func TestDrainingFloorAnswersAnAcceptedConn1244(t *testing.T) {
	r := newDrainRig1244(t, true)
	silent, idle := r.dial(), r.dial()
	getters := make([]net.Conn, conns1244)
	for i := range getters {
		getters[i] = r.dial()
	}
	_ = idle.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.WriteString(idle, get1244); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(idle), nil)
	if err != nil || resp.Close {
		t.Fatalf("the keep-alive conn before the shutdown: %v (close=%v)", err, resp != nil && resp.Close)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 2))
	r.waitConns(stalled1244 + 2 + conns1244)

	r.beginDrain()
	r.clk.advance(floor1244 - time.Millisecond)
	for _, c := range getters {
		if _, err := io.WriteString(c, get1244); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range getters {
		answered1244(t, c, fmt.Sprintf("accepted %d", i))
	}

	// 249 ms into the drain the floor is not over: the silent and the idle conn
	// are open however long the real time. A real wait cannot flake: it asserts
	// that nothing happens.
	for name, c := range map[string]net.Conn{"silent": silent, "idle": idle} {
		if err := fin1244(c, 300*time.Millisecond); !isTimeout1244(err) {
			t.Errorf("the %s conn read %v 249 ms into the drain (clock held), want it open: the floor is 250 ms", name, err)
		}
	}
	r.clk.advance(2 * time.Millisecond)
	for name, c := range map[string]net.Conn{"silent": silent, "idle": idle} {
		if err := fin1244(c, 10*time.Second); err != nil {
			t.Errorf("the %s conn read %v 251 ms into the drain (clock held), want a FIN: the floor is 250 ms", name, err)
		}
	}
}
