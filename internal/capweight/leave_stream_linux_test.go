//go:build linux

package capweight

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/platform"
)

// What a stream of dials meets while the paused members of a group Leave (item 98,
// celeris#1758, the msa2 failures of the validation lane: a dial that connects,
// writes its request and gets an RST, with no engine having accepted it, in the
// io_uring-to-epoll switch, at the end of the outgoing engine's listener linger).
//
// The group is the pause-only model of a host with no capacity difference (msa2's
// class): M outgoing members listen first and are Paused by the production Pause
// (a program with weight 0 for them); M incoming members join one at a time with
// the production Listen, as epoll's loops do; the outgoing members keep accepting
// for a linger and then close the way the io_uring worker does
// (closeListenerAfterDrain, worker.go: drain the accept queue until EAGAIN, then
// Leave, then close the descriptor). Four dialers open a new connection each
// (127.0.0.1 only: a plain TCP stream, no root, no CAP_NET_RAW, no skip), write a
// short request, read the response and close; each dial is classified as the lane's
// swlDialer does: refused at connect (a connect error), set up then reset (connect
// ok, then a write or read RST, or an EOF before any response byte), timeout, ok.
//
// TestLeaveStream measures two schedules (the outgoing members Leave one at a
// time; all of them at once, from one start barrier as the workers do at their
// shared deadline) at two group sizes (16 as on msa2, and 3), one fresh group per
// cycle, and PRINTS the counts (lines that start with "leavestream"). It asserts
// nothing about the rate unless CELERIS_LEAVESTREAM_ASSERT=1, when any
// set-up-then-reset dial fails it. TestLeaveStreamW2Probe puts the window between
// the shutdown of a leaving member and the attach after it under a stream of dials
// without any timing luck (the attach seam runs the dials in that window): its cases
// 2+2, 3+3 and 16+16 are ASSERTED (no dial to a paused member inside the shown window);
// 3+1 and 1+1 are report-only (the residual of a group with one incoming member, and no
// window by construction). TestLeaveStreamW6AttachThroughAShutDownMember asks whether
// an attach made through a member that is shut down but not closed reaches the real
// group, and is ASSERTED: it fails on forms A and B. Two unit tests of the fix, in
// leave_fix_linux_test.go (a file that only the fix compiles), cover liveFrom and the
// give-up of an attach (a member shut down between the test and the setsockopt).
//
// CELERIS_LEAVESTREAM_FORM names the build under test in the printed lines
// (default "unset"; A, B or C, see lsFormChecked); CELERIS_LEAVESTREAM_CYCLES sets the cycles per size and
// schedule (default 200 at 16 members, 150 at 3, 20 under -short);
// CELERIS_LEAVESTREAM_DIALPAUSE_US the pause of a dialer between dials (default 5000);
// CELERIS_LEAVESTREAM_DIALERS the number of dialers (default 4, the validation lane's).

const (
	lsEnvAssert    = "CELERIS_LEAVESTREAM_ASSERT"
	lsEnvForm      = "CELERIS_LEAVESTREAM_FORM"
	lsEnvCycles    = "CELERIS_LEAVESTREAM_CYCLES"
	lsEnvDialPause = "CELERIS_LEAVESTREAM_DIALPAUSE_US"
	lsEnvDialers   = "CELERIS_LEAVESTREAM_DIALERS"

	lsDialers   = 4                     // D of the validation lane
	lsSeqGap    = 4 * time.Millisecond  // spacing of the one-at-a-time schedule
	lsPre       = 50 * time.Millisecond // dials before the first Leave: the control phase
	lsPost      = 50 * time.Millisecond // dials after the last Leave
	lsStrand    = 2 * time.Second       // a dial or a response that takes longer is a timeout
	lsMaxFails  = 60                    // failure lines printed per measurement
	lsHandlerTO = 2 * time.Second       // a connection that never sends its request
	lsBacklog   = 4096                  // as the engines' listen(2)
	lsPause     = 5 * time.Millisecond  // a dialer's pause between dials
	lsJoinWait  = 10 * time.Second      // a member that does not join in this time ends the cycle
	lsDrainWait = 30 * time.Second      // a member that does not leave in this time ends the cycle
)

func lsEnvInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// lsDetected is the form of the code under test, found by what it does, with two
// observations of a small pause-only group, both made once per run of the file:
//
//   - one Leave of a paused member of a 2+2 group makes one attach of the final
//     program in form A (9cf7a2e2) and two in forms B and C (the bridge program before
//     the shutdown, then the final one); the attach seam counts them;
//   - the W6 scenario in miniature (lsSteers): after Pause(a), a shutdown of a from
//     outside and Pause(d), does the real group steer as the model says? Forms A and B
//     attach through the member that is shut down (a private group of one: no); form C,
//     the fix (liveFrom asks the kernel, attachLive), attaches through a member it
//     counts (yes).
//
// So 1 attach and no steering is A, 2 attaches and no steering is B (the bridge, not
// the liveFrom test) and 2 attaches and steering is C. Any other pair is "?" and fails
// every test of the file that checks the form, with or without CELERIS_LEAVESTREAM_FORM.
// A detection that did not finish (a setup step called t.Fatalf, which ends the goroutine
// of the first test that ran the Once, and sync.Once still counts it as done) is "!": the
// form is set to "!" before the first step, so every later test fails with that reason
// instead of finding an empty form, which every name would match as a prefix.
var (
	lsDetectedOnce    sync.Once
	lsDetectedForm    string
	lsDetectedN       int
	lsDetectedSteered bool
)

func lsDetect(t *testing.T) {
	t.Helper()
	lsDetectedOnce.Do(func() {
		lsDetectedForm = "!" // stays so if a step below ends this goroutine
		fd0, port := listener(t, 0)
		key := "127.0.0.1:" + strconv.Itoa(port)
		reg := Register(key, platform.CPUPlan{CPUs: make([]int, 4)}, true, nil, "leavestream-form")
		if reg == nil {
			_ = unix.Close(fd0)
			t.Fatalf("form detection: Register returned nil")
		}
		fds := []int{fd0}
		for len(fds) < 4 {
			fd, _ := listener(t, port)
			fds = append(fds, fd)
		}
		defer func() {
			for _, fd := range fds {
				Leave(fd)
				_ = unix.Close(fd)
			}
			reg.End()
		}()
		for _, fd := range fds {
			if err := Listen(fd, lsBacklog, key); err != nil {
				t.Fatalf("form detection: Listen: %v", err)
			}
		}
		Pause(fds[0])
		Pause(fds[1])
		attaches := 0
		restore := SetKernelSeam(func(int, []unix.SockFilter) error { attaches++; return nil }, nil)
		Leave(fds[0])
		restore()
		lsDetectedN = attaches
		lsDetectedSteered = lsSteers(t)
		switch {
		case attaches == 1 && !lsDetectedSteered:
			lsDetectedForm = "A"
		case attaches == 2 && !lsDetectedSteered:
			lsDetectedForm = "B"
		case attaches == 2 && lsDetectedSteered:
			lsDetectedForm = "C"
		default:
			lsDetectedForm = "?"
		}
	})
}

// lsSteers is the W6 scenario in miniature, on its own group: four members a, b, c, d;
// Pause(a); a is shut down from outside, as Abandon and closeAcceptsInCQ do (the
// kernel's layout becomes [d, b, c]); Pause(d). The model's weights are 0 1 1 0, which
// in the kernel's layout send everything to b and c. When the attach after Pause(d)
// goes through a (unhashed: a private group of one) the real group keeps the program
// of Pause(a), weights 0 1 1 1, whose index 3 is past the group's three sockets and
// falls to the kernel's hash over d, b and c: d gets 1 of 9 dials. So d getting nothing
// in 150 dials (the chance of that without steering is (8/9)^150, about 2e-8) is
// "steers as the model says".
func lsSteers(t *testing.T) bool {
	t.Helper()
	fd0, port := listener(t, 0)
	key := "127.0.0.1:" + strconv.Itoa(port)
	reg := Register(key, platform.CPUPlan{CPUs: make([]int, 4)}, true, nil, "leavestream-form")
	if reg == nil {
		_ = unix.Close(fd0)
		t.Fatalf("form detection: Register returned nil")
	}
	fds := []int{fd0}
	for len(fds) < 4 {
		fd, _ := listener(t, port)
		fds = append(fds, fd)
	}
	defer func() {
		for _, fd := range fds {
			Leave(fd)
			_ = unix.Close(fd)
		}
		reg.End()
	}()
	for _, fd := range fds {
		if err := Listen(fd, lsBacklog, key); err != nil {
			t.Fatalf("form detection: Listen: %v", err)
		}
	}
	Pause(fds[0])
	if err := unix.Shutdown(fds[0], unix.SHUT_RD); err != nil {
		t.Fatalf("form detection: shutdown: %v", err)
	}
	Pause(fds[3])
	counts := count(t, []int{-1, fds[1], fds[2], fds[3]}, port, 150)
	return counts[3] == 0
}

// lsFormChecked is the form named by CELERIS_LEAVESTREAM_FORM (its first letter: A, B
// or C, with any suffix after it; C is the fix) checked against the form the code under
// test shows by lsDetect: a name that does not match fails the test at its start, so a
// dispatch can never be read under the wrong form. With the variable unset the printed
// form is "unset-detected-A", "-B" or "-C". A detection that did not finish ("!") and
// one that no form explains ("?") fail the test whether or not the variable is set: an
// environment this file did not model is a loud failure, never a silent pass.
func lsFormChecked(t *testing.T) string {
	t.Helper()
	return lsFormCheck(t, true)
}

// lsFormCheckedLoose is lsFormChecked for the tests that do not depend on the form's
// observation of the kernel (the unit tests of leave_fix_linux_test.go): a failed
// detection ("!") still fails them, a "?" is only logged, and a name that does not match
// a form that was detected still fails.
func lsFormCheckedLoose(t *testing.T) string {
	t.Helper()
	return lsFormCheck(t, false)
}

func lsFormCheck(t *testing.T, strict bool) string {
	t.Helper()
	lsDetect(t)
	v := os.Getenv(lsEnvForm)
	switch lsDetectedForm {
	case "!":
		t.Fatalf("the form detection did not finish (a setup step of it failed in the first test that ran it: read that test's message): no test of this file can be read under a form")
	case "?":
		msg := fmt.Sprintf("no form explains what the code under test does here: %d attach(es) in one Leave of a paused member of a 2+2 group and steers=%t in the W6 miniature (1 attach and no steering = form A; 2 and no steering = form B; 2 and steering = form C, the fix; the other pairs are not modelled). The environment is not one this file models", lsDetectedN, lsDetectedSteered)
		if strict {
			t.Fatalf("%s (CELERIS_LEAVESTREAM_FORM=%q)", msg, v)
		}
		t.Logf("leavestream form note: %s; this test does not depend on it", msg)
		if v == "" {
			return "unset-detected-?"
		}
		return v
	}
	if v == "" {
		return "unset-detected-" + lsDetectedForm
	}
	if !strings.HasPrefix(v, lsDetectedForm) {
		t.Fatalf("CELERIS_LEAVESTREAM_FORM=%q but the code under test makes %d attach(es) in one Leave of a paused member of a 2+2 group and steers=%t in the W6 miniature (1 attach and no steering = form A; 2 and no steering = form B; 2 and steering = form C, the fix): wrong ref or wrong name", v, lsDetectedN, lsDetectedSteered)
	}
	return v
}

func lsAssert() bool { return os.Getenv(lsEnvAssert) == "1" }

// ---- one member ----

type lsMember struct {
	fd      int
	out     bool         // an outgoing member: Paused, then Leaves at its gate
	gate    int          // read end of a pipe: readable means "go" (the deadline, or the stop)
	accepts atomic.Int64 // connections this member accepted
	ready   chan struct{}
	paused  chan struct{}
	err     error
	// leaveAt and leaveEnd are ns since the cycle's epoch, written by the member's
	// goroutine before it ends: read them after the wait group.
	leaveAt, leaveEnd int64
}

type lsDialRec struct {
	end  int64  // ns since the cycle's epoch when the dial ended
	kind string // "ok" or a failure kind
	conn bool   // the connect succeeded
}

type lsCycle struct {
	key   string
	port  int
	epoch time.Time
	mems  []*lsMember
	wg    sync.WaitGroup // every member's goroutine
	outWG sync.WaitGroup // the outgoing members' goroutines
	hwg   sync.WaitGroup // the handlers of accepted connections
}

func (c *lsCycle) since() int64 { return int64(time.Since(c.epoch)) }

// drain accepts until the accept queue is empty (EAGAIN), as the worker's drain
// does, and hands each connection to a handler.
func (c *lsCycle) drain(mem *lsMember) {
	for {
		nfd, _, err := unix.Accept4(mem.fd, unix.SOCK_CLOEXEC)
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) {
				continue
			}
			return // EAGAIN: empty (or the listener is shut down)
		}
		mem.accepts.Add(1)
		c.hwg.Add(1)
		go c.handle(nfd)
	}
}

// handle reads a request (up to its blank line) and answers with its path as the
// body, then closes: the lane's handler, without HTTP.
func (c *lsCycle) handle(nfd int) {
	defer c.hwg.Done()
	defer func() { _ = unix.Close(nfd) }()
	_ = unix.SetsockoptTimeval(nfd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: int64(lsHandlerTO / time.Second)})
	var buf []byte
	tmp := make([]byte, 512)
	for !bytes.Contains(buf, []byte("\r\n\r\n")) {
		n, err := unix.Read(nfd, tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		if n == 0 || len(buf) > 4096 {
			return
		}
	}
	f := strings.Fields(string(buf))
	if len(f) < 2 {
		return
	}
	resp := "HTTP/1.1 200 OK\r\nContent-Length: " + strconv.Itoa(len(f[1])) + "\r\n\r\n" + f[1]
	_, _ = unix.Write(nfd, []byte(resp))
}

// run is a member's goroutine (the loop's thread): listen through the production
// Listen, wait for the go to pause (outgoing), Pause, serve until the gate, then
// the close of a paused listener: drain, Leave, close.
func (c *lsCycle) run(mem *lsMember, pauseGo <-chan struct{}) {
	defer c.wg.Done()
	if mem.out {
		defer c.outWG.Done()
	}
	runtime.LockOSThread()
	if err := Listen(mem.fd, lsBacklog, c.key); err != nil {
		mem.err = err
		close(mem.ready)
		return
	}
	close(mem.ready)
	if mem.out {
		<-pauseGo
		Pause(mem.fd)
		close(mem.paused)
	}
	pfds := []unix.PollFd{{Fd: int32(mem.fd), Events: unix.POLLIN}, {Fd: int32(mem.gate), Events: unix.POLLIN}}
	for {
		pfds[0].Revents, pfds[1].Revents = 0, 0
		if _, err := unix.Poll(pfds, -1); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			break
		}
		if pfds[0].Revents&unix.POLLIN != 0 {
			c.drain(mem)
		}
		if pfds[1].Revents != 0 {
			break
		}
	}
	// The deadline: closeListenerAfterDrain's order (accept what is queued until
	// EAGAIN, Leave, close the descriptor).
	c.drain(mem)
	mem.leaveAt = c.since()
	Leave(mem.fd)
	_ = unix.Close(mem.fd)
	mem.leaveEnd = c.since()
}

// ---- one dial ----

// lsKind names a failed dial by the phase it failed in and the error, as the
// lane's swlKindOf does.
func lsKind(phase string, err error, got int) string {
	var ne net.Error
	timeout := errors.As(err, &ne) && ne.Timeout()
	switch phase {
	case "connect":
		switch {
		case errors.Is(err, syscall.ECONNREFUSED):
			return "connect_refused"
		case timeout:
			return "connect_timeout"
		case errors.Is(err, syscall.ECONNRESET):
			return "connect_rst"
		}
		return "connect_other"
	case "write":
		switch {
		case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
			return "write_rst"
		case timeout:
			return "write_timeout"
		}
		return "write_other"
	}
	switch {
	case timeout:
		return "read_timeout"
	case errors.Is(err, syscall.ECONNRESET):
		return "read_rst"
	case errors.Is(err, io.EOF) && got == 0:
		return "read_eof"
	}
	return "read_other"
}

// lsClass is the class a kind counts in: ok, refused (a connect error), reset
// (set up, then reset or closed without a response), timeout, other.
func lsClass(kind string) string {
	switch kind {
	case "ok":
		return "ok"
	case "connect_refused", "connect_rst", "connect_other":
		return "refused"
	case "write_rst", "write_other", "read_rst", "read_eof", "read_other":
		return "reset"
	case "connect_timeout", "write_timeout", "read_timeout":
		return "timeout"
	}
	return "other"
}

// dialOnce is one dial of the lane: connect, write a request, read the response to
// its end, close (with an RST, so that no TIME_WAIT is left behind).
func lsDialOnce(addr, path string) (kind string, connected bool) {
	d := net.Dialer{Timeout: lsStrand}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		return lsKind("connect", err, 0), false
	}
	defer func() {
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = c.Close()
	}()
	_ = c.SetWriteDeadline(time.Now().Add(lsStrand))
	if _, err := c.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		return lsKind("write", err, 0), true
	}
	_ = c.SetReadDeadline(time.Now().Add(lsStrand))
	got, err := io.ReadAll(c)
	switch {
	case err != nil:
		return lsKind("read", err, len(got)), true
	case len(got) == 0:
		return "read_eof", true
	case !strings.HasSuffix(string(got), "\r\n\r\n"+path):
		return "mismatch", true
	}
	return "ok", true
}

func (c *lsCycle) dialer(id int, pause time.Duration, stop <-chan struct{}, out *[]lsDialRec) {
	addr := "127.0.0.1:" + strconv.Itoa(c.port)
	for seq := 1; ; seq++ {
		select {
		case <-stop:
			return
		default:
		}
		kind, conn := lsDialOnce(addr, "/d"+strconv.Itoa(id)+"-"+strconv.Itoa(seq))
		*out = append(*out, lsDialRec{end: c.since(), kind: kind, conn: conn})
		time.Sleep(pause)
	}
}

// ---- the aggregate over the cycles of a measurement ----

type lsFail struct {
	cycle    int
	kind     string
	phase    string // pre (before the first Leave), leave (until the last close), post
	relFirst time.Duration
}

type lsAgg struct {
	cycles, dials, ldials      int
	classes                    map[string]int
	kinds                      map[string]int
	connectOK, accepts         int64
	cyclesFailing, cyclesReset int
	resetByPhase               map[string]int
	fails                      []lsFail
	failsDropped               int
	elapsed                    time.Duration
	leaveSpan                  []time.Duration // first Leave call to last close, per cycle
	modelErrs                  int
}

func newLsAgg() *lsAgg {
	return &lsAgg{classes: map[string]int{}, kinds: map[string]int{}, resetByPhase: map[string]int{}}
}

func (a *lsAgg) line(form string, m int, sched string) string {
	var spans []string
	if len(a.leaveSpan) > 0 {
		s := slices.Clone(a.leaveSpan)
		slices.Sort(s)
		spans = append(spans, "leave_span_ms_min="+lsMS(s[0]), "med="+lsMS(s[len(s)/2]), "max="+lsMS(s[len(s)-1]))
	}
	return fmt.Sprintf("leavestream form=%s m=%d sched=%s cycles=%d dials=%d ldials=%d ok=%d refused=%d reset=%d "+
		"(write_rst=%d read_rst=%d read_eof=%d other_reset=%d) timeout=%d other=%d connect_ok=%d accepts=%d accgap=%d "+
		"cycles_failing=%d cycles_reset=%d reset_pre=%d reset_leave=%d reset_post=%d refused_connect_rst=%d %s elapsed=%s",
		form, m, sched, a.cycles, a.dials, a.ldials, a.classes["ok"], a.classes["refused"], a.classes["reset"],
		a.kinds["write_rst"], a.kinds["read_rst"], a.kinds["read_eof"], a.kinds["write_other"]+a.kinds["read_other"],
		a.classes["timeout"], a.classes["other"], a.connectOK, a.accepts, a.connectOK-a.accepts,
		a.cyclesFailing, a.cyclesReset, a.resetByPhase["pre"], a.resetByPhase["leave"], a.resetByPhase["post"],
		a.kinds["connect_rst"], strings.Join(spans, " "), a.elapsed.Round(time.Second))
}

func lsMS(d time.Duration) string {
	return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 2, 64)
}

// ---- one cycle ----

func lsPipe(t *testing.T) (r, w int) {
	t.Helper()
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatalf("pipe2: %v", err)
	}
	return p[0], p[1]
}

func lsGo(w int) { _, _ = unix.Write(w, []byte{1}) }

// lsRunCycle builds a fresh group (outgoing members listen and are paused, incoming
// members join one at a time), runs the dialers across the Leave of the outgoing
// members on the schedule, tears the incoming members down and folds the cycle into
// agg.
func lsRunCycle(t *testing.T, cycle, m int, sched string, pause time.Duration, agg *lsAgg) {
	t.Helper()
	baseTotals := Totals()
	fd0, port := listener(t, 0)
	c := &lsCycle{port: port, key: "127.0.0.1:" + strconv.Itoa(port)}
	// The plan only needs its length: the pause-only regime reads no CPU.
	reg := Register(c.key, platform.CPUPlan{CPUs: make([]int, 2*m)}, true, nil, "leavestream")
	if reg == nil {
		_ = unix.Close(fd0)
		t.Fatalf("Register returned nil for a pause-only plan of %d loops", 2*m)
	}
	var closers []int
	var gateWs []int // every write end of a gate, written by the abort path too
	stop := make(chan struct{})
	pauseGo := make(chan struct{})
	var stopOnce, pauseOnce sync.Once
	var dialWG sync.WaitGroup
	abort := func() {
		stopOnce.Do(func() { close(stop) })
		pauseOnce.Do(func() { close(pauseGo) })
		for _, w := range gateWs {
			lsGo(w)
		}
	}
	defer func() {
		abort()
		dialWG.Wait()
		c.wg.Wait()
		c.hwg.Wait()
		for _, fd := range closers {
			_ = unix.Close(fd)
		}
		reg.End()
	}()

	// Sockets: bound (not listening) as the engines' sockets are before their listen.
	fds := []int{fd0}
	for len(fds) < 2*m {
		fd, _ := listener(t, port)
		fds = append(fds, fd)
	}
	// Gates: one per outgoing member (one at a time), or one shared (the barrier).
	var sharedR int
	if sched == "conc" {
		r, w := lsPipe(t)
		sharedR = r
		closers = append(closers, r, w)
		gateWs = append(gateWs, w)
	}
	stopR, stopW := lsPipe(t)
	closers = append(closers, stopR, stopW)
	outW := make([]int, m)
	c.mems = make([]*lsMember, 2*m)
	for i := range c.mems {
		mem := &lsMember{fd: fds[i], out: i < m, ready: make(chan struct{}), paused: make(chan struct{})}
		switch {
		case !mem.out:
			mem.gate = stopR
		case sched == "conc":
			mem.gate = sharedR
		default:
			r, w := lsPipe(t)
			closers = append(closers, r, w)
			gateWs = append(gateWs, w)
			mem.gate, outW[i] = r, w
		}
		c.mems[i] = mem
	}
	gateWs = append(gateWs, stopW)
	c.epoch = time.Now()
	start := func(mem *lsMember) {
		c.wg.Add(1)
		if mem.out {
			c.outWG.Add(1)
		}
		go c.run(mem, pauseGo)
	}
	wait := func(ch <-chan struct{}, what string) {
		select {
		case <-ch:
		case <-time.After(lsJoinWait):
			t.Fatalf("cycle %d: %s did not complete in %s", cycle, what, lsJoinWait)
		}
	}
	// The outgoing engine's loops listen, then its linger starts: every member is Paused.
	for _, mem := range c.mems[:m] {
		start(mem)
	}
	for _, mem := range c.mems[:m] {
		wait(mem.ready, "an outgoing listen")
		if mem.err != nil {
			t.Fatalf("cycle %d: Listen: %v", cycle, mem.err)
		}
	}
	pauseOnce.Do(func() { close(pauseGo) })
	for _, mem := range c.mems[:m] {
		wait(mem.paused, "a Pause")
	}
	// The incoming engine's loops join one at a time.
	for _, mem := range c.mems[m:] {
		start(mem)
		wait(mem.ready, "an incoming join")
		if mem.err != nil {
			t.Fatalf("cycle %d: Listen: %v", cycle, mem.err)
		}
	}
	if gi, ok := Info(c.key); !ok || gi.Members != 2*m || gi.Paused != m || gi.Program != ProgramWeighted {
		agg.modelErrs++
		t.Errorf("cycle %d: before the Leaves the group is %+v (ok %v), want %d members, %d paused, a weighted program", cycle, gi, ok, 2*m, m)
	}

	// The dialers run from before the first Leave to after the last.
	nd := lsEnvInt(lsEnvDialers, lsDialers)
	recs := make([][]lsDialRec, nd)
	for d := range nd {
		dialWG.Add(1)
		go func() {
			defer dialWG.Done()
			c.dialer(d, pause, stop, &recs[d])
		}()
	}
	time.Sleep(lsPre)
	if sched == "conc" {
		lsGo(gateWs[0]) // the barrier: every outgoing member's poll wakes on the one pipe
	} else {
		for k := range m {
			lsGo(outW[k])
			time.Sleep(lsSeqGap)
		}
	}
	outDone := make(chan struct{})
	go func() { c.outWG.Wait(); close(outDone) }()
	select {
	case <-outDone:
	case <-time.After(lsDrainWait):
		t.Fatalf("cycle %d: the outgoing members did not all leave in %s", cycle, lsDrainWait)
	}
	// The outgoing members are gone: the model and the kernel must say so.
	gi, ok := Info(c.key)
	if !ok || gi.Members != m || gi.Paused != 0 || (gi.Program != ProgramNone && gi.Program != ProgramHash) {
		agg.modelErrs++
		t.Errorf("cycle %d: after the Leaves the group is %+v (ok %v), want %d members, none paused, no program (or the hash program of a kernel without the detach)", cycle, gi, ok, m)
	}
	if gi.Program == ProgramNone && kernelHasProgram(t, c.mems[m].fd) {
		agg.modelErrs++
		t.Errorf("cycle %d: after the Leaves the model holds no program and the kernel still holds one", cycle)
	}
	time.Sleep(lsPost)
	stopOnce.Do(func() { close(stop) })
	dialWG.Wait()
	lsGo(stopW)
	c.wg.Wait()
	c.hwg.Wait()

	// Fold the cycle.
	first, lastEnd := int64(1<<62), int64(0)
	for _, mem := range c.mems[:m] {
		first = min(first, mem.leaveAt)
		lastEnd = max(lastEnd, mem.leaveEnd)
	}
	var connOK, accepts int64
	for _, mem := range c.mems {
		accepts += mem.accepts.Load()
	}
	failing, resetting := false, false
	agg.cycles++
	agg.leaveSpan = append(agg.leaveSpan, time.Duration(lastEnd-first))
	for _, rs := range recs {
		for _, r := range rs {
			agg.dials++
			if r.conn {
				connOK++
			}
			phase := "leave"
			switch {
			case r.end < first:
				phase = "pre"
			case r.end > lastEnd:
				phase = "post"
			}
			if phase == "leave" {
				agg.ldials++
			}
			cl := lsClass(r.kind)
			agg.classes[cl]++
			if cl == "ok" {
				continue
			}
			agg.kinds[r.kind]++
			failing = true
			if cl == "reset" {
				resetting = true
				agg.resetByPhase[phase]++
			}
			if len(agg.fails) < lsMaxFails {
				agg.fails = append(agg.fails, lsFail{cycle: cycle, kind: r.kind, phase: phase, relFirst: time.Duration(r.end - first)})
			} else {
				agg.failsDropped++
			}
		}
	}
	agg.connectOK += connOK
	agg.accepts += accepts
	if failing {
		agg.cyclesFailing++
	}
	if resetting {
		agg.cyclesReset++
	}
	if end := Totals(); end.Members != baseTotals.Members || end.Programs != baseTotals.Programs {
		agg.modelErrs++
		t.Errorf("cycle %d: the group left members or a program behind: totals %+v from %+v", cycle, end, baseTotals)
	}
}

// ---- the measurement ----

func lsCycles(m int) int {
	def := 200
	if m <= 3 {
		def = 150
	}
	if testing.Short() {
		def = 20
	}
	return lsEnvInt(lsEnvCycles, def)
}

// TestLeaveStream: see the file's comment. It prints, per size and schedule, one
// summary line and one line per failed dial (the first lsMaxFails), and asserts
// nothing about the rate unless CELERIS_LEAVESTREAM_ASSERT=1 (then any
// set-up-then-reset dial fails the subtest). The model and kernel checks inside a
// cycle (members, pauses, program before and after the Leaves, no leftover) are
// always asserted: they hold on the production code as it is.
func TestLeaveStream(t *testing.T) {
	form := lsFormChecked(t)
	pause := time.Duration(lsEnvInt(lsEnvDialPause, int(lsPause/time.Microsecond))) * time.Microsecond
	for _, m := range []int{16, 3} {
		for _, sched := range []string{"seq", "conc"} {
			t.Run(fmt.Sprintf("m%d_%s", m, sched), func(t *testing.T) {
				cycles := lsCycles(m)
				agg := newLsAgg()
				t0 := time.Now()
				for k := 1; k <= cycles; k++ {
					lsRunCycle(t, k, m, sched, pause, agg)
				}
				agg.elapsed = time.Since(t0)
				t.Logf("%s dialers=%d dial_pause_us=%d", agg.line(form, m, sched), lsEnvInt(lsEnvDialers, lsDialers), pause/time.Microsecond)
				for _, f := range agg.fails {
					t.Logf("leavestream fail form=%s m=%d sched=%s cycle=%d kind=%s phase=%s rel_first_leave_ms=%s",
						form, m, sched, f.cycle, f.kind, f.phase, lsMS(f.relFirst))
				}
				if agg.failsDropped > 0 {
					t.Logf("leavestream fail-more form=%s m=%d sched=%s not_listed=%d", form, m, sched, agg.failsDropped)
				}
				if agg.cyclesReset == 0 {
					t.Logf("leavestream note form=%s m=%d sched=%s no set-up-then-reset dial in %d cycles: at a per-cycle rate p the chance of that is (1-p)^%d, 95%% upper bound on p about %.3f",
						form, m, sched, cycles, cycles, 3/float64(cycles))
				}
				if lsAssert() && agg.classes["reset"] > 0 {
					t.Errorf("%d set-up-then-reset dials in %d cycles (%d cycles) (CELERIS_LEAVESTREAM_ASSERT=1)", agg.classes["reset"], cycles, agg.cyclesReset)
				}
			})
		}
	}
}

// ---- W2: the window between the shutdown and the attach, without timing luck ----

// listening reports whether the kernel still holds fd as a listener
// (SO_ACCEPTCONN): a shutdown(SHUT_RD) of a listener ends it.
func lsListening(fd int) bool {
	v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
	return err == nil && v != 0
}

// TestLeaveStreamW2Probe: a group of M paused outgoing members and M incoming
// members (the order of the switch). One member Leaves; the attach seam, which runs
// before every attach of the package, dials a stream of connections at the moment
// the group has lost the leaving member and not yet received the program of the
// members that stay (the first attach after the shutdown). A connection that lands
// on a paused member then goes to a listener that closes soon, which is the
// set-up-then-reset class. With the program of the layout before the shutdown (the
// production code of 9cf7a2e2) the last member's index is past the group's size
// and the kernel answers it with the hash over every member, paused ones included;
// with a program right for both layouts no connection goes to a paused member.
// Cases: the first outgoing member (the last member, an incoming one, takes its
// index), the last outgoing member, and the last member of the group (no swap).
// It prints. The cases 2+2, 3+3 and 16+16 are ASSERTED by default: the window must be
// shown (SO_ACCEPTCONN 0 at both ends of the batch), at most 1 percent of the dials may
// be unattributed and at least 14/15 of them attributed (1400 of 1500), and no dial in
// the window may go to a paused member. The cases 3+1 and 1+1 are report-only (with
// CELERIS_LEAVESTREAM_ASSERT=1 any connection to a paused member in the window fails
// them too): 3+1 first_out is the residual of a group with exactly one incoming member
// (the bridge attaches nothing there: not worse than main), 3+1 last_member and 1+1
// first_out have no window by construction. The check after the Leave (no connection
// to a paused member) is always asserted.
func TestLeaveStreamW2Probe(t *testing.T) {
	form := lsFormChecked(t)
	n := 1500
	if testing.Short() {
		n = 400
	}
	for _, m := range []int{16, 3} {
		for _, which := range []string{"first_out", "last_out", "last_member"} {
			lsW2Case(t, form, m, m, which, n, lsW2Asserted)
		}
	}
	// 3 outgoing and ONE incoming member: the incoming member is the last slot and
	// the only member that is not paused, so a bridge with the leaving slot and the
	// last slot at 0 has nothing left to draw (the bridge attaches nothing then). The
	// stated residual, not worse than main; report-only.
	lsW2Case(t, form, 3, 1, "first_out", n, lsW2Residual)
	lsW2Case(t, form, 3, 1, "last_member", n, lsW2NoWindow)
	// 1 outgoing and 1 incoming member: what a one-CPU container gives. The leaving
	// member is the only paused one and the last slot is the only member that is not
	// paused: no window by construction. Report-only.
	lsW2Case(t, form, 1, 1, "first_out", n, lsW2NoWindow)
	// 2 outgoing and 2 incoming members: the group of a one-CPU container (the
	// default worker count is clamped up to 2, internal/resource/resource.go:143).
	for _, which := range []string{"first_out", "last_out", "last_member"} {
		lsW2Case(t, form, 2, 2, which, n, lsW2Asserted)
	}
}

// The reading of a W2 case: asserted (no dial to a paused member in the shown window),
// the residual of a group with one incoming member, or no window by construction. Only
// the first is asserted without CELERIS_LEAVESTREAM_ASSERT=1.
const (
	lsW2Asserted = "asserted"
	lsW2Residual = "residual_one_incoming_member"
	lsW2NoWindow = "no_window_by_construction"
)

// lsAttribute dials n connections to port and says on which of the listeners fds
// (-1 entries are skipped) each one was queued, without accepting any: a listener's
// tcpi_unacked is its accept queue's length (net/ipv4/tcp.c, tcp_get_info, state
// listen: INFERENCE from the kernel source, not read in this session; the case
// prints how many dials it could not attribute). With hold the client connections
// are returned open; else they are closed with an RST at once.
func lsAttribute(t *testing.T, fds []int, port, n int, hold bool) (counts []int, unattributed int, held map[int][]net.Conn) {
	t.Helper()
	counts = make([]int, len(fds))
	held = map[int][]net.Conn{}
	prev := make([]uint32, len(fds))
	queue := func(fd int) uint32 {
		ti, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
		if err != nil {
			return 0
		}
		return ti.Unacked
	}
	for i, fd := range fds {
		if fd >= 0 {
			prev[i] = queue(fd)
		}
	}
	for range n {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 3*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		at := -1
		for i, fd := range fds {
			if fd < 0 {
				continue
			}
			if q := queue(fd); q > prev[i] {
				at = i
				prev[i] = q
				break
			}
		}
		if at < 0 {
			unattributed++
			_ = c.(*net.TCPConn).SetLinger(0)
			_ = c.Close()
			continue
		}
		counts[at]++
		if hold {
			held[at] = append(held[at], c)
		} else {
			_ = c.(*net.TCPConn).SetLinger(0)
			_ = c.Close()
		}
	}
	return counts, unattributed, held
}

// lsW2Case: mOut paused outgoing members and mIn incoming members; which member
// Leaves (first_out, last_out, last_member), and what the dials in the window
// between its shutdown and the attach after it meet. The window is shown only if the
// leaving socket does not listen (SO_ACCEPTCONN 0) before the first and after the
// last dial of the batch, and the line says so with the count of dials that fell
// inside it. Dials queued on a paused member ("reached") are counted, and each one is
// held open; then the paused members are closed with their queues undrained and the
// held clients that read an RST are counted ("reset_if_closed_undrained": the upper
// bound, since the production close drains the queue first: a dial queued before the
// drain is accepted, not reset; the ones that count are those that arrive after it).
// reading is lsW2Asserted (the case fails unless the window is shown, at most 1 percent
// of the dials are unattributed, at least 14/15 are attributed, and none went to a paused
// member), lsW2Residual or lsW2NoWindow (printed, not asserted unless asked).
func lsW2Case(t *testing.T, form string, mOut, mIn int, which string, n int, reading string) {
	t.Helper()
	total := mOut + mIn
	fd0, port := listener(t, 0)
	key := "127.0.0.1:" + strconv.Itoa(port)
	reg := Register(key, platform.CPUPlan{CPUs: make([]int, total)}, true, nil, "leavestream")
	if reg == nil {
		_ = unix.Close(fd0)
		t.Fatalf("Register returned nil")
	}
	fds := []int{fd0}
	for len(fds) < total {
		fd, _ := listener(t, port)
		fds = append(fds, fd)
	}
	live := slices.Clone(fds)
	defer func() {
		for _, fd := range live {
			if fd >= 0 {
				Leave(fd)
				_ = unix.Close(fd)
			}
		}
		reg.End()
	}()
	for _, fd := range fds {
		if err := Listen(fd, lsBacklog, key); err != nil {
			t.Fatalf("Listen: %v", err)
		}
	}
	for _, fd := range fds[:mOut] {
		Pause(fd)
	}
	idx := map[string]int{"first_out": 0, "last_out": mOut - 1, "last_member": total - 1}[which]
	leaving := fds[idx]
	group := func() (paused, incoming []int) {
		for i, fd := range live {
			switch {
			case fd < 0 || i == idx:
			case i < mOut:
				paused = append(paused, i)
			default:
				incoming = append(incoming, i)
			}
		}
		return
	}
	var (
		probe        []int
		unattr       int
		held         map[int][]net.Conn
		winBefore    bool
		winAfter     bool
		batchStart   time.Time
		batchElapsed time.Duration
	)
	probed := false
	// The window checks below (winBefore, winAfter: the leaving socket does not
	// listen at both ends of the batch) are nearly tautological: the seam is called
	// from attach, which Leave runs after its shutdown and under state.mu, and it
	// fires at the first attach whose leaving socket does not listen, so the socket
	// is already shut down when the batch starts. The window is real anyway, for
	// that reason and not for the checks: the seam runs before the first setsockopt
	// after the shutdown, the dials of the batch are made before that setsockopt
	// (and so before the program of the members that stay is attached), and no
	// other thread of the package attaches meanwhile (state.mu). The checks catch
	// only a kernel on which a shutdown does not end the listener.
	restore := SetKernelSeam(func(fd int, prog []unix.SockFilter) error {
		if !probed && !lsListening(leaving) {
			probed = true
			view := slices.Clone(live)
			view[idx] = -1
			winBefore = !lsListening(leaving)
			batchStart = time.Now()
			probe, unattr, held = lsAttribute(t, view, port, n, true)
			batchElapsed = time.Since(batchStart)
			winAfter = !lsListening(leaving)
		}
		return nil
	}, nil)
	defer restore()
	Leave(leaving)
	restore()
	_ = unix.Close(leaving)
	live[idx] = -1
	closeHeld := func() {
		for _, cs := range held {
			for _, c := range cs {
				_ = c.(*net.TCPConn).SetLinger(0)
				_ = c.Close()
			}
		}
	}
	defer closeHeld()
	if !probed {
		// The window is found by the leaving socket no longer listening (SO_ACCEPTCONN 0
		// after the shutdown): a premise of this probe that no run has confirmed yet. A
		// kernel that answers otherwise is a fact to read, not a failure, unless asked.
		msg := fmt.Sprintf("mout=%d min=%d case=%s: no attach followed the shutdown of the leaving member (the probe's window was not found)", mOut, mIn, which)
		if lsAssert() || reading == lsW2Asserted {
			t.Error(msg)
		} else {
			t.Logf("leavestream w2 form=%s reading=%s %s window_shown=false dials_in_window=0", form, reading, msg)
		}
		return
	}
	shown := winBefore && winAfter
	inWindow := 0
	if shown {
		inWindow = n - unattr
		if inWindow < 0 {
			inWindow = 0
		}
	}
	paused, incoming := group()
	toPaused, toIncoming := 0, 0
	for _, i := range paused {
		toPaused += probe[i]
	}
	for _, i := range incoming {
		toIncoming += probe[i]
	}
	// After the Leave the program is the final one: no connection to a paused member
	// (attributed by queue length, nothing accepted: the held dials stay queued).
	post, postUnattr, _ := lsAttribute(t, live, port, 300, false)
	postPaused := 0
	for _, i := range paused {
		postPaused += post[i]
	}
	// The paused members that hold queued dials close now with their queues
	// undrained: the clients that held them read an RST or an EOF.
	resetIfClosed, eofIfClosed, reached := 0, 0, 0
	for _, i := range paused {
		cs := held[i]
		if len(cs) == 0 {
			continue
		}
		reached += len(cs)
		Leave(live[i])
		_ = unix.Close(live[i])
		live[i] = -1
	}
	for _, i := range paused {
		for _, c := range held[i] {
			_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			var b [1]byte
			_, err := c.Read(b[:])
			switch {
			case errors.Is(err, syscall.ECONNRESET):
				resetIfClosed++
			case errors.Is(err, io.EOF):
				eofIfClosed++
			}
		}
	}
	exp := "n/a"
	if mOut == mIn {
		exp = fmt.Sprintf("%.3f", lsW2Expect(mOut, which))
	}
	t.Logf("leavestream w2 form=%s reading=%s mout=%d min=%d case=%s n=%d window_shown=%t dials_in_window=%d unattributed=%d batch_ms=%.0f in_window_to_paused=%d in_window_to_incoming=%d reached_paused=%d reset_if_closed_undrained=%d eof_if_closed_undrained=%d (expected share to paused without a bridge about %s) after_leave_to_paused=%d post_unattributed=%d",
		form, reading, mOut, mIn, which, n, shown, inWindow, unattr, float64(batchElapsed.Microseconds())/1000, toPaused, toIncoming, reached, resetIfClosed, eofIfClosed, exp, postPaused, postUnattr)
	if postPaused != 0 {
		t.Errorf("mout=%d min=%d case=%s: %d of 300 connections after the Leave went to a paused member (the final program must weigh them 0)", mOut, mIn, which, postPaused)
	}
	if reading == lsW2Asserted {
		// The reading rule: a window shown, at most 1 percent unattributed, at least
		// 14/15 of the dials attributed (1400 of 1500), and then no dial to a paused
		// member. A pass without a shown window or without the dials would be vacuous.
		if !shown {
			t.Errorf("mout=%d min=%d case=%s: the window was not shown (the leaving socket still listened at an end of the batch): the case reads nothing", mOut, mIn, which)
		}
		if unattr*100 > n {
			t.Errorf("mout=%d min=%d case=%s: %d of %d dials unattributed, more than 1 percent: the case reads nothing", mOut, mIn, which, unattr, n)
		}
		if need := n * 14 / 15; n-unattr < need {
			t.Errorf("mout=%d min=%d case=%s: %d dials attributed, fewer than %d: the case reads nothing", mOut, mIn, which, n-unattr, need)
		}
		if toPaused > 0 {
			t.Errorf("mout=%d min=%d case=%s: %d of %d connections in the window between the shutdown and the attach went to a paused member", mOut, mIn, which, toPaused, n)
		}
	} else if lsAssert() && toPaused > 0 {
		t.Errorf("mout=%d min=%d case=%s (%s): %d of %d connections in the window between the shutdown and the attach went to a paused member (CELERIS_LEAVESTREAM_ASSERT=1)", mOut, mIn, which, reading, toPaused, n)
	}
}

// lsW2Expect is the share of the window's connections that lands on a paused
// member when the program is the one of the layout before the shutdown (inference
// from the kernel source, for reading the printed counts): the index N-1 of the
// last member is returned with probability 1/(M or M-1 positive weights) and is
// past the group, so the hash picks among the N-1 members that are left, of which
// the paused ones are M-1 (first_out, last_out) or M (last_member).
func lsW2Expect(m int, which string) float64 {
	n := 2*m - 1
	if which == "last_member" {
		// the leaving member is the last: its own index is the one that falls out
		return (1 / float64(m)) * float64(m) / float64(n)
	}
	return (1 / float64(m)) * float64(m-1) / float64(n)
}

// ---- W6: an attach through a member that is shut down but not closed ----

// TestLeaveStreamW6AttachThroughAShutDownMember: a member shut down from outside
// (the abandon's shutdown of the listeners, and the io_uring worker's shutdown
// before it closes the accept CQ's completions, which the Sweep comment names)
// keeps its descriptor, so the model keeps it and the old liveMember took it as the
// member to attach through. The kernel unhashed it (it is out of the group: its
// reuseport pointer is gone) so an attach through it (setsockopt
// SO_ATTACH_REUSEPORT_CBPF on an unhashed reuseport socket) may build a private
// group of one and succeed, while the real group keeps its old program.
//
// The test builds the case so that the kernel's layout and the model's differ only
// in members the program never returns: A (index 0, the first live member of the
// model) is paused and shut down from outside; the kernel's last member E takes its
// slot 0. B and E are then paused: the model's program has weights 0,0,1,1,0, which
// returns index 2 or 3, C or D in the kernel's layout [E,B,C,D]. Steered through the
// real group the stream goes to C and D half each and B, E, A get none. If the
// attach went to a private group the group keeps the program of the first Pause
// (weights 0,1,1,1,1: B, C, D and E, whose index 4 is out of range, get a share). It
// FAILS when B or E gets a connection (the program does not steer as the model
// says): ASSERTED by default, with no escape. It fails on form A (9cf7a2e2) and on form
// B (the bridge): both attach through the first member whose inode matches, which is A,
// shut down, so the attach after Pause(b) and after Pause(e) lands in a private group.
// It passes on the fix (form C): the attach goes through B, the first member the kernel
// counts (SO_ACCEPTCONN 1), into the real group.
func TestLeaveStreamW6AttachThroughAShutDownMember(t *testing.T) {
	form := lsFormChecked(t)
	key, port := pauseOnlyGroup(t, platform.CPUPlan{CPUs: []int{0, 1}})
	var fds []int
	for range 5 {
		fd, _ := listener(t, port)
		if err := Listen(fd, lsBacklog, key); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		fds = append(fds, fd)
	}
	t.Cleanup(func() {
		for _, fd := range fds {
			Leave(fd)
			_ = unix.Close(fd)
		}
	})
	a, b, e := fds[0], fds[1], fds[4]
	Pause(a)
	if err := unix.Shutdown(a, unix.SHUT_RD); err != nil { // from outside, as Abandon does
		t.Fatalf("shutdown: %v", err)
	}
	Pause(b)
	Pause(e)
	gi, _ := Info(key)
	if gi.Members != 5 || gi.Paused != 3 || gi.Program != ProgramWeighted {
		t.Fatalf("the model after the pauses: %+v, want 5 members, 3 paused, a weighted program", gi)
	}
	counts := count(t, []int{-1, fds[1], fds[2], fds[3], fds[4]}, port, 600)
	steered := counts[1] == 0 && counts[4] == 0
	migrate := "unread"
	if v, err := os.ReadFile("/proc/sys/net/ipv4/tcp_migrate_req"); err == nil {
		migrate = strings.TrimSpace(string(v))
	}
	t.Logf("leavestream w6 form=%s steered=%t counts_A_B_C_D_E=%v n=600 tcp_migrate_req=%s model=%+v", form, steered, counts, migrate, struct {
		Members, Paused int
		Program         Program
	}{gi.Members, gi.Paused, gi.Program})
	if !steered {
		t.Errorf("an attach through a member that is shut down but not closed did not steer as the model says: counts for A,B,C,D,E %v, want 0 for B and E (the program attached through A reached a private group, or none)", counts)
		return
	}
	spread(t, "W6 steered", counts, []float64{0, 0, .5, .5, 0})
}
