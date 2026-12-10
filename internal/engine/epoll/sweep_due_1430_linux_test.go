//go:build linux

package epoll

// celeris#1430, part S. A loop that holds connections walked all of them every
// 25 ms (the sweep timer's tick, and the run loop's gate every 32 iterations
// once the floor has passed), whether or not any deadline was near: 42 to 71 ns
// per connection per walk, 16 % of a CPU at 50,000 idle keep-alive connections.
// The sweep now returns the earliest time at which anything it looks at could
// need action, and the loop walks again only then (or at the floor, for what the
// sweep cannot date).
//
// These tests pin the promise from both sides:
//   - the cost: the loop that holds idle connections walks them about once a
//     second, not 40 times a second (fails before the change);
//   - the accuracy: every documented timeout is met as before, on a loop that
//     has been skipping its walks, one row per state a connection can hold a
//     deadline in (passes before the change; it is the guard the change is
//     built against);
//   - the floor kept: a loop that holds an HTTP/2 connection or a detached one
//     keeps today's cadence, because their deadlines are set and moved off the
//     loop with no event for it.
//
// The walk is counted through testHookCheckTimeouts, which runs at the start of
// every checkTimeouts. The timer still ticks every 25 ms, so the wake-ups of the
// loop are unchanged (that is celeris#1430 part W); what is counted is the walk.

import (
	"bufio"
	"context"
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

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// probe1430 counts the walks of every loop, the walks made while a loop held a
// connection, and remembers every connection a walk met (by its remote
// address), so that a row can assert that its connection was in liveConns.
type probe1430 struct {
	mu       sync.Mutex
	live     map[*Loop]int    // walks made while the loop held a connection
	conns    map[*Loop]int    // connections held at the loop's last walk
	empties  map[*Loop]uint32 // consecutiveEmpty at the loop's last walk
	met      map[string]int   // walks that found the connection, by its remote address
	detached chan *conn.H1State
	sawDet   map[*conn.H1State]bool
	// The write rows' trace (celeris#1630), kept only while traceOn: every
	// walk of a loop that holds a connection, and per connection what the
	// walk read of its write clocks and of the socket. Printed for a row that
	// closes outside its window.
	traceOn bool
	walkAt  map[*Loop][]int64
	trace   map[string][]walk1630
	// The loop threads' scheduling over a row (celeris#1630): the thread id of
	// each loop (read inside the hook, which runs on the loop's locked thread),
	// the reading at the row's start, and per connection the reading at the first
	// walk that saw its clock. clockCls says which clock the row judges: the
	// drain's (closeSince) when set, the write clock (writeSince) otherwise.
	tid      map[int]int // loop id -> thread id
	rowStart map[int]sched1630
	atClock  map[string]sched1630
	clockCls bool
}

// walk1630 is one walk's look at one connection (celeris#1630): mono time, the
// loop, the write clock, the drain clock and the write-rate baseline, the bytes
// queued in userspace, and the server socket's tcp_info.
type walk1630 struct {
	at, ws, cls     int64
	loop            int
	known           bool
	closeAcked      uint64
	pending         int
	acked           uint64
	sndWnd, notsent uint32
	probes, backoff uint8
}

// sched1630 is one reading of a thread's scheduling and of the process's CPU
// (celeris#1630): /proc/self/task/<tid>/schedstat (time on a CPU, time waiting
// in a run queue, timeslices) and getrusage's user plus system time. Two
// readings give how long a thread ran and how long it was runnable and not
// running over the stretch between them.
type sched1630 struct {
	tid       int
	ok        bool
	run, wait uint64 // ns
	slices    uint64
	procCPU   time.Duration
	atMono    int64
}

func readSched1630(tid int) sched1630 {
	s := sched1630{tid: tid, atMono: mono.Now()}
	if b, err := os.ReadFile("/proc/self/task/" + strconv.Itoa(tid) + "/schedstat"); err == nil {
		if f := strings.Fields(string(b)); len(f) >= 3 {
			var e1, e2, e3 error
			s.run, e1 = strconv.ParseUint(f[0], 10, 64)
			s.wait, e2 = strconv.ParseUint(f[1], 10, 64)
			s.slices, e3 = strconv.ParseUint(f[2], 10, 64)
			s.ok = e1 == nil && e2 == nil && e3 == nil
		}
	}
	var ru unix.Rusage
	_ = unix.Getrusage(unix.RUSAGE_SELF, &ru)
	s.procCPU = time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
	return s
}

// readSelfSched1630 reads the calling thread's schedstat; on a loop's locked
// thread (the sweep hook, OnDisconnect) that is the loop's.
func readSelfSched1630() sched1630 { return readSched1630(unix.Gettid()) }

// between says what the thread ran, waited and what the process spent between
// two readings of it.
func (a sched1630) between(b sched1630) string {
	if !a.ok || !b.ok || a.tid != b.tid {
		return "the thread's schedstat could not be read (or the two readings are of different threads)"
	}
	return fmt.Sprintf("loop thread on_cpu_ms=%.1f wait_ms=%.1f timeslices=%d, whole process process_cpu_ms=%.1f",
		float64(b.run-a.run)/1e6, float64(b.wait-a.wait)/1e6, b.slices-a.slices, float64(b.procCPU-a.procCPU)/1e6)
}

// handlerClock1630 wraps the write rows' handler and keeps the mono time the
// handler was entered (the first call) and returned from (the last), so that
// the stretch from the request to the engine's clock can be split into the
// time before the handler ran and the time in and after it (celeris#1630).
type handlerClock1630 struct {
	inner      stream.Handler
	enter, ret atomic.Int64
}

func (h *handlerClock1630) HandleStream(ctx context.Context, s *stream.Stream) error {
	h.enter.CompareAndSwap(0, mono.Now())
	err := h.inner.HandleStream(ctx, s)
	h.ret.Store(mono.Now())
	return err
}

// clock1630 is what the walks' trace says of one connection's engine clock:
// the first and the last value the clock held at a walk (they differ when the
// peer's progress restarted it), how many different values it held, and how
// long after the first value the first walk that saw it came.
type clock1630 struct {
	first, last int64
	distinct    int
	lag         int64
	holder      int // the id of the loop that held the connection
}

// clockOf reads connection a's clock from the trace: writeSince, or closeSince
// for the closing drain.
func (p *probe1430) clockOf(a string) (c clock1630) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, w := range p.trace[a] {
		if i == 0 {
			c.holder = w.loop
		}
		v := w.ws
		if p.clockCls {
			v = w.cls
		}
		if v == 0 {
			continue
		}
		if c.first == 0 {
			c.first, c.lag = v, w.at-v
		}
		if v != c.last {
			c.distinct++
		}
		c.last = v
	}
	return c
}

// parkNever1630 is how long after the request the engine's clock may start
// before the row fails on that stretch alone: a park that never comes. The
// three reds of celeris#1630 (9 Dec 2026, coverage jobs at 95 to 99 % busy)
// had that stretch at 602, 867 and 956 ms; 10 s is more than ten times the
// longest of them, a stretch no starved runner reaches with a handler that
// answers, and it is under the 15 s the row waits for the close after its
// window (so that a park this late still gets to the assertion and fails on
// its own text, not on the wait).
const parkNever1630 = 10 * time.Second

func newProbe1430(t *testing.T) *probe1430 {
	t.Helper()
	p := &probe1430{live: map[*Loop]int{}, conns: map[*Loop]int{}, empties: map[*Loop]uint32{}, met: map[string]int{},
		detached: make(chan *conn.H1State, 4), sawDet: map[*conn.H1State]bool{}, tid: map[int]int{}}
	h := func(l *Loop) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if _, ok := p.tid[l.id]; !ok {
			p.tid[l.id] = unix.Gettid() // the loop's thread is locked: the id holds for the loop's life
		}
		p.conns[l] = len(l.liveConns)
		p.empties[l] = l.consecutiveEmpty
		if len(l.liveConns) == 0 {
			return
		}
		p.live[l]++
		var now int64
		if p.traceOn {
			now = mono.Now()
			p.walkAt[l] = append(p.walkAt[l], now)
		}
		for _, cs := range l.liveConns {
			p.met[cs.remoteAddr]++
			if p.traceOn {
				w := walk1630{at: now, loop: l.id, ws: cs.writeSince, cls: cs.closeSince, known: cs.closeAckedKnown, closeAcked: cs.closeAcked}
				if cs.detachMu == nil {
					w.pending = csPendingBytes(cs)
				}
				if ti, err := unix.GetsockoptTCPInfo(cs.fd, unix.IPPROTO_TCP, unix.TCP_INFO); err == nil {
					w.acked, w.sndWnd, w.notsent, w.probes, w.backoff = ti.Bytes_acked, ti.Snd_wnd, ti.Notsent_bytes, ti.Probes, ti.Backoff
				}
				p.trace[cs.remoteAddr] = append(p.trace[cs.remoteAddr], w)
				clock := cs.writeSince
				if p.clockCls {
					clock = cs.closeSince
				}
				if _, seen := p.atClock[cs.remoteAddr]; clock != 0 && !seen {
					p.atClock[cs.remoteAddr] = readSelfSched1630()
				}
			}
			if h1 := cs.h1State; h1 != nil && h1.Detached.Load() && !p.sawDet[h1] {
				p.sawDet[h1] = true
				select {
				case p.detached <- h1:
				default:
				}
			}
		}
	}
	testHookCheckTimeouts.Store(&h)
	t.Cleanup(func() { testHookCheckTimeouts.Store(nil) })
	return p
}

// liveWalks is the walks loop l made while it held a connection.
func (p *probe1430) liveWalks(l *Loop) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live[l]
}

// held is the connections loop l held at its last walk.
func (p *probe1430) held(l *Loop) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conns[l]
}

// idleRounds is the empty rounds in a row the loop had at its last walk.
func (p *probe1430) idleRounds(l *Loop) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.empties[l]
}

// metBy is the number of walks that found the connection with remote address a.
func (p *probe1430) metBy(a string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.met[a]
}

// closeLog1430 records when the engine closed each connection, by remote address
// (OnDisconnect runs in closeConn, on the loop thread): the wall time the rows
// measure, and the mono time the write rows' trace (celeris#1630) sets beside
// the walks.
type closeLog1430 struct{ at, mono, sched sync.Map }

func (c *closeLog1430) record(addr string) {
	c.mono.Store(addr, mono.Now())
	c.sched.Store(addr, readSelfSched1630()) // the thread that runs OnDisconnect: the loop's
	c.at.Store(addr, time.Now())
}

// wait returns the time the engine closed the connection with remote address a.
func (c *closeLog1430) wait(t *testing.T, a string, within time.Duration) time.Time {
	t.Helper()
	for dl := time.Now().Add(within); time.Now().Before(dl); time.Sleep(2 * time.Millisecond) {
		if v, ok := c.at.Load(a); ok {
			return v.(time.Time)
		}
	}
	t.Fatalf("the connection %s was not closed within %v", a, within)
	return time.Time{}
}

// startRows1430 starts a two-loop engine with the sweep probe and the close log
// installed, and returns them.
func startRows1430(t *testing.T, async bool, h stream.Handler, mut func(*resource.Config)) (*Engine, string, *probe1430, *closeLog1430) {
	t.Helper()
	p := newProbe1430(t)
	log := &closeLog1430{}
	eng, addr := startE2E885(t, async, h, func(c *resource.Config) {
		c.OnDisconnect = log.record
		if mut != nil {
			mut(c)
		}
	})
	return eng, addr, p, log
}

// getOK1430 sends one request on c and reads the response.
func getOK1430(t *testing.T, c net.Conn, br *bufio.Reader, path string) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = c.SetDeadline(time.Time{})
}

func dial1430(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// asyncHandler1430 answers every request with "ok" and routes every path to the
// connection's dispatch goroutine.
type asyncHandler1430 struct{ handler1194 }

func (asyncHandler1430) RouteAsync(_, _ string) bool { return true }
func (asyncHandler1430) HasAsyncRoutes() bool        { return true }

var _ stream.AsyncRouteResolver = asyncHandler1430{}

// TestLoopThatHoldsIdleConnectionsWalksThemAboutOncePerSecond1430 is the cost:
// 100 idle keep-alive connections, the default timeouts (nothing is due for
// seconds), 2 s. The loops that hold them made 80 walks each on main (the 25 ms
// tick); with nothing due a loop walks when the safety cap (1 s after the last
// walk) says so. The lower bound is the cap: a loop does not go without a walk
// for more than about a second.
func TestLoopThatHoldsIdleConnectionsWalksThemAboutOncePerSecond1430(t *testing.T) {
	eng, addr, p, _ := startRows1430(t, false, handler1194{big: nil}, nil)
	const n = 100
	for range n {
		c := dial1430(t, addr)
		getOK1430(t, c, bufio.NewReader(c), "/")
	}
	loops := eng.loopSnapshot()
	for dl := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		held := 0
		for _, l := range loops {
			held += p.held(l)
		}
		if held >= n {
			break
		}
		if time.Now().After(dl) {
			t.Fatalf("PREMISE: the loops held %d of the %d connections 20 s after they were opened", held, n)
		}
	}
	// Past the loops' first empty rounds, so that the window is an idle one.
	time.Sleep(500 * time.Millisecond)
	const window = 2 * time.Second
	before := map[*Loop]int{}
	for _, l := range loops {
		before[l] = p.liveWalks(l)
	}
	time.Sleep(window) // the measurement window, not a synchronisation
	holding := 0
	for _, l := range loops {
		if p.held(l) == 0 {
			continue
		}
		holding++
		walks := p.liveWalks(l) - before[l]
		t.Logf("celeris1430: loop %d held %d idle connections and walked them %d times in %v (the 25 ms tick gives %d)",
			l.id, p.held(l), walks, window, int(window/sweepFloor))
		if walks > 6 {
			t.Errorf("loop %d walked its %d idle connections %d times in %v, want at most 6: with nothing due the walk is made about once a second (the safety cap), not at every tick",
				l.id, p.held(l), walks, window)
		}
		if walks < 1 {
			t.Errorf("loop %d did not walk its connections once in %v: the safety cap (the next walk at most about a second after the last) is gone", l.id, window)
		}
	}
	if holding == 0 {
		t.Fatal("PREMISE: no loop holds a connection")
	}
}

// takesNothing1630 is the receive buffer the write rows' client sets before it
// connects (celeris#1630). "Peer takes nothing" was true of the client's
// application, not of its kernel: with the default buffer (tcp_rmem 131072)
// the kernel goes on accepting the response, about 96 KiB of it after the
// write-rate rule's baseline, which passes the first window (parkedMinAcked)
// and restarts the closing drain's clock, so the parked row always closed
// after two windows. With the buffer set before the connect, the advertised
// window is the small one from the first segment, the kernel takes a few KiB
// before the baseline and nothing after, and the rows test what they claim.
const takesNothing1630 = 4096

// row1430 is one state a connection can hold a deadline in: the engine's
// configuration, the connection's story, and the window the close must fall in
// (measured from t0, which the story returns; for a row with fromClock, from
// the engine's own clock for the state).
type row1430 struct {
	name     string
	async    bool
	h        stream.Handler
	mut      func(*resource.Config)
	drive    func(t *testing.T, addr string) (c net.Conn, t0 time.Time)
	earliest time.Duration
	latest   time.Duration
	trace    bool // print the per-walk trace when the close is outside the window (celeris#1630)
	// fromClock: the window runs from the engine's clock for the state (the
	// first value the sweep's trace read of writeSince, or of closeSince when
	// clockCls), not from t0; the stretch from t0 to the clock is printed.
	fromClock bool
	clockCls  bool
}

// rowMeter1630 measures the process and the machine over a write row
// (celeris#1630), so that a late close can be told apart: a 10 ms ticker
// goroutine's largest gap between two ticks (a gap of seconds is the process
// not running at all), the process's CPU time (getrusage), and the machine's
// total, idle and steal time from /proc/stat. A row with a ticker that kept
// time while the loop that held the connection did not walk is the engine's; a
// ticker gap of seconds, or a row with almost no CPU, is the runner's.
type rowMeter1630 struct {
	start              time.Time
	ru0                unix.Rusage
	cpu0               [8]uint64 // user nice system idle iowait irq softirq steal, in ticks
	stopc              chan struct{}
	done               chan struct{}
	maxGap             time.Duration
	maxGapAt, maxGapTo time.Time
}

func readCPU1630() (v [8]uint64) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return v
	}
	line := strings.SplitN(string(b), "\n", 2)[0]
	f := strings.Fields(line)
	for i := 0; i < 8 && i+1 < len(f); i++ {
		v[i], _ = strconv.ParseUint(f[i+1], 10, 64)
	}
	return v
}

func startRowMeter1630() *rowMeter1630 {
	m := &rowMeter1630{start: time.Now(), stopc: make(chan struct{}), done: make(chan struct{})}
	_ = unix.Getrusage(unix.RUSAGE_SELF, &m.ru0)
	m.cpu0 = readCPU1630()
	go func() {
		defer close(m.done)
		tk := time.NewTicker(10 * time.Millisecond)
		defer tk.Stop()
		prev := time.Now()
		for {
			select {
			case <-m.stopc:
				return
			case now := <-tk.C:
				if g := now.Sub(prev); g > m.maxGap {
					m.maxGap, m.maxGapAt, m.maxGapTo = g, prev, now
				}
				prev = now
			}
		}
	}()
	return m
}

// stop ends the meter and says what it saw, times relative to t0 (the row's
// request).
func (m *rowMeter1630) stop(t0 time.Time) string {
	close(m.stopc)
	<-m.done
	wall := time.Since(m.start)
	var ru unix.Rusage
	_ = unix.Getrusage(unix.RUSAGE_SELF, &ru)
	tv := func(r unix.Rusage) time.Duration {
		return time.Duration(r.Utime.Nano() + r.Stime.Nano())
	}
	proc := tv(ru) - tv(m.ru0)
	cpu1 := readCPU1630()
	var total uint64
	for i := range cpu1 {
		total += cpu1[i] - m.cpu0[i]
	}
	idle := cpu1[3] + cpu1[4] - m.cpu0[3] - m.cpu0[4]
	steal := cpu1[7] - m.cpu0[7]
	pct := func(x uint64) float64 {
		if total == 0 {
			return 0
		}
		return 100 * float64(x) / float64(total)
	}
	return fmt.Sprintf("over %v: ticker (10 ms) largest gap %v, from %v to %v after the request; process CPU %v (%.0f %% of one CPU); machine (%d CPUs) busy %.1f %%, idle %.1f %%, steal %.1f %% (%d of %d ticks)",
		wall.Round(time.Millisecond), m.maxGap.Round(time.Millisecond), m.maxGapAt.Sub(t0).Round(time.Millisecond), m.maxGapTo.Sub(t0).Round(time.Millisecond),
		proc.Round(time.Millisecond), 100*float64(proc)/float64(wall), runtime.NumCPU(), pct(total-idle-steal), pct(idle), pct(steal), steal, total)
}

// logTrace1430 prints the write rows' trace for connection a (celeris#1630).
// Three clocks: the client's (t0, the request sent; the time the test saw the
// close), the server's close itself (OnDisconnect in closeConn, wall and mono),
// and the walks (mono). A close MADE late has its server time late; one only
// DETECTED late has the server time in the window and the test's own
// time late. Each walk of the loop that held the connection is listed with
// what it read of the connection.
func (p *probe1430) logTrace1430(t *testing.T, log *closeLog1430, a string, t0, serverAt, seen time.Time) {
	t.Helper()
	m0 := mono.FromTime(t0)
	var serverMono int64
	if v, ok := log.mono.Load(a); ok {
		serverMono = v.(int64)
	}
	p.mu.Lock()
	ws := append([]walk1630(nil), p.trace[a]...)
	var loopWalks []int64
	if len(ws) > 0 {
		for l, at := range p.walkAt {
			if l.id == ws[0].loop {
				loopWalks = append(loopWalks, at...)
			}
		}
	}
	p.mu.Unlock()
	ms := func(m int64) string {
		if m == 0 {
			return "-"
		}
		return fmt.Sprintf("%.1f", float64(m-m0)/1e6)
	}
	t.Logf("celeris1630 TRACE %s: client sent at 0; server closed at %v (wall), %s ms (mono, OnDisconnect); the test saw it at %v; %d walks met it",
		a, serverAt.Sub(t0).Round(time.Millisecond), ms(serverMono), seen.Sub(t0).Round(time.Millisecond), len(ws))
	var gap, prev int64 = 0, m0
	n := 0
	for _, at := range loopWalks {
		if at < m0 {
			continue
		}
		n++
		gap = max(gap, at-prev)
		prev = at
	}
	t.Logf("celeris1630 TRACE %s: the holding loop's walks after the request: %d, longest gap %.1f ms", a, n, float64(gap)/1e6)
	for _, w := range ws {
		t.Logf("celeris1630 TRACE %s walk t=%s ms loop=%d writeSince=%s closeSince=%s baseline=%v closeAcked=%d pending=%d acked=%d snd_wnd=%d notsent=%d probes=%d backoff=%d",
			a, ms(w.at), w.loop, ms(w.ws), ms(w.cls), w.known, w.closeAcked, w.pending, w.acked, w.sndWnd, w.notsent, w.probes, w.backoff)
	}
}

// assertFromClock1630 judges a write row from the engine's own clock for the
// state (celeris#1630): the close (OnDisconnect, mono) minus the last value the
// sweep's trace read of the clock must lie in [earliest-slack1194,
// latest+lateness1194]. The stretch from the request to the clock is printed in
// the ROW line, red or green, and fails the row only at parkNever1630. The
// handler's times and what the loop thread ran and waited for are printed with
// it (the SCHED lines), and the per-walk trace when the row is red.
func (p *probe1430) assertFromClock1630(t *testing.T, r row1430, a string, t0, at, seen time.Time, log *closeLog1430, hc *handlerClock1630, rm *rowMeter1630) {
	t.Helper()
	m0 := mono.FromTime(t0)
	var closeMono int64
	if v, ok := log.mono.Load(a); ok {
		closeMono = v.(int64)
	}
	ck := p.clockOf(a)
	name := "the write clock (writeSince)"
	what := "close minus the engine's stamp (writeSince)"
	if r.clockCls {
		name = "the drain clock (closeSince)"
		what = "close minus the engine's close clock (closeSince)"
	}
	ms := func(ns int64) string { return fmt.Sprintf("%.0f", float64(ns)/1e6) }
	row := ""
	if rm != nil {
		row = rm.stop(t0)
	}
	red := false
	if ck.last == 0 {
		t.Logf("celeris1630 ROW %s: request-to-park: %s was never stamped at a walk that met the connection; %s", r.name, name, row)
		t.Errorf("the connection was closed and %s was never stamped at any walk that met it: the response was not parked, or no walk saw it (%d walks met it)", name, len(p.traceOf(a)))
		red = true
	} else {
		toClock, fromClock := ck.first-m0, closeMono-ck.last
		t.Logf("celeris1630 ROW %s: request-to-park %s ms (%s was first stamped that long after the request; %d value(s) at walks); stamp-to-first-walk %s ms; stamp-to-close %s ms; %s",
			r.name, ms(toClock), name, ck.distinct, ms(ck.lag), ms(fromClock), row)
		if d := time.Duration(toClock); d > parkNever1630 {
			t.Errorf("request-to-park %v: %s was stamped more than %v after the request, a park that never comes (the saved traces of celeris#1630 show 0.6 to 1 s)", d.Round(time.Millisecond), name, parkNever1630)
			red = true
		}
		if d := time.Duration(fromClock); d < r.earliest-slack1194 {
			t.Errorf("%s: %v, want no sooner than %v: a timeout that fired early", what, d.Round(time.Millisecond), r.earliest-slack1194)
			red = true
		} else if d > r.latest+lateness1194 {
			t.Errorf("%s: %v, want within %v of %v: a deadline the loop did not walk for in time", what, d.Round(time.Millisecond), lateness1194, r.latest)
			red = true
		}
		p.logSched1630(t, a, m0, ck, closeMono, hc, log)
	}
	if red {
		p.logTrace1430(t, log, a, t0, at, seen)
	}
}

func (p *probe1430) traceOf(a string) []walk1630 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.trace[a]
}

// logSched1630 prints the two fields the reader of celeris#1630's three traces
// named: when the handler was entered and returned (after the request), and
// what the holding loop's thread ran and waited for between the request and
// the first walk that saw the clock (about the stamp), and from there to the
// close, next to the whole process's CPU for the same stretches. A thread that
// ran less than the stretch lasted, with the process busy elsewhere, was
// waiting for a CPU.
func (p *probe1430) logSched1630(t *testing.T, a string, m0 int64, ck clock1630, closeMono int64, hc *handlerClock1630, log *closeLog1430) {
	t.Helper()
	ms := func(m int64) string {
		if m == 0 {
			return "-"
		}
		return fmt.Sprintf("%.1f", float64(m-m0)/1e6)
	}
	p.mu.Lock()
	start, okS := p.rowStart[ck.holder]
	stamp, okC := p.atClock[a]
	p.mu.Unlock()
	var closed sched1630
	if v, ok := log.sched.Load(a); ok {
		closed = v.(sched1630)
	}
	t.Logf("celeris1630 SCHED %s: the handler was entered at %s ms and returned at %s ms after the request; the clock was first stamped at %s ms; the close was at %s ms",
		a, ms(hc.enter.Load()), ms(hc.ret.Load()), ms(ck.first), ms(closeMono))
	if !okS || !okC {
		t.Logf("celeris1630 SCHED %s: no schedstat reading (row start %v, first walk that saw the clock %v)", a, okS, okC)
		return
	}
	t.Logf("celeris1630 SCHED %s: from the row's start (just before the request) to the first walk that saw the clock (%s ms after the request, %.1f ms after the stamp): %s",
		a, ms(stamp.atMono), float64(stamp.atMono-ck.first)/1e6, start.between(stamp))
	t.Logf("celeris1630 SCHED %s: from that walk to the close (OnDisconnect on thread %d, the holding loop's thread is %d): %s",
		a, closed.tid, stamp.tid, stamp.between(closed))
}

// TestDeadlinesAreMetOnALoopThatSkipsItsWalks1430: each row has one connection in
// the state, on a loop that holds nothing else and is idle (at least
// idleEmpties1381 empty rounds behind its last walk; a tick of the sweep timer
// restarts the count, so an idle loop never gets past a few tens) before the
// state is entered, so that whatever the loop does to wait longer is engaged. The row asserts that the connection is met by a walk (it is
// in liveConns) and closed within [earliest-50 ms, latest+200 ms]: the bounds of
// celeris#1194. The rows pass before the change; they are what keeps the
// deadline source of the new walk honest.
//
// The two write rows (the response parked, the closing drain) measure that
// window from the engine's own clock for the state (writeSince, closeSince, as
// the sweep's trace reads them), because the engine's promise starts when the
// unsent remainder is parked or the close is deferred. The stretch from the
// request to that clock includes the handler, the copy of the body into the
// write buffer and the loop thread's wait for a CPU, and it is printed in the
// row's line, not asserted (except for a park that never comes, parkNever1630).
// The row sees a loop that does not lower its next walk (the lowerNextDue mutant
// of celeris#1635) only while the park comes well before the loop's next walk at the cap.
func TestDeadlinesAreMetOnALoopThatSkipsItsWalks1430(t *testing.T) {
	big := make([]byte, 32<<20)
	h := handler1194{big: big}
	quiet := func(c *resource.Config) { c.ReadHeaderTimeout = -1 }
	rows := []row1430{
		{
			name: "http1 idle keep-alive (IdleTimeout 1 s)", h: h,
			mut: func(c *resource.Config) { quiet(c); c.IdleTimeout = time.Second },
			drive: func(t *testing.T, addr string) (net.Conn, time.Time) {
				c := dial1430(t, addr)
				getOK1430(t, c, bufio.NewReader(c), "/")
				return c, time.Now()
			},
			earliest: time.Second, latest: time.Second,
		},
		{
			name: "http1 stalled body (ReadTimeout 1 s)", h: h,
			mut: func(c *resource.Config) { quiet(c); c.ReadTimeout = time.Second },
			drive: func(t *testing.T, addr string) (net.Conn, time.Time) {
				c := dial1430(t, addr)
				if _, err := fmt.Fprint(c, "POST /up HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n"+string(make([]byte, 100))); err != nil {
					t.Fatal(err)
				}
				return c, time.Now()
			},
			earliest: time.Second, latest: time.Second,
		},
		{
			name: "http1 headers that stop (ReadHeaderTimeout 1 s)", h: h,
			mut: func(c *resource.Config) { c.ReadHeaderTimeout = time.Second },
			drive: func(t *testing.T, addr string) (net.Conn, time.Time) {
				c := dial1430(t, addr)
				t0 := time.Now()
				if _, err := fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\n"); err != nil {
					t.Fatal(err)
				}
				return c, t0
			},
			earliest: time.Second, latest: time.Second,
		},
		{
			name: "protocol not decided (ReadHeaderTimeout 1 s, Auto)", h: h,
			mut: func(c *resource.Config) {
				c.ReadHeaderTimeout = time.Second
				c.Protocol = engine.Auto
				c.DisableDeferAccept = true // the budget runs from the accept, not from the first byte
			},
			drive: func(t *testing.T, addr string) (net.Conn, time.Time) {
				c := dial1430(t, addr)
				return c, time.Now()
			},
			earliest: time.Second, latest: time.Second,
		},
		{
			name: "async keep-alive, headers that stop, armed by the dispatch goroutine (ReadHeaderTimeout 1 s)", async: true, h: asyncHandler1430{h},
			mut: func(c *resource.Config) { c.ReadHeaderTimeout = time.Second },
			drive: func(t *testing.T, addr string) (net.Conn, time.Time) {
				c := dial1430(t, addr)
				getOK1430(t, c, bufio.NewReader(c), "/a")
				// The deadline was cleared with the request; the next request's
				// first bytes arm it again, on the dispatch goroutine.
				t0 := time.Now()
				if _, err := fmt.Fprint(c, "GET /a HTTP/1.1\r\nHost: x\r\n"); err != nil {
					t.Fatal(err)
				}
				return c, t0
			},
			earliest: time.Second, latest: time.Second,
		},
		{
			name: "response parked, peer takes nothing (WriteTimeout 1 s)", h: h,
			mut: func(c *resource.Config) {
				quiet(c)
				c.WriteTimeout = time.Second
				c.Resources.SocketSend = 16 << 10
			},
			drive: func(t *testing.T, addr string) (net.Conn, time.Time) {
				c := dialRcvBuf885(t, addr, takesNothing1630)
				t0 := time.Now()
				if _, err := fmt.Fprint(c, "GET /big HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				return c, t0
			},
			// One window, from the park (writeSince): the rule's baseline at the
			// first walk after it, closed at the first walk a WriteTimeout later,
			// which is WriteTimeout plus two sweeps (1.05 s) by the rule's own
			// text; the bound is that and lateness1194. A loop that met the
			// parked response only at the safety cap (no lowering at armEpollOut)
			// takes its baseline up to a second late and closes about 2 s after
			// the park, outside it.
			earliest: time.Second, latest: time.Second, trace: true, fromClock: true,
		},
		{
			name: "closing drain, peer takes nothing (WriteTimeout 1 s)", h: h,
			mut: func(c *resource.Config) {
				quiet(c)
				c.WriteTimeout = time.Second
				c.Resources.SocketSend = 16 << 10
			},
			drive: func(t *testing.T, addr string) (net.Conn, time.Time) {
				c := dialRcvBuf885(t, addr, takesNothing1630)
				t0 := time.Now()
				if _, err := fmt.Fprint(c, "GET /big HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				return c, t0
			},
			// The drain's clock (closeSince) starts when the close is deferred,
			// after the handler returned and the tail was queued; with nothing
			// taken after the first sample it is closed at the first walk past
			// WriteTimeout from it. (A missed lowering at markClosing does not
			// show here: the walk at the safety cap still comes before the bound.)
			earliest: time.Second, latest: time.Second, trace: true, fromClock: true, clockCls: true,
		},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			h := r.h
			var hc *handlerClock1630
			if r.trace {
				hc = &handlerClock1630{inner: r.h}
				h = hc
			}
			eng, addr, p, log := startRows1430(t, r.async, h, r.mut)
			loops := eng.loopSnapshot()
			// Every loop idle: at least idleEmpties1381 empty rounds at its last walk,
			// which a tick has restarted, so the loop is in its waits between two ticks.
			for dl := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				ok := true
				for _, l := range loops {
					if p.idleRounds(l) < idleEmpties1381 {
						ok = false
					}
				}
				if ok {
					break
				}
				if time.Now().After(dl) {
					t.Fatalf("PREMISE: the loops did not reach %d empty rounds at a walk in 30 s", idleEmpties1381)
				}
			}
			if r.trace {
				p.mu.Lock()
				p.traceOn, p.walkAt, p.trace = true, map[*Loop][]int64{}, map[string][]walk1630{}
				p.clockCls, p.atClock, p.rowStart = r.clockCls, map[string]sched1630{}, map[int]sched1630{}
				for id, tid := range p.tid { // every loop has walked: the hook recorded its thread
					p.rowStart[id] = readSched1630(tid)
				}
				p.mu.Unlock()
			}
			var rm *rowMeter1630
			if r.trace {
				rm = startRowMeter1630()
			}
			c, t0 := r.drive(t, addr)
			a := c.LocalAddr().String()
			at := log.wait(t, a, r.latest+15*time.Second)
			seen := time.Now()
			got := at.Sub(t0)
			from := ""
			if r.fromClock {
				from = ", measured from the engine's clock"
			}
			t.Logf("celeris1430 %s: closed after %v from the request (window %v to %v%s)", r.name, got.Round(time.Millisecond), r.earliest, r.latest, from)
			if r.fromClock {
				p.assertFromClock1630(t, r, a, t0, at, seen, log, hc, rm)
			} else {
				if rm != nil {
					t.Logf("celeris1630 ROW %s: %s", r.name, rm.stop(t0))
				}
				if got < r.earliest-slack1194 {
					t.Errorf("closed after %v, want no sooner than %v: a timeout that fired early", got.Round(time.Millisecond), r.earliest-slack1194)
				}
				if got > r.latest+lateness1194 {
					t.Errorf("closed after %v, want within %v of %v: a deadline the loop did not walk for in time", got.Round(time.Millisecond), lateness1194, r.latest)
				}
				if r.trace && (got < r.earliest-slack1194 || got > r.latest+lateness1194) {
					p.logTrace1430(t, log, a, t0, at, seen)
				}
			}
			if n := p.metBy(a); n == 0 {
				t.Errorf("no walk found the connection in liveConns: it was closed by something that is not the sweep, or is not in the set the sweep walks")
			}
		})
	}
}

// TestConnectionThatArrivesOnALoopThatSkipsIsOnTime1430: a connection that keeps
// a loop's earliest deadline a second away (a ping every 250 ms, ReadTimeout 1
// s) is not what the next walk is waiting for once a newcomer comes in: six
// connections, which land on both loops, arrive after the loops have skipped
// walks for a while and each idles out at ReadTimeout after its request.
func TestConnectionThatArrivesOnALoopThatSkipsIsOnTime1430(t *testing.T) {
	_, addr, p, log := startRows1430(t, false, handler1194{big: nil}, func(c *resource.Config) {
		c.ReadHeaderTimeout = -1
		c.ReadTimeout = time.Second
	})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	t.Cleanup(func() { close(stop); wg.Wait() })
	var pings atomic.Int64
	for range 4 {
		c := dial1430(t, addr)
		br := bufio.NewReader(c)
		getOK1430(t, c, br, "/")
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(250 * time.Millisecond):
				}
				if _, err := fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					return
				}
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				pings.Add(1)
			}
		}()
	}
	time.Sleep(1500 * time.Millisecond) // the loops walk at their own pace meanwhile
	type probe struct {
		addr string
		t0   time.Time
	}
	var probes []probe
	for range 6 {
		c := dial1430(t, addr)
		getOK1430(t, c, bufio.NewReader(c), "/")
		probes = append(probes, probe{c.LocalAddr().String(), time.Now()})
		time.Sleep(70 * time.Millisecond)
	}
	for _, pr := range probes {
		at := log.wait(t, pr.addr, 20*time.Second)
		got := at.Sub(pr.t0)
		if got < time.Second-slack1194 || got > time.Second+lateness1194 {
			t.Errorf("the connection that arrived at %v after the pings began closed after %v, want within [%v, %v]",
				pr.t0.Format("15:04:05.000"), got.Round(time.Millisecond), time.Second-slack1194, time.Second+lateness1194)
		}
		if p.metBy(pr.addr) == 0 {
			t.Errorf("no walk found %s in liveConns", pr.addr)
		}
	}
	if pings.Load() == 0 {
		t.Error("PREMISE: the keep-alive connections never pinged")
	}
}

// TestLoopWithAnHTTP2ConnectionKeepsTheFloor1430: an HTTP/2 connection's request,
// write and header-block deadlines are set and moved off the loop's events
// (the stream manager's arm sites, a pool goroutine's write hint), so a loop
// that holds one is not skipped: it walks at the floor, as it always did. At
// least 25 walks in 1 s on the loop that holds the connection (the tick gives
// 40). Passes before the change.
func TestLoopWithAnHTTP2ConnectionKeepsTheFloor1430(t *testing.T) {
	eng, addr, p, _ := startRows1430(t, false, handler1194{big: nil}, func(c *resource.Config) { c.Protocol = engine.H2C })
	c := dial1430(t, addr)
	if _, err := io.WriteString(c, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00"); err != nil {
		t.Fatal(err)
	}
	loops := eng.loopSnapshot()
	var holder *Loop
	for dl := time.Now().Add(10 * time.Second); holder == nil; time.Sleep(5 * time.Millisecond) {
		for _, l := range loops {
			if p.held(l) > 0 {
				holder = l
			}
		}
		if time.Now().After(dl) {
			t.Fatal("PREMISE: no loop holds the HTTP/2 connection")
		}
	}
	time.Sleep(500 * time.Millisecond)
	before := p.liveWalks(holder)
	time.Sleep(time.Second) // the measurement window, not a synchronisation
	walks := p.liveWalks(holder) - before
	t.Logf("celeris1430: %d walks in 1 s by the loop that holds an HTTP/2 connection (the 25 ms tick gives 40)", walks)
	if walks < 25 {
		t.Errorf("the loop that holds an HTTP/2 connection walked %d times in 1 s, want at least 25: its deadlines have no event on the loop, so it keeps the floor", walks)
	}
}

// TestLoopWithADetachedConnectionKeepsTheFloor1430: a detached connection's idle
// deadline (SetWSIdleDeadline, a WebSocket's, an SSE stream's end) is stored from
// the middleware's goroutine with no event for the loop. The loop that holds one
// walks at the floor, and a deadline stored 200 ms ahead while the loop is idle
// is acted on within the tick that follows it. Passes before the change.
func TestLoopWithADetachedConnectionKeepsTheFloor1430(t *testing.T) {
	eng, addr, p, log := startRows1430(t, true, floorHandler885{}, func(c *resource.Config) { c.ReadHeaderTimeout = -1 })
	dc := dial1430(t, addr)
	if _, err := dc.Write([]byte("GET /detach HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	var h1 *conn.H1State
	select {
	case h1 = <-p.detached:
	case <-time.After(10 * time.Second):
		t.Fatal("PREMISE: no walk met the detached connection within 10 s")
	}
	var holder *Loop
	for _, l := range eng.loopSnapshot() {
		if p.held(l) > 0 {
			holder = l
		}
	}
	if holder == nil {
		t.Fatal("PREMISE: no loop holds the detached connection")
	}
	time.Sleep(500 * time.Millisecond)
	before := p.liveWalks(holder)
	time.Sleep(time.Second) // the measurement window, not a synchronisation
	walks := p.liveWalks(holder) - before
	t.Logf("celeris1430: %d walks in 1 s by the loop that holds a detached connection (the 25 ms tick gives 40)", walks)
	if walks < 25 {
		t.Errorf("the loop that holds a detached connection walked %d times in 1 s, want at least 25: its idle deadline is stored off the loop, so it keeps the floor", walks)
	}
	const lead = 200 * time.Millisecond
	deadline := time.Now().Add(lead)
	h1.IdleDeadlineNs.Store(mono.FromTime(deadline))
	at := log.wait(t, dc.LocalAddr().String(), 10*time.Second)
	if late := at.Sub(deadline); late > lead+100*time.Millisecond {
		t.Errorf("the detached connection was reaped %v after its idle deadline, want within %v", late.Round(time.Millisecond), lead+100*time.Millisecond)
	}
}
