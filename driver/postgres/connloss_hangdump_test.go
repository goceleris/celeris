package postgres

// The evidence a connloss iteration leaves when it hangs.
//
// The Windows portable-fallback job has failed a few times with one shape: a
// TestConnLossPartialReadyIsError cell (rst=true) whose call ends at its own 5 s
// context ("iter N: hang: context deadline exceeded"), and nothing in the log
// says which side still held the connection open. This file is the recorder
// that answers it. It is test code only: the driver is not touched, and a
// passing iteration prints nothing.
//
// What is recorded, per iteration:
//
//   - the fake server's events (an hangLog): every accepted connection with the
//     peer address (the driver's local port), every message read, the delay
//     before the reply, the write of the reply with the count written and its
//     error, the SetLinger and Close calls with their errors, the end of each
//     handler, each with its time since the iteration began;
//   - the call's own start and return, with the error it returned;
//   - at the watchdog (hangLead before the call's own context ends) and again
//     when the call returns: the operating system's view of the sockets of the
//     iteration (netstat or ss, the rows of the two ports), the pool's counters
//     and the goroutines that belong to the driver or to the tests.
//
// The driver's side of the socket is not wrapped: the driver dials its own
// connection (a *net.TCPConn it type-asserts), and there is no hook to hand it
// another one without a product line. Its side is read from the socket table
// (ESTABLISHED, CLOSE_WAIT or no row at all for the driver's local port), from
// the goroutine stacks (a read, the cancel exchange) and from the error and the
// time the call returned with.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	// hangLead is how long before the call's own context ends the watchdog takes
	// the first snapshot: the hung state, not the state after the cancel exchange.
	hangLead = 500 * time.Millisecond
	// hangLateAt is when, counted from the start of the call, the watchdog takes its
	// second socket-table snapshot (celeris#1673): 5.9 s, inside the cancel exchange
	// the call makes after its 5 s context ended, 100 ms before the call returns at
	// 6 s, so that a hang shows whether the operating system ever processed the reset.
	hangLateAt = 5900 * time.Millisecond
	// hangLogMax bounds the events of one iteration; more are counted, not kept.
	hangLogMax = 200
	// hangStackBytes bounds the goroutine text of one snapshot.
	hangStackBytes = 16 << 10
	// hangStackLines bounds the lines kept of one goroutine.
	hangStackLines = 24
	// hangSockRows bounds the socket rows of one snapshot.
	hangSockRows = 16
)

// hangEvent is one thing a server goroutine (or the test) did.
type hangEvent struct {
	at   time.Time
	conn int // the accepted connection's number, 0 for the test's own events
	what string
	n, m int
	err  error
	note string
}

// hangLog is the event log of one iteration. The fake server's goroutines append
// to it and the test goroutine and the watchdog read it, so every access holds
// mu; start, conns and the pointer itself are set before the server serves.
type hangLog struct {
	start   time.Time
	conns   atomic.Int32
	mu      sync.Mutex
	ev      []hangEvent
	dropped int
}

func newHangLog() *hangLog {
	return &hangLog{start: time.Now(), ev: make([]hangEvent, 0, 24)}
}

// nextConn numbers an accepted connection (1, 2, ...); nil gives 0.
func (l *hangLog) nextConn() int {
	if l == nil {
		return 0
	}
	return int(l.conns.Add(1))
}

// add appends an event; it is a no-op on a nil log, so a server without one
// pays a nil check.
func (l *hangLog) add(conn int, what string, n, m int, err error, note string) {
	if l == nil {
		return
	}
	now := time.Now()
	l.mu.Lock()
	if len(l.ev) < hangLogMax {
		l.ev = append(l.ev, hangEvent{at: now, conn: conn, what: what, n: n, m: m, err: err, note: note})
	} else {
		l.dropped++
	}
	l.mu.Unlock()
}

// snapshot copies the events and the count of those dropped.
func (l *hangLog) snapshot() ([]hangEvent, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]hangEvent(nil), l.ev...), l.dropped
}

// ports is the set of TCP ports of the iteration: the fake server's listening
// port, which the test sets, and the peer port of every accepted connection (the
// driver's local port).
func (l *hangLog) ports(listen string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(addr string) {
		if _, p, err := net.SplitHostPort(addr); err == nil && p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(listen)
	l.mu.Lock()
	for _, e := range l.ev {
		if e.what == "accept" {
			add(e.note)
		}
	}
	l.mu.Unlock()
	return out
}

// hangSnap is what the watchdog (and the return) takes of the process.
type hangSnap struct {
	at         time.Time
	goroutines int // runtime.NumGoroutine at that moment
	stacks     string
	shown      int // the goroutine blocks kept
	total      int // the goroutine blocks of the process
	sockets    string
	pool       string

	// What the repair decides on (connloss_hangrepair_test.go): the server's
	// events as they stood just before the socket table was read, and the
	// table's rows.
	facts      hangFacts
	rows       []hangSockRow
	sockErr    error // the table could not be read
	driverPort string
	driverRows int // the rows connected to the fake server: the driver's socket is the one
	driverSt   string
	serverSt   string // the state of the fake server's side of that connection, "" = no row
	sameConn   string // "yes", "no" or "unknown (why)"
}

// hangWatch watches one call. It is armed right before the call, stopped when
// the call returns, and holds no goroutine of its own beyond the timer: the
// timer's function runs only when the call is still going hangLead before its
// context ends.
type hangWatch struct {
	label  string // the subtest's name
	iter   int
	log    *hangLog
	listen string
	pool   func() string // the pool's counters, safe to call from any goroutine
	begin  time.Time     // the call began
	end    time.Time     // the call returned
	gid    string        // the number of the goroutine that makes the call
	timer  *time.Timer
	done   chan struct{} // closed when the timer function ended
	mid    hangSnap      // written by the timer function before done closes

	// The late snapshot: the sockets of the iteration only, taken from the
	// watchdog's own second timer (the call is never delayed by it), when the call
	// was still running hangLateAt after it began.
	timer2 *time.Timer
	done2  chan struct{} // closed when the second timer function ended
	late   hangSnap      // written by the second timer function before done2 closes
	fired2 bool          // the second timer was still waiting for the call when it returned

	rst         bool                   // the cell closes with a reset: the only cells the repair covers
	fired       bool                   // the watchdog was still waiting for the call when it returned
	readSockets func() (string, error) // the socket table; the operating system's unless a test sets it
	shadow      *arShadowResult        // the plain client's result, when the cell has one
	shadowLog   *hangLog               // the fake server's events of the plain client
	replays     []*arReplay            // the replay clients of the iteration (connloss_replay_test.go), when it had any
	repairedAs  string                 // the counted line, when the iteration passed by the repair
	why         string                 // why the repair was not applied, when it was asked
}

// newHangWatch makes the log of one iteration; the server is given log().
func newHangWatch(label string, iter int) *hangWatch {
	return &hangWatch{label: label, iter: iter, log: newHangLog()}
}

// arm starts the watchdog for a call whose context lasts timeout from now. It
// must be called right before the call; listen is the fake server's address and
// pool a function that prints the pool's counters.
func (w *hangWatch) arm(timeout time.Duration, listen string, pool func() string) {
	w.listen, w.pool = listen, pool
	if w.readSockets == nil {
		w.readSockets = hangReadSockets
	}
	w.done = make(chan struct{})
	w.begin = time.Now()
	w.gid = hangGoroutineID()
	w.log.add(0, "call begin", 0, 0, nil, "goroutine "+w.gid)
	w.timer = time.AfterFunc(timeout-hangLead, func() {
		defer close(w.done)
		w.mid = w.take()
	})
	w.done2 = make(chan struct{})
	w.timer2 = time.AfterFunc(hangLateAt, func() {
		defer close(w.done2)
		w.late = w.takeSockets()
	})
}

// returned is called the moment the call returned err: it stops the watchdog,
// which has fired when it was still waiting for the call. It is separate from
// finish so that nothing that follows (the plain client's join) can make a call
// that ended in time look like a hang.
func (w *hangWatch) returned(err error) {
	w.end = time.Now()
	w.log.add(0, "call returned", 0, 0, err, "")
	w.fired = !w.timer.Stop()
	w.fired2 = !w.timer2.Stop()
}

// hangOutcome is what settle found.
type hangOutcome struct {
	fired    bool
	ret      hangSnap // the snapshot at the return, taken only for a hang or a failure
	late     hangSnap // the sockets at hangLateAt, when the call was still running then
	repaired bool     // the repair applies: see hangDecide
}

// settle is the part of finish that reads the process and decides; it prints
// nothing. It waits for the watchdog's snapshot when it started, takes a second
// snapshot when the call was still running at the watchdog or failed, and asks
// hangDecide whether the call that ended by its context is on a socket that had
// received no reset.
func (w *hangWatch) settle(err error, failed bool) hangOutcome {
	o := hangOutcome{fired: w.fired}
	if w.fired || failed {
		o.ret = w.take()
	}
	if w.fired {
		<-w.done
	}
	if w.fired2 {
		// The second timer function writes w.late before it closes done2: the copy
		// is read after the wait (a copy before it raced with the netstat the
		// function was still running when the call returned, and was empty).
		<-w.done2
		o.late = w.late
	}
	if w.rst && w.fired && errors.Is(err, context.DeadlineExceeded) {
		o.repaired, w.why = hangDecide(w.mid, w.listen)
	}
	return o
}

// repairLine says only what the snapshot showed (celeris#1673).
func (w *hangWatch) repairLine() string {
	return fmt.Sprintf("%s iter %d: the driver's socket received no reset (ESTABLISHED in the OS table at +%.3f s, server side closed at +%.3f ms); the call ended by its context",
		w.label, w.iter, w.mid.at.Sub(w.log.start).Seconds(), float64(w.mid.facts.closeAt.Sub(w.log.start))/float64(time.Millisecond))
}

// shadowVerdict is the plain client's result for the same iteration.
func (w *hangWatch) shadowVerdict() string {
	if w.shadow == nil {
		return "shadow plain client for the same iteration: none"
	}
	return "shadow plain client for the same iteration: " + w.shadow.String()
}

// replayVerdict is one line per replay client of the iteration.
func (w *hangWatch) replayVerdict() string {
	var b strings.Builder
	for _, rp := range w.replays {
		fmt.Fprintf(&b, "\n  replay client (%s) for the same iteration: %s", rp.mode, rp.res.String())
	}
	return b.String()
}

// hangAnnotation is the GitHub warning annotation of a repaired hang: one line,
// no newline inside.
func hangAnnotation(line string) string {
	line = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(line)
	return "::warning title=connloss hang repaired::" + line
}

var hangBlocksMu sync.Mutex

// hangAppendBlock appends a printed block to the file CELERIS_CONNLOSS_BLOCKS
// names, when it names one: the Portable fallback job adds the file to its job
// summary.
func hangAppendBlock(label string, iter int, block string) {
	path := os.Getenv("CELERIS_CONNLOSS_BLOCKS")
	if path == "" {
		return
	}
	hangBlocksMu.Lock()
	defer hangBlocksMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintf(f, "==== %s iter %d (%s)\n%s\n", label, iter, time.Now().UTC().Format(time.RFC3339), block)
}

// finish is called when the call returned err (after returned). It prints one
// block through t.Logf when the call was still running at the watchdog or
// failed: a call that ended as the test expects prints nothing. When the call
// ended by its context on a socket that hangDecide finds had received no reset,
// the iteration passes (finish reports true, celeris#1673) and nothing is hidden:
// the counted line and the shadow's verdict, then the full block as for a
// failing hang, one warning annotation when GITHUB_ACTIONS is true, and the block
// appended to CELERIS_CONNLOSS_BLOCKS. Every other hang prints its block (and
// appends it) and reports false.
func (w *hangWatch) finish(t *testing.T, err error, failed bool) bool {
	o := w.settle(err, failed)
	if !o.repaired && !o.fired && !failed {
		return false
	}
	line := ""
	if o.repaired {
		line = w.repairLine()
		w.repairedAs = line
	}
	block := w.render(err, o.fired, o.ret, o.late)
	if o.repaired {
		t.Logf("%s\n  %s%s", line, w.shadowVerdict(), w.replayVerdict())
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			_, _ = fmt.Fprintf(os.Stdout, "\n%s\n", hangAnnotation(line))
		}
	}
	t.Logf("%s", block)
	hangAppendBlock(w.label, w.iter, block)
	return o.repaired
}

// take reads the process now. The server's events and the socket table come
// first and in that order, so that a Close in the facts is older than the table.
func (w *hangWatch) take() hangSnap {
	s := hangSnap{at: time.Now()}
	s.facts = w.log.facts()
	raw, err := w.readSockets()
	ports := w.log.ports(w.listen)
	if err != nil {
		s.sockErr = err
		s.sockets = fmt.Sprintf("      (the socket table could not be read: %v)\n", err)
	} else {
		s.sockets = hangFilterSockets(raw, ports)
		s.rows = hangParseSockets(raw)
	}
	s.derive(w.listen)
	s.goroutines = runtime.NumGoroutine()
	s.stacks, s.shown, s.total = hangStacks(hangStackBytes, w.gid)
	if w.pool != nil {
		s.pool = w.pool()
	}
	return s
}

// takeSockets is the part of take that reads the sockets: the server's events
// first, then the table, and the derived state of the driver's local port. It is
// the late snapshot; it takes no stacks and does not call the pool.
func (w *hangWatch) takeSockets() hangSnap {
	s := hangSnap{at: time.Now()}
	s.facts = w.log.facts()
	raw, err := w.readSockets()
	ports := w.log.ports(w.listen)
	if err != nil {
		s.sockErr = err
		s.sockets = fmt.Sprintf("      (the socket table could not be read: %v)\n", err)
	} else {
		s.sockets = hangFilterSockets(raw, ports)
		s.rows = hangParseSockets(raw)
	}
	s.derive(w.listen)
	return s
}

func (w *hangWatch) render(err error, fired bool, ret, late hangSnap) string {
	var b bytes.Buffer
	rel := func(t time.Time) string {
		return fmt.Sprintf("+%8.3fms", float64(t.Sub(w.log.start))/float64(time.Millisecond))
	}
	fmt.Fprintf(&b, "HANGDUMP %s iter %d\n", w.label, w.iter)
	fmt.Fprintf(&b, "  call: began %s, returned %s (%.3f s), the watchdog was still waiting for it: %v, err: %v (%T)\n",
		rel(w.begin), rel(w.end), w.end.Sub(w.begin).Seconds(), fired, err, err)
	fmt.Fprintf(&b, "  GOOS %s, GOMAXPROCS %d, fake server %s, ports of the iteration %v\n",
		runtime.GOOS, runtime.GOMAXPROCS(0), w.listen, w.log.ports(w.listen))
	b.WriteString("  client side: the driver dials its own socket and it is not wrapped; read its state from the sockets and goroutines below, and from the call's error and return time above\n")
	ev, dropped := w.log.snapshot()
	fmt.Fprintf(&b, "  server and call events (%d, %d dropped; sN is the Nth accepted connection: s1 the driver's, s2 the cancel exchange):\n", len(ev), dropped)
	for _, e := range ev {
		fmt.Fprintf(&b, "    %s %s", rel(e.at), hangConnName(e.conn))
		fmt.Fprintf(&b, " %s", e.what)
		if e.m != 0 || e.n != 0 {
			fmt.Fprintf(&b, " %d/%d", e.n, e.m)
		}
		if e.note != "" {
			fmt.Fprintf(&b, " %s", e.note)
		}
		if e.err != nil {
			fmt.Fprintf(&b, " err=%v", e.err)
		}
		b.WriteByte('\n')
	}
	if w.shadow != nil {
		fmt.Fprintf(&b, "  shadow plain client (same fake server code, own listener, no driver): %s\n", w.shadow.String())
		if w.shadowLog != nil {
			sev, _ := w.shadowLog.snapshot()
			for _, e := range sev {
				fmt.Fprintf(&b, "    shadow server %s %s", hangConnName(e.conn), e.what)
				if e.m != 0 || e.n != 0 {
					fmt.Fprintf(&b, " %d/%d", e.n, e.m)
				}
				if e.err != nil {
					fmt.Fprintf(&b, " err=%v", e.err)
				}
				b.WriteByte('\n')
			}
		}
	}
	for _, rp := range w.replays {
		fmt.Fprintf(&b, "  replay client, %s (the driver's exact request bytes, own listener of the same fake server code): %s\n", rp.mode, rp.res.String())
		if rp.log != nil {
			rev, _ := rp.log.snapshot()
			for _, e := range rev {
				fmt.Fprintf(&b, "    replay server %s %s", hangConnName(e.conn), e.what)
				if e.m != 0 || e.n != 0 {
					fmt.Fprintf(&b, " %d/%d", e.n, e.m)
				}
				if e.err != nil {
					fmt.Fprintf(&b, " err=%v", e.err)
				}
				b.WriteByte('\n')
			}
		}
	}
	if w.repairedAs != "" {
		fmt.Fprintf(&b, "  repair applied, the iteration passes: %s\n", w.repairedAs)
	}
	if w.why != "" {
		fmt.Fprintf(&b, "  repair not applied (a call that ended by its context passes only when its socket was still ESTABLISHED at the watchdog and is the connection the server closed): %s\n", w.why)
	}
	if fired {
		w.renderSnap(&b, "the call was still running "+hangLead.String()+" before its context ended", w.mid, rel)
	}
	if late.at != (time.Time{}) {
		w.renderSockets(&b, "the call was still running at "+hangLateAt.String()+" after it began, just before it returned: the late socket-table snapshot (only the sockets are taken)", late, rel)
	}
	if ret.at != (time.Time{}) {
		w.renderSnap(&b, "the call returned", ret, rel)
	}
	return b.String()
}

func (w *hangWatch) renderSnap(b *bytes.Buffer, title string, s hangSnap, rel func(time.Time) string) {
	fmt.Fprintf(b, "  snapshot at %s: %s\n", rel(s.at), title)
	if s.pool != "" {
		fmt.Fprintf(b, "    pool: %s\n", s.pool)
	}
	w.renderSocketRows(b, s)
	fmt.Fprintf(b, "    goroutines: %d in the process, %d blocks, %d shown (the driver's and the tests'; parked parallel tests left out; the cells that run beside this one are in it):\n%s", s.goroutines, s.total, s.shown, s.stacks)
}

// renderSockets prints a snapshot that holds only the socket table.
func (w *hangWatch) renderSockets(b *bytes.Buffer, title string, s hangSnap, rel func(time.Time) string) {
	fmt.Fprintf(b, "  snapshot at %s: %s\n", rel(s.at), title)
	w.renderSocketRows(b, s)
}

func (w *hangWatch) renderSocketRows(b *bytes.Buffer, s hangSnap) {
	fmt.Fprintf(b, "    driver socket: local port %s (the one row connected to the fake server; %d such rows), state %s, the fake server's side %s; the fake server accepted s1 from port %s; same connection: %s\n",
		hangOr(s.driverPort, "unknown"), s.driverRows, hangOr(s.driverSt, "none"), hangOr(s.serverSt, "no row"), hangOr(s.facts.s1Port, "none"), s.sameConn)
	fmt.Fprintf(b, "    sockets of the iteration's ports (state of the driver's local port: ESTABLISHED = no reset or close reached it; no row = closed):\n%s", s.sockets)
}

// hangGoroutineID is the number of the calling goroutine, from its own stack
// header ("goroutine 64 [running]:").
func hangGoroutineID() string {
	var b [32]byte
	n := runtime.Stack(b[:], false)
	id := bytes.TrimPrefix(b[:n], []byte("goroutine "))
	if i := bytes.IndexByte(id, ' '); i > 0 {
		id = id[:i]
	}
	return string(id)
}

// hangCompact shortens a goroutine block to one line per frame: the function
// without its arguments and the file with one directory and the line.
func hangCompact(blk string) string {
	lines := strings.Split(blk, "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		ln := lines[i]
		if i == 0 || strings.HasPrefix(ln, "created by ") {
			out = append(out, ln)
			if strings.HasPrefix(ln, "created by ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "\t") {
				out = append(out, "\t"+hangShortFile(lines[i+1]))
				i++
			}
			continue
		}
		if strings.HasPrefix(ln, "\t") {
			continue // a file line not taken with its function
		}
		fn := ln
		if j := strings.LastIndex(fn, "("); j > 0 && strings.HasSuffix(fn, ")") {
			fn = fn[:j]
		}
		if i+1 < len(lines) && strings.HasPrefix(lines[i+1], "\t") {
			fn += "  " + hangShortFile(lines[i+1])
			i++
		}
		out = append(out, "\t"+fn)
	}
	if len(out) > hangStackLines {
		out = append(out[:hangStackLines], "\t...")
	}
	return strings.Join(out, "\n")
}

// hangShortFile is "dir/file.go:line" of a stack's file line.
func hangShortFile(ln string) string {
	ln = strings.TrimSpace(ln)
	if j := strings.Index(ln, " +0x"); j > 0 {
		ln = ln[:j]
	}
	if j := strings.LastIndex(ln, "/"); j > 0 {
		if k := strings.LastIndex(ln[:j], "/"); k >= 0 {
			return ln[k+1:]
		}
	}
	return ln
}

func hangConnName(n int) string {
	if n == 0 {
		return "test"
	}
	return fmt.Sprintf("s%d", n)
}

// hangStacks returns the stacks of the goroutines that belong to the driver or to
// the tests, at most limit bytes of them, the driver's own frames first, with the
// number of goroutine blocks kept and the number the process has. The block of
// goroutine gid (the one making the call) comes first and is marked. A frame is
// one line: see hangCompact.
func hangStacks(limit int, gid string) (string, int, int) {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		if len(buf) >= 16<<20 {
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	blocks := strings.Split(strings.TrimSpace(string(buf)), "\n\n")
	type kept struct {
		prio int
		text string
	}
	var keep []kept
	for _, blk := range blocks {
		if strings.Contains(blk, "testing.(*T).Parallel") || strings.Contains(blk, "hangStacks") {
			continue
		}
		prio := -1
		for _, ln := range strings.Split(blk, "\n") {
			if !strings.HasPrefix(ln, "\t") {
				continue
			}
			switch {
			case strings.Contains(ln, "/driver/") && !strings.Contains(ln, "_test.go"):
				prio = 0
			case strings.Contains(ln, "_test.go") && prio < 0:
				prio = 1
			}
			if prio == 0 {
				break
			}
		}
		if prio < 0 {
			continue
		}
		text := hangCompact(blk)
		if gid != "" && strings.HasPrefix(blk, "goroutine "+gid+" [") {
			prio, text = -1, "<<< the goroutine of the call >>>\n"+text
		}
		keep = append(keep, kept{prio, text})
	}
	sort.SliceStable(keep, func(i, j int) bool { return keep[i].prio < keep[j].prio })
	var out strings.Builder
	shown := 0
	for _, k := range keep {
		if out.Len()+len(k.text) > limit {
			break
		}
		out.WriteString(k.text)
		out.WriteString("\n\n")
		shown++
	}
	if shown < len(keep) {
		fmt.Fprintf(&out, "(%d more goroutine blocks of the driver or the tests left out for size)\n", len(keep)-shown)
	}
	return out.String(), shown, len(blocks)
}

// hangTCPStates are the state names netstat and ss print.
var hangTCPStates = map[string]bool{
	"ESTABLISHED": true, "ESTAB": true, "LISTEN": true, "LISTENING": true, "SYN_SENT": true, "SYN-SENT": true,
	"SYN_RECV": true, "SYN_RECEIVED": true, "SYN-RECV": true, "FIN_WAIT_1": true, "FIN_WAIT_2": true,
	"FIN-WAIT-1": true, "FIN-WAIT-2": true, "FIN_WAIT1": true, "FIN_WAIT2": true, "TIME_WAIT": true,
	"TIME-WAIT": true, "CLOSE_WAIT": true, "CLOSE-WAIT": true, "CLOSING": true, "LAST_ACK": true,
	"LAST-ACK": true, "CLOSED": true,
}

// hangReadSockets returns the operating system's TCP table as text, from
// netstat (ss on Linux). A failure is returned, never fatal: this runs only when
// an iteration hangs or fails.
func hangReadSockets() (string, error) {
	var name string
	var args []string
	switch runtime.GOOS {
	case "windows":
		name, args = "netstat", []string{"-ano", "-p", "TCP"}
	case "linux":
		name, args = "ss", []string{"-tan"}
	default:
		// "-p tcp" prints nothing under some macOS shells; "-f inet" lists the same rows.
		name, args = "netstat", []string{"-an", "-f", "inet"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil && len(out) == 0 {
		return "", fmt.Errorf("%s %s failed: %w", name, strings.Join(args, " "), err)
	}
	return string(out), nil
}

// hangFilterSockets keeps the header and the rows of out (a netstat or ss
// listing) that name one of ports on a loopback address, and counts all rows by
// state. When out has no TCP row at all it says so with what it did read, so
// that a listing in a format this does not know is visible in the dump.
func hangFilterSockets(out string, ports []string) string {
	states := map[string]int{}
	var rows, header []string
	for _, ln := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		f := strings.Fields(ln)
		if len(f) == 0 {
			continue
		}
		if strings.Contains(ln, "Local Address") {
			header = append(header, ln)
			continue
		}
		for _, s := range f {
			if hangTCPStates[strings.ToUpper(s)] {
				states[strings.ToUpper(s)]++
				break
			}
		}
		for _, f1 := range f {
			if !strings.Contains(f1, "127.0.0.1") && !strings.Contains(f1, "[::1]") {
				continue
			}
			hit := false
			for _, p := range ports {
				if strings.HasSuffix(f1, ":"+p) || strings.HasSuffix(f1, "."+p) {
					hit = true
				}
			}
			if hit {
				rows = append(rows, ln)
				break
			}
		}
	}
	var b strings.Builder
	for _, h := range header {
		fmt.Fprintf(&b, "      %s\n", strings.TrimSpace(h))
	}
	for i, r := range rows {
		if i == hangSockRows {
			fmt.Fprintf(&b, "      (%d more rows left out)\n", len(rows)-i)
			break
		}
		fmt.Fprintf(&b, "      %s\n", strings.TrimSpace(r))
	}
	if len(rows) == 0 {
		b.WriteString("      (no row names a port of the iteration)\n")
	}
	if len(states) == 0 {
		first, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
		fmt.Fprintf(&b, "      (the listing has no TCP state at all: %d bytes read, first line %q)\n", len(out), first)
	}
	keys := make([]string, 0, len(states))
	for k := range states {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString("      all rows by state:")
	for _, k := range keys {
		fmt.Fprintf(&b, " %s=%d", k, states[k])
	}
	b.WriteByte('\n')
	return b.String()
}

// The recorder's own tests: they print nothing, they only check.

func TestHangDumpSocketRows(t *testing.T) {
	const windows = "\r\nActive Connections\r\n\r\n  Proto  Local Address          Foreign Address        State           PID\r\n" +
		"  TCP    127.0.0.1:50110        0.0.0.0:0              LISTENING       4242\r\n" +
		"  TCP    127.0.0.1:50123        127.0.0.1:50110        ESTABLISHED     4242\r\n" +
		"  TCP    127.0.0.1:50999        127.0.0.1:50998        TIME_WAIT       0\r\n"
	const darwin = "Active Internet connections (including servers)\n" +
		"Proto Recv-Q Send-Q  Local Address          Foreign Address        (state)\n" +
		"tcp4       0      0  127.0.0.1.50123        127.0.0.1.50110        CLOSE_WAIT\n" +
		"tcp4       0      0  127.0.0.1.50999        127.0.0.1.50998        TIME_WAIT\n"
	const ss = "State   Recv-Q  Send-Q   Local Address:Port    Peer Address:Port\n" +
		"ESTAB   0       0        127.0.0.1:50123       127.0.0.1:50110\n" +
		"TIME-WAIT 0     0        127.0.0.1:50999       127.0.0.1:50998\n"
	for _, c := range []struct {
		name, in string
		want     []string
		not      []string
	}{
		{"windows", windows, []string{"50123", "ESTABLISHED=1", "TIME_WAIT=1", "LISTENING=1", "50110"}, []string{"50999        127.0.0.1:50998"}},
		{"darwin", darwin, []string{"127.0.0.1.50123", "CLOSE_WAIT=1"}, []string{"50998        TIME_WAIT"}},
		{"ss", ss, []string{"127.0.0.1:50123", "ESTAB=1"}, []string{"50999"}},
		{"empty", "Proto/ID Flags Local Address Foreign Address (state)\n", []string{"no TCP state at all"}, nil},
	} {
		got := hangFilterSockets(c.in, []string{"50123", "50110"})
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q missing from\n%s", c.name, w, got)
			}
		}
		for _, w := range c.not {
			if strings.Contains(got, w) {
				t.Errorf("%s: %q must not be in\n%s", c.name, w, got)
			}
		}
	}
}

// TestHangDumpRender fires the watchdog at once, reads the block it renders for a
// call that did not end, and checks that it holds what the dump is for and stays
// bounded; a call that ends in time stops the timer and takes no snapshot.
func TestHangDumpRender(t *testing.T) {
	w := newHangWatch("unit", 0)
	w.log.add(1, "accept", 0, 0, nil, "127.0.0.1:50123")
	w.log.add(1, "Write reply", 10, 20, nil, "ccPartial")
	w.arm(hangLead, "127.0.0.1:50110", func() string { return "pool-counters" })
	<-w.done
	if w.mid.goroutines == 0 || w.mid.pool != "pool-counters" || w.mid.stacks == "" {
		t.Fatalf("the watchdog took no snapshot: %+v", w.mid)
	}
	w.timer2.Stop()
	out := w.render(context.DeadlineExceeded, true, w.take(), hangSnap{})
	for _, want := range []string{"HANGDUMP unit iter 0", "s1 accept", "Write reply 10/20", "pool-counters", "the goroutine of the call", "was still running", "the call returned"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing from the block:\n%s", want, out)
		}
	}
	if len(out) > 80<<10 {
		t.Errorf("the block is %d bytes", len(out))
	}
	q := newHangWatch("quiet", 0)
	q.arm(time.Hour, "127.0.0.1:1", nil)
	if !q.timer.Stop() {
		t.Fatal("a call that ends in time found the watchdog fired")
	}
}
