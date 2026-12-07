//go:build linux

package epoll

// celeris#1381. An epoll loop with nothing to serve wakes about 650 times a
// second: each tick of the 25 ms sweep timer restarts the backoff of its wait
// (TestSweepTickRestartsTheIdleBackoff1194), so between two ticks it waits 1 ms
// ten times and then 2 ms, and never reaches the 4 ms of its longest tier. A
// longer wait for such a loop was tried and removed: request latency comes
// before idle CPU, and the first request after an idle period is answered as in
// v1.5.11.
//
// What these tests guard: a loop that has been idle for a while keeps its short
// wait (TestIdleLoopKeepsTheShortWait1381), and everything that is seen within a
// few milliseconds by a loop that is idle is seen as promptly (a context cancel,
// a pause, an accept, an adopt, a driver registration, a connection that arrives
// and goes), with the deadlines of a connection that arrives on an idle loop met
// on time. They are written against the loop's own identifiers only (the sweep
// hook, consecutiveEmpty).
//
// A bound on a lag is taken on the MEDIAN of several cycles, and the cycle starts
// right after a sweep tick: one stalled cycle does not move a median.
//
// WHAT THESE TESTS DO NOT CATCH. A rate is counted over a window of seconds as
// the rounds the loop itself made (its own count of empty rounds, read at its
// sweeps: idleWaitRate1381), not as the thread's voluntary context switches,
// which include every other time the thread blocked. A thread that blocks
// elsewhere is not seen; an epoll_wait that returns on a signal and is retried is
// not counted. The loop is read through the sweep hook, which an empty loop hits
// at every tick.

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// idleStat1381 is what the sweep hook records about one loop, from the loop's
// own thread.
type idleStat1381 struct {
	tid        atomic.Int64 // the loop's thread, for /proc/self/task/<tid>
	ticks      atomic.Int64 // sweeps made
	empties    atomic.Int64 // consecutiveEmpty at the last sweep
	idleRun    atomic.Int64 // sweeps in a row with at least idleEmpties1381 empty rounds behind them
	liveSweeps atomic.Int64 // sweeps made while the loop held a connection
	maxWait    atomic.Int64 // the longest adaptiveTimeoutMs(1), in ms, read at a sweep with at least idleEmpties1381 empty rounds behind it

	mu      sync.Mutex
	samples []waitSample1381 // one per sweep, in order
}

// waitSample1381 is what the sweep hook reads at one sweep: the loop's count of
// consecutive empty rounds, and when.
type waitSample1381 struct {
	at      time.Time
	empties uint32
}

type idleProbe1381 struct{ stats sync.Map } // *Loop -> *idleStat1381

func (p *idleProbe1381) of(l *Loop) *idleStat1381 {
	if s, ok := p.stats.Load(l); ok {
		return s.(*idleStat1381)
	}
	s, _ := p.stats.LoadOrStore(l, &idleStat1381{})
	return s.(*idleStat1381)
}

// probe1381 installs the sweep hook for the test. The hook is global, and the
// tests of this file do not run in parallel.
func probe1381(t *testing.T) *idleProbe1381 {
	t.Helper()
	p := &idleProbe1381{}
	h := func(l *Loop) {
		s := p.of(l)
		s.tid.Store(int64(unix.Gettid()))
		s.ticks.Add(1)
		s.empties.Store(int64(l.consecutiveEmpty))
		if l.consecutiveEmpty >= idleEmpties1381 {
			s.idleRun.Add(1)
		} else {
			s.idleRun.Store(0)
		}
		if l.consecutiveEmpty >= idleEmpties1381 { // the loop's own thread: the wait tier it is about to take
			if w := int64(l.adaptiveTimeoutMs(1)); w > s.maxWait.Load() {
				s.maxWait.Store(w)
			}
		}
		s.mu.Lock()
		s.samples = append(s.samples, waitSample1381{at: time.Now(), empties: l.consecutiveEmpty})
		s.mu.Unlock()
		if len(l.liveConns) > 0 {
			s.liveSweeps.Add(1)
		}
	}
	testHookCheckTimeouts.Store(&h)
	t.Cleanup(func() { testHookCheckTimeouts.Store(nil) })
	return p
}

// idleEmpties1381 is how many empty rounds in a row a loop must have had at a
// sweep to be "idle" for these tests. A tick of the sweep timer restarts the
// count, so an idle loop reads about 15 to 17 at a tick (ten waits of 1 ms and
// about seven of 2 ms in 25 ms); a loop that is woken by something else at
// every round reads 0 or 1. Five is clear of both, and a round is at least 1 ms,
// so it holds on a slow runner too.
const idleEmpties1381 = 5

// idleSweeps1381 is how many sweeps in a row must have read idleEmpties1381 for a
// loop to count as idle: three ticks, 75 ms with nothing but the timer.
const idleSweeps1381 = 3

// waitIdle1381 returns once every loop has made idleSweeps1381 sweeps in a row
// with at least idleEmpties1381 empty rounds behind each, which is a loop that
// has nothing to serve but its own timer. The loops make those sweeps
// themselves (the timer ticks whatever else is going on), so this is a wait for
// an event, not a sleep.
func waitIdle1381(t *testing.T, p *idleProbe1381, loops []*Loop) {
	t.Helper()
	for dl := time.Now().Add(30 * time.Second); time.Now().Before(dl); time.Sleep(2 * time.Millisecond) {
		ok := true
		for _, l := range loops {
			if p.of(l).idleRun.Load() < idleSweeps1381 {
				ok = false
				break
			}
		}
		if ok {
			return
		}
	}
	t.Fatalf("the loops did not make %d idle sweeps (at least %d empty rounds each) in a row in 30 s", idleSweeps1381, idleEmpties1381)
}

// afterTick1381 waits until loop l has made a sweep that left it idle, and
// returns at once after it: the loop is then at the start of a wait, with its
// next sweep and its next timeout a full period away.
func afterTick1381(t *testing.T, p *idleProbe1381, l *Loop) {
	t.Helper()
	s := p.of(l)
	seen := s.ticks.Load()
	for dl := time.Now().Add(30 * time.Second); time.Now().Before(dl); time.Sleep(200 * time.Microsecond) {
		if s.ticks.Load() != seen && s.empties.Load() >= idleEmpties1381 {
			return
		}
	}
	t.Fatalf("loop %d made no sweep in 30 s", l.id)
}

func median1381(d []time.Duration) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[len(s)/2]
}

// idleWaitRate1381 is the rate at which a loop, in the window that starts at from
// and lasts at most window, went round its loop and so returned from epoll_wait,
// from the loop's own count: each round of the loop makes one wait, and a round
// that collected nothing adds one to consecutiveEmpty (loop.go, "Adaptive
// timeout tracking"). A round whose only event is the sweep timer's tick resets
// the count, and the sweep that tick runs reads it from the loop's thread before
// that, so the sample of a tick is the empty rounds since the previous tick's
// round: those and the previous tick's round are the rounds between the two
// samples, count+1 of them. The rate is those rounds over the time between the
// first sample of the window and the last. It reports false when a sample of the
// window shows a count below idleEmpties1381 (a round had another event: the
// loop was not idle, and the rate cannot be read from the count), or the window
// holds fewer than two sweeps a second apart. Three windows in a row with events
// end the test in a failure, not in a rate.
//
// A sweep that a gate hit makes between two ticks (loop.go, the gate: only when a
// tick is late) is read as one more tick, which counts the rounds before it twice;
// the rate is read against a floor far below it, so that overcount is not seen.
//
// This replaces the loop thread's voluntary context switches (/proc/self/task/
// <tid>/status), which the test used to bound: they are the loop's waits plus
// every other time the thread blocked (the same method failed the io_uring idle
// test twice on CI, celeris#1336 and celeris#1484). Over 20 runs of this test in
// a container the loops' own count was 18 or 19 rounds in 2 s and the thread's
// switches 21 to 40 in the same windows. The switches are still logged, not
// asserted.
//
// What the test no longer catches: a thread that blocks somewhere other than in
// the loop's own rounds (a lock, a channel, a syscall inside a handler), because
// only rounds are counted; and an epoll_wait that returns on a signal (EINTR)
// and is retried, which is not counted as a round. The logged switches would
// show both. It also reads the loop through the sweep hook, which runs when
// sweepDue says a walk is due: an idle loop holds no connection, and sweepDue
// is true for a loop with none (len(liveConns) == 0), so the hook is hit at
// every tick; if an empty loop is ever allowed to skip its walk, the hook goes
// quiet and this test ends in the failure below, not in a pass.
func idleWaitRate1381(p *idleProbe1381, l *Loop, from time.Time, window time.Duration) (rate float64, rounds uint32, ok bool) {
	s := p.of(l)
	s.mu.Lock()
	defer s.mu.Unlock()
	var first, last *waitSample1381
	for i := range s.samples {
		x := &s.samples[i]
		if x.at.Before(from) || x.at.After(from.Add(window)) {
			continue
		}
		// Every sample of the window must show a loop that stayed idle: its count
		// of empty rounds at a tick is at least idleEmpties1381. A loop that is
		// woken at every round by something that is not the timer keeps the count
		// at 0 or 1, which would read as a rate of nothing; it is not a window to
		// count in.
		if x.empties < idleEmpties1381 {
			return 0, 0, false
		}
		if first != nil {
			rounds += x.empties + 1
		}
		if first == nil {
			first = x
		}
		last = x
	}
	if first == nil || last.at.Sub(first.at) < window/2 {
		return 0, 0, false
	}
	return float64(rounds) / last.at.Sub(first.at).Seconds(), rounds, true
}

// TestIdleWaitRateReadsOnlyAnIdleLoop1381 pins what idleWaitRate1381 accepts, on
// samples it is given: a loop whose count of empty rounds is reset at each tick
// reads as the rounds between the ticks; a count that stays at 0 or 1 (a loop
// woken at every round by something that is not the timer, which reads as a rate
// of nothing if a window of such samples were accepted) or one that falls below
// the idle count once (an event reset it) and a window with too few sweeps are
// not a reading.
func TestIdleWaitRateReadsOnlyAnIdleLoop1381(t *testing.T) {
	from := time.Now()
	read := func(empties []uint32, step time.Duration) (float64, uint32, bool) {
		p := &idleProbe1381{}
		l := &Loop{}
		s := p.of(l)
		for i, e := range empties {
			s.samples = append(s.samples, waitSample1381{at: from.Add(time.Duration(i) * step), empties: e})
		}
		return idleWaitRate1381(p, l, from, 2*time.Second)
	}
	same := func(n uint32) []uint32 {
		out := make([]uint32, 20)
		for i := range out {
			out[i] = n
		}
		return out
	}
	// 20 ticks 100 ms apart, each after 16 empty rounds: 19 intervals of 17 rounds
	// in 1.9 s, about 170 a second.
	if rate, rounds, ok := read(same(16), 100*time.Millisecond); !ok || rounds != 19*17 || rate < 165 || rate > 175 {
		t.Errorf("an idle loop with 16 empty rounds at each tick read (rate %.1f, rounds %d, ok %v), want %d rounds, about 170 a second", rate, rounds, ok, 19*17)
	}
	// A count that rises from one tick to the next is no growth of one count: the
	// tick reset it in between.
	rise := same(16)
	rise[5], rise[6] = 16, 17
	if _, rounds, ok := read(rise, 100*time.Millisecond); !ok || rounds != 19*17+1 {
		t.Errorf("a count that rose by one between two ticks read %d rounds (ok %v), want %d: each sample of a tick is the rounds since the last tick", rounds, ok, 19*17+1)
	}
	if _, _, ok := read(same(1), 100*time.Millisecond); ok {
		t.Error("a count held at 1 was accepted as a window: a loop woken at every round reads as a rate of nothing")
	}
	if _, _, ok := read(same(0), 100*time.Millisecond); ok {
		t.Error("a count held at 0 was accepted as a window")
	}
	fell := same(16)
	fell[10] = 2
	if _, _, ok := read(fell, 100*time.Millisecond); ok {
		t.Error("a count that fell to 2 was accepted as a window")
	}
	if _, _, ok := read(same(16)[:3], 100*time.Millisecond); ok {
		t.Error("a window of three sweeps 0.2 s apart was accepted")
	}
}

// idleWaitFloor1381 is the least rate, per second, at which an idle loop goes
// round: it waits 1 ms or 2 ms between two ticks of the sweep timer, which
// restarts the backoff (about 650 rounds a second; the 4 ms tier, which a loop
// that counted a tick as idle reached, gives about 250). A loop that takes a long
// wait with nothing to serve goes round about 10 times a second. The floor sits
// between them.
const idleWaitFloor1381 = 100

// idleWaitMaxMs1381 is the longest wait, in milliseconds, an idle loop may take:
// the 4 ms of its idlest tier (the loop reads the 2 ms tier at its ticks). idleTickFloor1381 is the least number of sweep
// timer ticks a second an idle loop makes: the timer ticks every 25 ms (40 a
// second), and a loop that ticked it at 100 ms makes 10.
const (
	idleWaitMaxMs1381 = 4
	idleTickFloor1381 = 20
)

// TestIdleLoopKeepsTheShortWait1381 fails on a loop that waits longer than the
// 4 ms of v1.5.11 once it has been idle for a while: three idle loops, counted
// for 2 s once every one of them has made idleSweeps1381 idle sweeps in a row, go
// round at least idleWaitFloor1381 times a second. It reads the rounds with
// idleWaitRate1381. A window with an event in it is taken again, up to three times.
func TestIdleLoopKeepsTheShortWait1381(t *testing.T) {
	p := probe1381(t)
	r := start886(t, 3, 0, false)
	loops := r.e.loopSnapshot()
	waitIdle1381(t, p, loops)
	const window = 2 * time.Second
	var rates []float64
	var rounds []uint32
	var ticks []int64
	for attempt := 0; attempt < 3; attempt++ {
		from := time.Now()
		ticks0 := make([]int64, len(loops))
		for i, l := range loops {
			ticks0[i] = p.of(l).ticks.Load()
		}
		time.Sleep(window) // the measurement window, not a synchronisation
		rates, rounds, ticks = rates[:0], rounds[:0], ticks[:0]
		for i, l := range loops {
			ticks = append(ticks, p.of(l).ticks.Load()-ticks0[i])
		}
		complete := true
		for _, l := range loops {
			rate, n, ok := idleWaitRate1381(p, l, from, window)
			if !ok {
				complete = false
				break
			}
			rates, rounds = append(rates, rate), append(rounds, n)
		}
		if complete {
			break
		}
		rates = nil
		waitIdle1381(t, p, loops)
	}
	if rates == nil {
		t.Fatalf("no window of %v in three tries was one in which every loop stayed idle (its count of empty rounds at or above %d at every sweep, and two sweeps a second apart): events reached an idle loop, or the sweep hook did not run", window, idleEmpties1381)
	}
	t.Logf("celeris1381 SHORT-WAIT %d idle loops, rounds of the loop (epoll waits) in %v: %v, a second: %.1f (floor %d per second per loop); sweep timer ticks: %v (floor %d per second); longest wait tier read at a sweep: %d ms (at most %d)",
		len(loops), window, rounds, rates, idleWaitFloor1381, ticks, idleTickFloor1381, p.of(loops[0]).maxWait.Load(), idleWaitMaxMs1381)
	for i, l := range loops {
		if w := p.of(l).maxWait.Load(); w < 1 || w > idleWaitMaxMs1381 {
			t.Errorf("loop %d: the longest wait tier read at an idle sweep (at least %d empty rounds) was %d ms, want 1 to %d: it takes a wait longer than 4 ms with nothing to serve", i, idleEmpties1381, w, idleWaitMaxMs1381)
		}
		if rate := float64(ticks[i]) / window.Seconds(); rate < idleTickFloor1381 {
			t.Errorf("loop %d: its sweep timer ticked %.0f times a second while idle, want at least %d (it ticks every 25 ms): the timer is slower than v1.5.11's", i, rate, idleTickFloor1381)
		}
	}
	for i, rate := range rates {
		if rate < idleWaitFloor1381 {
			t.Errorf("loop %d went round %.0f times a second while idle, want at least %d: it waits longer than 4 ms with nothing to serve",
				i, rate, idleWaitFloor1381)
		}
	}
}

// A cancelled context ends an idle engine within idleStopBound1381 (median of
// several stops, each right after a tick). The idle shutdown takes about 4.5 ms
// (the loop sees the cancel at the end of its 4 ms wait); a loop that took a
// long wait with no wake of its own would take the rest of it.
const idleStopBound1381 = 30 * time.Millisecond

func TestIdleShutdownIsPrompt1381(t *testing.T) {
	const cycles = 3
	var lags []time.Duration
	for range cycles {
		p := probe1381(t)
		r := start886(t, 2, 0, false)
		loops := r.e.loopSnapshot()
		waitIdle1381(t, p, loops)
		afterTick1381(t, p, loops[0])
		t0 := time.Now()
		if err := r.stop(t); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		lags = append(lags, time.Since(t0))
		testHookCheckTimeouts.Store(nil)
	}
	t.Logf("celeris1381 IDLE-SHUTDOWN (cancel to Listen returning, right after a tick): %v, median %v, bound %v", lags, median1381(lags), idleStopBound1381)
	if m := median1381(lags); m > idleStopBound1381 {
		t.Errorf("an idle engine took a median of %v to stop, want at most %v: a context cancel is not seen by an idle loop within its wait", m, idleStopBound1381)
	}
}

// A pause reaches a loop in its wait: the listener of every loop is closed
// within idlePauseBound1381 (median of several cycles, each right after a tick).
// DisableDeferAccept (start886) makes the pause close at once.
const idlePauseBound1381 = 30 * time.Millisecond

func TestBeginPauseAcceptReachesALoopThatIsIdle1381(t *testing.T) {
	const cycles = 3
	p := probe1381(t)
	r := start886(t, 2, 0, false)
	loops := r.e.loopSnapshot()
	port := portOf895(t, r.e.Addr())
	var lags []time.Duration
	for range cycles {
		waitIdle1381(t, p, loops)
		afterTick1381(t, p, loops[0])
		lags = append(lags, pauseLag886(t, r.e, port, len(loops), 3*time.Second))
	}
	t.Logf("celeris1381 IDLE-PAUSE (BeginPauseAccept to no listener, right after a tick): %v, median %v, bound %v", lags, median1381(lags), idlePauseBound1381)
	if m := median1381(lags); m > idlePauseBound1381 {
		t.Errorf("a pause took a median of %v to reach an idle loop, want at most %v: BeginPauseAccept does not wake an idle loop", m, idlePauseBound1381)
	}
}

// ok1381 sends one request on a new connection and returns the time to the
// complete response.
func ok1381(t *testing.T, addr string) time.Duration {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	t0 := time.Now()
	if _, err := fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	_ = resp.Body.Close()
	d := time.Since(t0)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	return d
}

// The first connection after a long idle is accepted and answered without
// waiting for the end of a wait: it is an epoll event of the listener.
const idleFirstBound1381 = 40 * time.Millisecond

func TestFirstRequestAfterIdleIsNotStalled1381(t *testing.T) {
	const requests = 3
	p := probe1381(t)
	r := start886(t, 2, 0, false)
	loops := r.e.loopSnapshot()
	addr := r.e.Addr().String()
	var lat []time.Duration
	for range requests {
		waitIdle1381(t, p, loops)
		afterTick1381(t, p, loops[0])
		lat = append(lat, ok1381(t, addr))
	}
	t.Logf("celeris1381 FIRST-REQUEST after idle: %v, median %v, bound %v", lat, median1381(lat), idleFirstBound1381)
	if m := median1381(lat); m > idleFirstBound1381 {
		t.Errorf("the first request after an idle took a median of %v, want at most %v", m, idleFirstBound1381)
	}
}

// liveSweepsAtMost1381 is the most walks of its connections that a loop with
// nothing due makes in the window of these tests (a second): the safety cap of
// celeris#1430 gives one, and a timeout that is short gives two. The 25 ms timer
// that the loop keeps would give 40.
const liveSweepsAtMost1381 = 6

// liveSweeps1381 holds one keep-alive connection open on the engine for window
// and returns the sweeps made, by the loop that holds it, in that time.
func liveSweeps1381(t *testing.T, p *idleProbe1381, addr string, window time.Duration) int64 {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	_ = resp.Body.Close()
	var before int64
	p.stats.Range(func(_, v any) bool { before += v.(*idleStat1381).liveSweeps.Load(); return true })
	time.Sleep(window) // the measurement window, not a synchronisation
	var after int64
	p.stats.Range(func(_, v any) bool { after += v.(*idleStat1381).liveSweeps.Load(); return true })
	return after - before
}

// A loop that holds a connection no longer walks it at every 25 ms tick (it did,
// after a long idle as before it: celeris#1381 kept the 25 ms timer for any
// connection). The timer still ticks, and the loop still wakes at it (a longer
// wait is celeris#1430 part W), but the walk of the loop's connections is made
// when something is due: here nothing is, for seconds, so at most a few in a
// second, the safety cap. That a deadline is still met on time after the skipped
// walks is TestIdleTimeoutOfAConnectionAfterAnIdleIsOnTime1381 and the rows of
// TestDeadlinesAreMetOnALoopThatSkipsItsWalks1430, and that a loop that holds an
// HTTP/2 or a detached connection keeps the 25 ms walk is
// TestLoopWithAnHTTP2ConnectionKeepsTheFloor1430 and
// TestLoopWithADetachedConnectionKeepsTheFloor1430.
func TestLoopWalksItsConnectionsWhenDueAfterAnIdle1381(t *testing.T) {
	p := probe1381(t)
	r := start886(t, 2, 0, false)
	loops := r.e.loopSnapshot()
	waitIdle1381(t, p, loops)
	const window = time.Second
	n := liveSweeps1381(t, p, r.e.Addr().String(), window)
	t.Logf("celeris1381 LIVE-SWEEPS: %d walks in %v by the loop that holds one keep-alive connection (idle sweeps before it), want at most %d (the 25 ms timer gives 40)",
		n, window, liveSweepsAtMost1381)
	if n > liveSweepsAtMost1381 {
		t.Errorf("the loop that held a connection with nothing due walked it %d times in %v, want at most %d: the walk is made when something is due, not at every tick", n, window, liveSweepsAtMost1381)
	}
}

// A deadline set on a connection that arrives after a long idle is kept: an
// IdleTimeout of 1 s closes it at 1 s plus one sweep period (the bounds of
// celeris#1194).
func TestIdleTimeoutOfAConnectionAfterAnIdleIsOnTime1381(t *testing.T) {
	p := probe1381(t)
	eng, addr, closed := start1194(t, func(c *resource.Config) { c.IdleTimeout = time.Second })
	waitIdle1381(t, p, eng.loopSnapshot())
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("first response: %v", err)
	}
	_ = resp.Body.Close()
	closeWithin1194(t, "idle keep-alive conn after an idle loop (IdleTimeout 1 s)", closed, time.Now(), time.Second, time.Second)
}

// A connection that is reset before the loop has looked at it, while the loop
// is in its wait, leaves nothing behind: the engine counts no connection
// afterwards, and the next request is answered at once.
func TestConnectionResetWhileTheLoopIsIdle1381(t *testing.T) {
	p := probe1381(t)
	r := start886(t, 2, 0, false)
	loops := r.e.loopSnapshot()
	addr := r.e.Addr().String()
	waitIdle1381(t, p, loops)
	afterTick1381(t, p, loops[0])
	for range 8 {
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		_ = c.(*net.TCPConn).SetLinger(0) // close sends an RST
		_ = c.Close()
	}
	for dl := time.Now().Add(5 * time.Second); r.e.Metrics().ActiveConnections != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(dl) {
			t.Fatalf("the engine still counts %d connections 5 s after every one was reset", r.e.Metrics().ActiveConnections)
		}
	}
	if d := ok1381(t, addr); d > 10*idleFirstBound1381 {
		t.Errorf("the request after the resets took %v", d)
	}
}

// A connection handed over by the other engine (an adopt) after a long idle is
// served at once, and its deadlines are in the next walk's due time (the idle
// timeout of 1 s walks it a few times in the second, not at every tick).
func TestAdoptedConnectionAfterAnIdleIsServed1381(t *testing.T) {
	p := probe1381(t)
	eng, _, _ := start1194(t, func(c *resource.Config) { c.IdleTimeout = time.Second })
	loops := eng.loopSnapshot()
	waitIdle1381(t, p, loops)
	afterTick1381(t, p, loops[0])
	client, fd := adoptPair658(t)
	if err := eng.AdoptConn(fd, engine.Carryover{}); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("AdoptConn: %v", err)
	}
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	t0 := time.Now()
	if _, err := fmt.Fprint(client, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("response on the adopted connection: %v", err)
	}
	_ = resp.Body.Close()
	if d := time.Since(t0); d > 10*idleFirstBound1381 {
		t.Errorf("the adopted connection's first response took %v", d)
	}
	var before int64
	p.stats.Range(func(_, v any) bool { before += v.(*idleStat1381).liveSweeps.Load(); return true })
	time.Sleep(time.Second) // the measurement window, not a synchronisation
	var after int64
	p.stats.Range(func(_, v any) bool { after += v.(*idleStat1381).liveSweeps.Load(); return true })
	t.Logf("celeris1381 ADOPT-SWEEPS: %d walks in 1 s by the loop that holds the adopted connection, want at most %d", after-before, liveSweepsAtMost1381)
	if after-before > liveSweepsAtMost1381 {
		t.Errorf("the loop that holds the adopted connection walked it %d times in 1 s, want at most %d: the walk is made when something is due", after-before, liveSweepsAtMost1381)
	}
}

// A driver connection registered on an idle loop receives its bytes at once.
func TestDriverConnectionOnAnIdleLoopReceives1381(t *testing.T) {
	p := probe1381(t)
	eng, stop := newTestEngine(t)
	t.Cleanup(stop)
	loops := eng.loopSnapshot()
	waitIdle1381(t, p, loops)
	afterTick1381(t, p, loops[0])
	wl := eng.WorkerLoop(0)
	local, peer := socketpairNonblocking(t)
	t.Cleanup(func() { _ = unix.Close(local); _ = unix.Close(peer) })
	got := make(chan struct{}, 1)
	if err := wl.RegisterConn(local, func([]byte) {
		select {
		case got <- struct{}{}:
		default:
		}
	}, func(error) {}); err != nil {
		t.Fatalf("RegisterConn: %v", err)
	}
	t0 := time.Now()
	if _, err := unix.Write(peer, []byte{'x'}); err != nil {
		t.Fatalf("write peer: %v", err)
	}
	select {
	case <-got:
		d := time.Since(t0)
		t.Logf("celeris1381 DRIVER-RECV on an idle loop: %v", d)
		if d > 10*idleFirstBound1381 {
			t.Errorf("a driver connection registered on an idle loop took %v to receive its first byte", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the registered driver connection received nothing in 5 s")
	}
	if err := wl.UnregisterConn(local); err != nil {
		t.Fatalf("UnregisterConn: %v", err)
	}
}
