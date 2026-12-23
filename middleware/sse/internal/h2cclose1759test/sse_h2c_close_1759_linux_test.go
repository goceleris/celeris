//go:build linux

package h2cclose1759test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	stdengine "github.com/goceleris/celeris/internal/engine/std"
	"github.com/goceleris/celeris/internal/probe"
	h2stream "github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1759: a Close answer over h2c.
//
// Over HTTP/2 the drain goroutine (or a blocking Send, or a Broker's drain) is
// parked in the engine's wait for the peer's flow-control window, and the wait
// listened to the stream's context only: ClientPolicyClose, BrokerPolicyClose and
// Client.Close cancelled the Client's own context, which the wait never saw, so
// the stream and its goroutine lived until the stall judge's verdict (a minimum
// rate over WriteTimeout) and, at WriteTimeout -1, for ever.
//
// The rule (the stall rule): a Close answer sets the stream's abort intent and
// wakes the parked write; it no longer resets anything itself. From then on the
// parked write goes on only while the client keeps granting window: every grant
// that lets bytes go restarts a 2 s bound (stallBound1759), and when 2 s pass
// with none the WAITER resets the stream with RST_STREAM(CANCEL) (std: the write
// is cut, the x/net server answers INTERNAL_ERROR). So a client that READS, however
// slowly (steps under 2 s), gets what was queued and END_STREAM, as over HTTP/1.1;
// a client that has stopped is cut 2 s after its last progress, at every
// WriteTimeout, -1 included.
//
// Cells: a raw h2c client that keeps reading frames, with an INITIAL_WINDOW_SIZE
// of 0 and window granted only as a test says (grant). Every cell runs on epoll,
// io_uring (when the runner has it), adaptive and std.
//
//   - TestH2CCloseAnswerEndsStream1759: the client grants nothing, ever (a stalled
//     client): the stream ends 2 s (stallBound1759) after the Close answer, plus a
//     margin, by RST_STREAM(CANCEL) on the native engines, an end on std; at
//     WriteTimeout 1 s the code is not asserted (the abort's bound or the judge's
//     verdict ends it, whichever comes first); the std cells at 1 s end at about
//     1 s by the watchdog and pass on main, the native ones do not (the judge's
//     verdict is at about 4 s);
//   - TestH2CReadingClientGetsEverythingAfterClose1759 (HARD 7): the client grants
//     in small steps under 2 s apart after the answer: every queued event, in
//     order, then END_STREAM, never RST_STREAM. It PASSES ON MAIN (and on the
//     rule): it guards the behaviour main and HTTP/1.1 have for a client that
//     reads, which the immediate reset of rounds 1 and 2 broke; it is not a
//     detector of #1759;
//   - TestH2CStallAfterCloseIsCutTwoSecondsAfterTheLastProgress1759: it grants a
//     few steps and stops;
//   - TestH2CCloseAnswerWhileStarting1759: a policy Close answered in OnConnect
//     (the Client is starting), for a client that grants nothing (cut within the
//     stall bound; detects the missing intent at the start) and for one that reads
//     (everything, then END_STREAM);
//   - TestH2CCloseInOnConnectWithARetryLine1759: Client.Close called in OnConnect
//     (the lock is free) (the hold limit closing the starting Client is in
//     middleware/sse, TestH2CHoldLimitCloseWithARetryLine1759), RetryInterval set, so that the start's closed-before-start
//     response writes the retry line, which waits for the client's window: for a
//     client that grants nothing the stream ends within the stall bound (detects
//     the missing intent on the uncontended path), for one that reads the headers,
//     the retry line and END_STREAM arrive;
//   - TestH2CTeardownKeepsAHeartbeatsEnd1759 PASSES ON MAIN too (it guards the
//     handler's teardown of round 2: it fails only on a version that aborts in the
//     teardown), and so do TestH2CCloseRacesTheJudgeAndThePeer1759 and the controls.
//
// Under the sticky intent a Close cannot cut a write that is making progress: it
// can end a stream with RST_STREAM(CANCEL) instead of END_STREAM only when the
// write it found waits 2 s without a grant (the stall rule), which is no race with
// a short write that is not blocked.
const (
	// prodBound1759 is the engines' progress bound after a Close answer in
	// production: the cells that pin the real value run with it.
	prodBound1759 = 2 * time.Second
	// shortBound1759 is the bound the other cells run with (useBound1759): the
	// engines' bound is a variable that tests shorten (stream.SetAbortStallBoundForTest,
	// std.SetAbortStallBoundForTest), so that the file does not spend 2 s on every
	// cell. Every time bound of a cell is relative to the bound in force.
	shortBound1759 = 400 * time.Millisecond
	// stallMargin1759 is what the tests add to the bound for a loaded runner.
	stallMargin1759 = 1500 * time.Millisecond
	// readStep1759 is the reading client's grant, in bytes, every readEvery1759().
	readStep1759 = 400
	// readBound1759 is how long the reading cells wait for END_STREAM.
	readBound1759 = 15 * time.Second
)

// stallBound1759 is the bound in force for the current cell (test code only; the
// tests of this file do not run in parallel). useBound1759 sets it.
var stallBound1759 = prodBound1759

// closeBound1759 is the latest a stalled stream ends after the answer.
func closeBound1759() time.Duration { return stallBound1759 + stallMargin1759 }

// readEvery1759 is how often the reading client grants: 3/20 of the bound, well
// under it (300 ms at the production 2 s, 60 ms at the short bound).
func readEvery1759() time.Duration { return stallBound1759 * 3 / 20 }

// useBound1759 sets the abort bound of both engines (the native h2 wait and the std
// write bound) and the test's own, for the rest of t.
func useBound1759(t *testing.T, d time.Duration) {
	t.Helper()
	restoreStream := h2stream.SetAbortStallBoundForTest(d)
	restoreStd := stdengine.SetAbortStallBoundForTest(d)
	old := stallBound1759
	stallBound1759 = d
	t.Cleanup(func() {
		stallBound1759 = old
		restoreStd()
		restoreStream()
	})
}

// eventData1759 is the data of event number n: "nNNN-" and padding to 140 bytes,
// so that an event is 148 bytes on the wire and a step of readStep1759 does not
// carry a whole number of them.
func eventData1759(n int) string {
	return fmt.Sprintf("n%03d-", n) + strings.Repeat("x", 135)
}

// parseEvents1759 splits what the client received into the data of its whole
// events and what is left over (an event cut short). An event is the lines up to
// a blank line; its data is its "data: " lines, and any other field is skipped: a
// Broker with a ReplayStore gives each event an "id: N" line ahead of its data
// (broker.go assigns the id), so "id: 1\ndata: n001-..." is the event whose data
// is "n001-...".
func parseEvents1759(b []byte) (events []string, rest string) {
	s := string(b)
	for {
		i := strings.Index(s, "\n\n")
		if i < 0 {
			return events, s
		}
		var data []string
		for _, line := range strings.Split(s[:i], "\n") {
			if d, ok := strings.CutPrefix(line, "data: "); ok {
				data = append(data, d)
			}
		}
		events = append(events, strings.Join(data, "\n"))
		s = s[i+2:]
	}
}

var payload1759 = strings.Repeat("x", 100)

// closeAfterPark1759 is the allowance that the waits for the end of a cell add for
// the external Close, which is made as soon as the handler's blocking Send is
// PARKED (waitParked1759: no fixed sleep decides it).
const closeAfterPark1759 = 150 * time.Millisecond

// parkedStacks1759 counts the goroutines parked in a write that waits for the
// client's window: on the native engines in the h2 send-window wait
// (AwaitSendWindowRate), on std in x/net's flow-controlled write
// (writeDataFromHandler). A goroutine that is there holds the Client's lock when it
// is a Send, a drain or a heartbeat of this package's cells (nothing else of the
// cells waits for a window). It needs no production seam: the test reads its own
// process's stacks.
func parkedStacks1759() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "AwaitSendWindowRate") || strings.Contains(g, "writeDataFromHandler") {
			n++
		}
	}
	return n
}

// parkBase1759 is parkedStacks1759 when the current test's server was started (a
// goroutine of an earlier test that is still parked is not this test's).
var parkBase1759 atomic.Int64

// waitParked1759 waits until a write of this test's stream is parked for the
// client's window (more such goroutines than when the server started), polling
// every 2 ms for up to 3 s, and returns whether it saw it. The external Close of a
// cell is made after it: the Send holds the Client's lock by then, so Close finds it
// taken, sets the intent and waits, which is the case the cells are about. A
// fixed sleep (150 ms before) left the whole sleep as the window in which a loaded
// -race runner might not have got the Send as far as its lock. What can still be
// racy: a runner that never shows the stack (the poll gives up after 3 s and
// logs it, and the cell then fails with its own message, not silently), and, on
// std, a stack frame of another name than writeDataFromHandler (same outcome).
// Nothing else: the signal is the parked write itself.
func waitParked1759(tb testing.TB) bool {
	tb.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if int64(parkedStacks1759()) > parkBase1759.Load() {
			return true
		}
	}
	tb.Logf("waitParked1759: no write parked for the window after 3 s: the external Close is made anyway")
	return false
}

// h2c1759 is a raw h2c client of one stream (id 1) that records what the server
// does with it.
type h2c1759 struct {
	tb   testing.TB
	conn net.Conn
	fr   *http2.Framer
	wmu  sync.Mutex

	mu         sync.Mutex
	gotHeaders chan struct{}
	ended      chan struct{} // closed at the first end of stream 1 (or of the connection)
	readerDone chan struct{}
	end        endEvent1759
	rsts       int
	dataBytes  int
	dataAfter  int // DATA frames after the end
	data       []byte
	headersAt  time.Time
}

type endEvent1759 struct {
	kind string // "end_stream", "rst", or "conn"
	code http2.ErrCode
	at   time.Time
	err  error
}

func (e endEvent1759) String() string {
	switch e.kind {
	case "rst":
		return "RST_STREAM(" + e.code.String() + ")"
	case "conn":
		return fmt.Sprintf("connection ended: %v", e.err)
	}
	return e.kind
}

// dialH2c1759 speaks h2c by hand to addr (the preface, SETTINGS with
// INITIAL_WINDOW_SIZE window, one GET /events with END_STREAM), waits for the
// response HEADERS of stream 1, and goes on reading frames in the background:
// it acknowledges SETTINGS and PING, credits the connection window for the DATA
// it receives, and never credits the stream's: grant does.
func dialH2c1759(tb testing.TB, addr string, window uint32) *h2c1759 {
	tb.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		tb.Fatalf("dial: %v", err)
	}
	c := &h2c1759{
		tb: tb, conn: conn, fr: http2.NewFramer(conn, conn),
		gotHeaders: make(chan struct{}), ended: make(chan struct{}), readerDone: make(chan struct{}),
	}
	tb.Cleanup(c.close)
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
		tb.Fatalf("preface: %v", err)
	}
	if err := c.fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: window}); err != nil {
		tb.Fatalf("settings: %v", err)
	}
	var hb bytes.Buffer
	enc := hpack.NewEncoder(&hb)
	for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", addr}, {":path", "/events"}, {"accept", "text/event-stream"}} {
		if err := enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}); err != nil {
			tb.Fatal(err)
		}
	}
	if err := c.fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
		tb.Fatalf("headers: %v", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})
	go c.read()
	select {
	case <-c.gotHeaders:
	case <-c.ended:
		// Both channels can be closed by the time this select runs (a stream
		// that ends at once, as a Close before the start does): headers first.
		c.mu.Lock()
		seen := !c.headersAt.IsZero()
		c.mu.Unlock()
		if !seen {
			tb.Fatalf("the stream ended before its response headers: %v", c.endEvent())
		}
	case <-time.After(10 * time.Second):
		tb.Fatal("no response headers within 10 s")
	}
	return c
}

func (c *h2c1759) close() {
	_ = c.conn.Close()
	<-c.readerDone
}

func (c *h2c1759) markEnd(e endEvent1759) {
	// c.mu is held.
	if c.end.kind != "" {
		return
	}
	e.at = time.Now()
	c.end = e
	close(c.ended)
}

func (c *h2c1759) read() {
	defer close(c.readerDone)
	for {
		f, err := c.fr.ReadFrame()
		if err != nil {
			c.mu.Lock()
			c.markEnd(endEvent1759{kind: "conn", err: err})
			c.mu.Unlock()
			return
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				c.wmu.Lock()
				_ = c.fr.WriteSettingsAck()
				c.wmu.Unlock()
			}
		case *http2.PingFrame:
			if !f.IsAck() {
				c.wmu.Lock()
				_ = c.fr.WritePing(true, f.Data)
				c.wmu.Unlock()
			}
		case *http2.GoAwayFrame:
			c.mu.Lock()
			c.markEnd(endEvent1759{kind: "conn", err: fmt.Errorf("GOAWAY %v", f.ErrCode)})
			c.mu.Unlock()
		case *http2.HeadersFrame:
			if f.StreamID != 1 {
				continue
			}
			c.mu.Lock()
			if c.headersAt.IsZero() {
				c.headersAt = time.Now()
				close(c.gotHeaders)
			}
			if f.StreamEnded() {
				c.markEnd(endEvent1759{kind: "end_stream"})
			}
			c.mu.Unlock()
		case *http2.DataFrame:
			if f.StreamID != 1 {
				continue
			}
			if n := len(f.Data()); n > 0 {
				c.wmu.Lock()
				_ = c.fr.WriteWindowUpdate(0, uint32(n))
				c.wmu.Unlock()
			}
			c.mu.Lock()
			if c.end.kind != "" {
				c.dataAfter++
			}
			c.dataBytes += len(f.Data())
			c.data = append(c.data, f.Data()...)
			if f.StreamEnded() {
				c.markEnd(endEvent1759{kind: "end_stream"})
			}
			c.mu.Unlock()
		case *http2.RSTStreamFrame:
			if f.StreamID != 1 {
				continue
			}
			c.mu.Lock()
			c.rsts++
			c.markEnd(endEvent1759{kind: "rst", code: f.ErrCode})
			c.mu.Unlock()
		}
	}
}

// reset sends RST_STREAM(CANCEL) for stream 1, as a client that gives up does.
func (c *h2c1759) reset() {
	c.wmu.Lock()
	_ = c.fr.WriteRSTStream(1, http2.ErrCodeCancel)
	c.wmu.Unlock()
}

// grant gives stream 1 n bytes of window.
func (c *h2c1759) grant(n uint32) {
	c.wmu.Lock()
	_ = c.fr.WriteWindowUpdate(1, n)
	c.wmu.Unlock()
}

// received returns a copy of the DATA bytes of stream 1 so far.
func (c *h2c1759) received() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.data...)
}

// readerSteps grants step bytes every every until stop is closed, counting the
// grants; lastAt is the time of the latest one.
func (c *h2c1759) readerSteps(step uint32, every time.Duration, steps int, stop <-chan struct{}) (lastAt *atomic.Int64) {
	lastAt = new(atomic.Int64)
	go func() {
		tk := time.NewTicker(every)
		defer tk.Stop()
		for n := 0; steps <= 0 || n < steps; n++ {
			c.grant(step)
			lastAt.Store(time.Now().UnixNano())
			select {
			case <-stop:
				return
			case <-tk.C:
			}
		}
	}()
	return lastAt
}

func (c *h2c1759) endEvent() endEvent1759 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.end
}

// await waits up to d for the stream to end and returns how.
func (c *h2c1759) await(d time.Duration) (endEvent1759, bool) {
	select {
	case <-c.ended:
		return c.endEvent(), true
	case <-time.After(d):
		return endEvent1759{}, false
	}
}

// counts returns the RST_STREAM frames of stream 1, the DATA bytes and the DATA
// frames that arrived after its end.
func (c *h2c1759) counts() (rsts, dataBytes, dataAfter int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rsts, c.dataBytes, c.dataAfter
}

// cell1759 is one engine of the matrix; the route is async (the h2 stream runs
// on the worker pool, as the SSE package requires on the native engines).
type cell1759 struct {
	name   string
	engine celeris.EngineType
}

func cells1759(t *testing.T) []cell1759 {
	t.Helper()
	var cells []cell1759
	for _, c := range nonReadCells888(t) {
		if strings.HasSuffix(c.name, "/sync") {
			continue
		}
		cells = append(cells, cell1759{strings.TrimSuffix(c.name, "/async"), c.engine})
	}
	// The io_uring and adaptive cells exist only where the runner has the tier
	// (nonReadCells888 leaves them out otherwise, with a log line): a cell that
	// does not run is a skip with its reason, one per test function, never a
	// silent omission.
	if p := probe.Probe(); p.IOUringTier < celerisengine.High || !p.ProvidedBuffers {
		reason := fmt.Sprintf("io_uring tier=%s kernel=%s provided_buffers=%v: no io_uring cell on this runner", p.IOUringTier.String(), p.KernelVersion, p.ProvidedBuffers)
		for _, name := range []string{"io_uring", "adaptive"} {
			t.Run(name, func(t *testing.T) { t.Skip(reason) })
		}
	}
	return cells
}

func (c cell1759) native() bool { return c.engine != celeris.Std }

// rec1759 is what a server of these cells records.
type rec1759 struct {
	disconnected chan time.Time // OnDisconnect ran (one value)
	closeAt      atomic.Int64   // unix nanos: when the Close answer was given (or Close called)
	slow         atomic.Int32   // OnSlowClient / OnSlowSubscriber calls
	dropped      atomic.Int32   // of them, the ones that answered Drop
	closeRet     chan error     // Client.Close's return, for the external-Close shape
	sendRet      chan error     // the parked Send's return, for the external-Close shape
	sendAt       atomic.Int64   // unix nanos: when that Send returned
	handlerDone  chan time.Time // the handler returned (one value)
	subscribed   chan struct{}
}

func newRec1759() *rec1759 {
	return &rec1759{
		disconnected: make(chan time.Time, 1),
		closeRet:     make(chan error, 1),
		sendRet:      make(chan error, 1),
		handlerDone:  make(chan time.Time, 1),
		subscribed:   make(chan struct{}, 1),
	}
}

func (r *rec1759) markClose() { r.closeAt.CompareAndSwap(0, time.Now().UnixNano()) }

func (r *rec1759) closedAt() time.Time { return time.Unix(0, r.closeAt.Load()) }

func (r *rec1759) onDisconnect(*celeris.Context, *sse.Client) {
	select {
	case r.disconnected <- time.Now():
	default:
	}
}

func wtName1759(wt time.Duration) string {
	if wt < 0 {
		return "wt-1"
	}
	return "wt" + wt.String()
}

func serve1759(tb testing.TB, cell cell1759, wt time.Duration, h celeris.HandlerFunc) (addr string, shutdown func()) {
	tb.Helper()
	// The goroutines of the SSE package that exist before this test's stream (a
	// leak of an earlier test) are not this test's: noGoroutineLeft1759 compares
	// against them. The tests of this file do not run in parallel.
	n, _ := sseGoroutines1759()
	sseBase1759.Store(int64(n))
	parkBase1759.Store(int64(parkedStacks1759()))
	return startSSEServerCfg(tb, celeris.Config{
		Engine:          cell.engine,
		AsyncHandlers:   true,
		WriteTimeout:    wt,
		ShutdownTimeout: 2 * time.Second,
	}, true, h)
}

// sseBase1759 is how many goroutines of the SSE package or the send-window wait
// existed when the current test's server was started.
var sseBase1759 atomic.Int64

// sseGoroutines1759 counts the goroutines that the SSE package or the h2 send
// window's wait still holds (their stacks name them). The test's own goroutines
// are in package sse_test, which "middleware/sse." does not match.
func sseGoroutines1759() (int, string) {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var left []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "celeris/middleware/sse.") || strings.Contains(g, "AwaitSendWindowRate") {
			left = append(left, g)
		}
	}
	return len(left), strings.Join(left, "\n\n")
}

// noGoroutineLeft1759 waits up to 5 s for the goroutines the stream held to be
// gone: no more of the SSE package's or parked in the send window's wait (the
// drain, the handler, a Broker's drain, the heartbeat, a Close) than there were
// when the test's server started (sseBase1759: a leak of an earlier test does
// not fail this one). That count is the assertion. The process's total (runtime.NumGoroutine) is logged against
// what it was before the connection, not asserted: the engines and the h2 worker
// pool may keep goroutines they started for the first stream, which says nothing
// about this one.
func noGoroutineLeft1759(t *testing.T, before int) {
	t.Helper()
	var n int
	var stacks string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		n, stacks = sseGoroutines1759()
		if n <= int(sseBase1759.Load()) {
			t.Logf("goroutines: %d before the connection, %d now; SSE package or send-window wait: %d (at the start of the test: %d)", before, runtime.NumGoroutine(), n, sseBase1759.Load())
			return
		}
		if time.Now().After(deadline) {
			break
		}
	}
	t.Errorf("goroutines left after the stream ended: %d of the SSE package or the send-window wait, %d at the start of the test (%d in all, %d before the connection):\n%s", n, sseBase1759.Load(), runtime.NumGoroutine(), before, stacks)
}

// wantClosed1759 is the common read of a stream whose Close answer was given
// (closeAt) while its write was parked and the client grants nothing: it ends
// stallBound1759 after the answer (not before, not later than closeBound1759), by
// RST_STREAM(CANCEL) on the native engines (an end of any kind on std, whose
// server resets with INTERNAL_ERROR); no END_STREAM, one RST_STREAM for the
// stream, and nothing after it. At WriteTimeout 1 s the abort's bound or the
// stall judge's verdict ends it, whichever comes first (the verdict for a client
// that grants nothing is at about four windows, 4 s; std's watchdog cuts at about
// 1 s): then the bound is the upper one only and any reset code is accepted.
func wantClosed1759(t *testing.T, cell cell1759, wt time.Duration, c *h2c1759, r *rec1759) {
	t.Helper()
	ev, ok := c.await(closeBound1759() + 3*time.Second)
	if !ok {
		t.Fatalf("the stream did not end within %v of the Close answer: a Close answer does not end an h2c stream (celeris#1759)", closeBound1759()+3*time.Second)
	}
	took := ev.at.Sub(r.closedAt())
	t.Logf("%s: the stream ended %v after the Close answer: %s", cell.name, took.Round(time.Millisecond), ev)
	if took > closeBound1759() {
		t.Errorf("the stream ended %v after the Close answer, want within %v", took, closeBound1759())
	}
	judged := wt == time.Second // the cells at 1 s: the code and the lower bound are not asserted
	if !judged && took < stallBound1759-300*time.Millisecond {
		t.Errorf("the stream ended %v after the Close answer, before the %v progress bound: a Close answer must not cut at once (it would drop what a reading client is still taking)", took, stallBound1759)
	}
	if cell.native() {
		if ev.kind != "rst" || (!judged && ev.code != http2.ErrCodeCancel) {
			t.Errorf("the stream ended with %s, want RST_STREAM(CANCEL) from a Close answer", ev)
		}
	} else if ev.kind == "conn" {
		t.Errorf("std ended the whole connection (%s), want the stream only", ev)
	}
	select {
	case at := <-r.disconnected:
		t.Logf("OnDisconnect ran %v after the end", at.Sub(ev.at).Round(time.Millisecond))
	case <-time.After(5 * time.Second):
		t.Errorf("OnDisconnect did not run within 5 s of the end of the stream")
	}
	time.Sleep(150 * time.Millisecond) // a second reset, or data after the first, would be here
	rsts, _, after := c.counts()
	if ev.kind == "rst" && rsts != 1 {
		t.Errorf("%d RST_STREAM frames for the stream, want exactly 1", rsts)
	}
	if after != 0 {
		t.Errorf("%d DATA frames after the end of the stream", after)
	}
}

// close1759 is a shape that answers Close, run against every cell.
type close1759 struct {
	name string
	// run sets up the server, parks its write and has the Close answer given;
	// it returns when the answer has been given.
	run func(t *testing.T, cell cell1759, wt time.Duration) (c *h2c1759, r *rec1759, before int)
}

// slowClientServer1759 serves a queued SSE stream whose OnSlowClient answers
// policy: the handler sends an event every 2 ms until its Send fails or its
// context ends. The first event parks the drain in the window wait (the client
// grants none), the next 4 fill the queue, and the one after is the slow client.
func slowClientServer1759(tb testing.TB, cell cell1759, wt time.Duration, policy sse.ClientPolicy) (string, *rec1759, func()) {
	r := newRec1759()
	h := sse.New(sse.Config{
		HeartbeatInterval: -1,
		MaxQueueDepth:     4,
		OnSlowClient: func(*sse.Client, sse.Event) sse.ClientPolicy {
			r.slow.Add(1)
			if policy == sse.ClientPolicyClose {
				r.markClose()
			} else {
				r.dropped.Add(1)
			}
			return policy
		},
		OnDisconnect: r.onDisconnect,
		Handler: func(client *sse.Client) {
			defer func() {
				select {
				case r.handlerDone <- time.Now():
				default:
				}
			}()
			ctx := client.Context()
			for i := 1; ; i++ {
				if err := client.Send(sse.Event{Data: eventData1759(i)}); err != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Millisecond):
				}
			}
		},
	})
	addr, shutdown := serve1759(tb, cell, wt, h)
	return addr, r, shutdown
}

// closeShapes1759 are the shapes that answer Close while a write is parked for
// the client's window: OnSlowClient answering Close with a full queue, a blocking
// Send with Client.Close from another goroutine (the event is extSize bytes),
// and the Broker's Close, by callback and by the default of a store.
func closeShapes1759(extSize int) []close1759 {
	return []close1759{
		{"slowclient-close", func(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int) {
			addr, r, shutdown := slowClientServer1759(t, cell, wt, sse.ClientPolicyClose)
			t.Cleanup(shutdown)
			before := runtime.NumGoroutine()
			c := dialH2c1759(t, addr, 0)
			deadline := time.Now().Add(5 * time.Second)
			for r.slow.Load() == 0 {
				if time.Now().After(deadline) {
					t.Fatal("OnSlowClient never ran")
				}
				time.Sleep(5 * time.Millisecond)
			}
			return c, r, before
		}},
		{"external-close", func(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int) {
			// A blocking Send parks in the window wait, holding the Client's lock;
			// another goroutine's Close is the answer.
			r := newRec1759()
			h := sse.New(sse.Config{
				HeartbeatInterval: -1,
				OnDisconnect:      r.onDisconnect,
				Handler: func(client *sse.Client) {
					defer func() {
						select {
						case r.handlerDone <- time.Now():
						default:
						}
					}()
					go func() {
						waitParked1759(t) // the Send below is parked: it holds the lock
						r.markClose()
						r.closeRet <- client.Close()
					}()
					err := client.Send(sse.Event{Data: strings.Repeat("x", extSize)})
					r.sendAt.Store(time.Now().UnixNano())
					r.sendRet <- err
				},
			})
			addr, shutdown := serve1759(t, cell, wt, h)
			t.Cleanup(shutdown)
			before := runtime.NumGoroutine()
			c := dialH2c1759(t, addr, 0)
			return c, r, before
		}},
		{"broker-close", func(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int) {
			return brokerCase1759(t, cell, wt, sse.BrokerPolicyClose, false)
		}},
		{"broker-default-close-with-store", func(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int) {
			return brokerCase1759(t, cell, wt, sse.BrokerPolicyClose, true)
		}},
	}
}

// TestH2CCloseAnswerEndsStream1759 is the finding: every shape that answers
// Close while the write is parked for the client's window, with a client that
// grants nothing (a stalled one), ends the stream 2 s (stallBound1759) after the
// answer, within closeBound1759, on every engine and at every WriteTimeout, -1
// included. Not before: that is TestH2CReadingClientGetsEverythingAfterClose1759.
//
// The std cells at WriteTimeout 1 s (named ".../control-passes-on-main") are
// controls, not detectors: std's write watchdog ends the stalled stream at about
// 1 s, inside the bound, with or without the fix. The native cells at 1 s are not:
// the judge's verdict for a client that grants nothing comes at about four windows
// (4.6 s on main in docker-run-2), past the bound, and the abort ends them at 2 s.
// The native cells at 30 s and -1 and std at 30 s and -1 fail on main too.
func TestH2CCloseAnswerEndsStream1759(t *testing.T) {
	shapes := closeShapes1759(len(payload1759))
	byName := map[string]close1759{}
	for _, sh := range shapes {
		byName[sh.name] = sh
	}
	// The plan, per engine (six cells; each shape covers a path once, at -1, the
	// hard one; 30 s only where it adds a case, 1 s as the control/detector pair):
	//   slowclient-close -1   ClientPolicyClose with a full queue (sendQueued) -> the
	//                          drain's parked write; runs with the PRODUCTION 2 s bound:
	//                          the SOFT item (2 s after the answer, not before) is pinned
	//                          here, for every native engine and std;
	//   slowclient-close 30 s the judge (about 4 x 30 s) does not end it: the abort does;
	//   external-close -1     Client.Close's contended branch (a blocking Send parked);
	//   broker-close -1       the Broker's policy Close (settleSlow's go Close);
	//   broker-default-close-with-store -1  the default Close of a Broker with a store;
	//   external-close 1 s    the WriteTimeout 1 s pair (std: control; native: detector).
	plan := []struct {
		shape string
		wt    time.Duration
		real  bool
	}{
		{"slowclient-close", -1, true},
		{"slowclient-close", 30 * time.Second, false},
		{"external-close", -1, false},
		{"broker-close", -1, false},
		{"broker-default-close-with-store", -1, false},
		{"external-close", time.Second, false},
	}
	for _, cell := range cells1759(t) {
		for _, pl := range plan {
			sh, wt := byName[pl.shape], pl.wt
			{
				name := cell.name + "/" + sh.name + "/" + wtName1759(wt)
				if pl.real {
					name += "/production-2s-bound"
				}
				if wt == time.Second && !cell.native() {
					// std's own write watchdog cuts the parked write at about 1 s: these
					// pass on main. On the native engines the judge's verdict for a client
					// that grants nothing comes at about 4 windows (4 s at 1 s), past the
					// bound, so those cells fail on main and are not controls.
					name += "/control-passes-on-main"
				}
				t.Run(name, func(t *testing.T) {
					if pl.real {
						useBound1759(t, prodBound1759)
					} else {
						useBound1759(t, shortBound1759)
					}
					c, r, before := sh.run(t, cell, wt)
					wantClosed1759(t, cell, wt, c, r)
					if sh.name == "external-close" {
						select {
						case err := <-r.closeRet:
							// nil: the handler's teardown (the Send returns when the stream
							// ends) closes the Client before the Close that waited for the
							// lock gets it, and a Close that finds the Client closed returns
							// nil; if the Close wins, our own abort's mark gives nil too. At
							// WriteTimeout 1 s the native engines' stream is ended by the
							// abort's bound (about 2 s) or the judge's verdict (about 4 s),
							// and a Close that wins after the judge's reset returns the
							// cancellation, as on main: either is accepted there. The
							// mapping itself is TestH2CCloseReturnValueByCause1759.
							if wt == time.Second && cell.native() {
								if err != nil && !errors.Is(err, context.Canceled) {
									t.Errorf("Client.Close returned %v, want nil or context.Canceled", err)
								}
							} else if err != nil {
								t.Errorf("Client.Close returned %v after our own abort, want nil", err)
							}
						case <-time.After(2 * time.Second):
							t.Error("Client.Close did not return")
						}
						select {
						case err := <-r.sendRet:
							// On std over h2c detachedWriter.flush drops the Flush error and
							// returns nil, so after the cut the Send can return nil: there the
							// assertion is that the Send RETURNED (below, it did not stay
							// parked) after the Close; the native engines return the reset's
							// error.
							if err == nil && cell.native() {
								t.Error("the parked Send returned nil, want its error")
							}
							if at := time.Unix(0, r.sendAt.Load()); at.Before(r.closedAt()) {
								t.Errorf("the Send returned %v before the Close: the client's window was not zero", r.closedAt().Sub(at))
							}
						case <-time.After(2 * time.Second):
							t.Error("the parked Send did not return")
						}
					}
					c.close()
					noGoroutineLeft1759(t, before)
				})
			}
		}
	}
}

// brokerCase1759 serves a Broker subscriber with a buffer of 2 whose drain parks
// on the client's window, publishes until the subscriber's queue overflows, and
// returns once the policy has answered. withStore is the default policy of a
// Broker with a ReplayStore (a slow subscriber is closed): no callback is set.
func brokerCase1759(t *testing.T, cell cell1759, wt time.Duration, policy sse.BrokerPolicy, withStore bool) (*h2c1759, *rec1759, int) {
	t.Helper()
	r := newRec1759()
	cfg := sse.BrokerConfig{SubscriberBuffer: 2}
	if withStore {
		cfg.ReplayStore = sse.NewRingBuffer(100)
	} else {
		cfg.OnSlowSubscriber = func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy {
			r.slow.Add(1)
			if policy == sse.BrokerPolicyClose {
				r.markClose()
			} else {
				r.dropped.Add(1)
			}
			return policy
		}
	}
	b := sse.NewBroker(cfg)
	t.Cleanup(b.Close)
	h := sse.New(sse.Config{
		HeartbeatInterval: -1,
		OnDisconnect:      r.onDisconnect,
		Handler: func(client *sse.Client) {
			defer func() {
				select {
				case r.handlerDone <- time.Now():
				default:
				}
			}()
			unsub := b.Subscribe(client)
			defer unsub()
			r.subscribed <- struct{}{}
			<-client.Context().Done()
		},
	})
	addr, shutdown := serve1759(t, cell, wt, h)
	t.Cleanup(shutdown)
	before := runtime.NumGoroutine()
	c := dialH2c1759(t, addr, 0)
	select {
	case <-r.subscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("the subscriber never subscribed")
	}
	// The first event parks the subscriber's drain in the window wait, the next
	// two fill its buffer, the one after overflows it.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 400; i++ {
			select {
			case <-stop:
				return
			default:
			}
			b.Publish(sse.Event{Data: eventData1759(i)})
			time.Sleep(3 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { close(stop); wg.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for b.ClosedSubscribers() == 0 && b.DroppedEvents() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the Broker never applied its slow-subscriber policy")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if withStore {
		// The default policy has no callback to stamp its answer: the answer is
		// taken to be given when the Broker's counter shows it (up to a few
		// milliseconds late, which the bound's 2 s absorbs).
		r.markClose()
	}
	return c, r, before
}

// TestH2CDropAnswerKeepsStream1759 is the control of the cells above: the same
// shapes with Drop as the answer. The policy ran and its answer applied (the
// callback was seen, the events were counted dropped), and the stream, with a
// client that grants nothing, is NOT ended by it: at WriteTimeout 30 s and -1
// nothing resets it within 1.5 s, and once the client grants a window the stream
// carries data again and ends only with the client's connection.
func TestH2CDropAnswerKeepsStream1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		// Per engine: slowclient-drop and broker-drop at -1 (the hard one): each
		// shape's code path once.
		for _, pl := range []struct {
			shape string
			wt    time.Duration
		}{{"slowclient-drop", -1}, {"broker-drop", -1}} {
			shape, wt := pl.shape, pl.wt
			{
				t.Run(cell.name+"/"+shape+"/"+wtName1759(wt), func(t *testing.T) {
					// An abort that a Drop wrongly caused would end the stream within the
					// bound: the short one makes the wait below (twice the bound) short.
					useBound1759(t, shortBound1759)
					var c *h2c1759
					var r *rec1759
					var before int
					var dropped func() uint64
					if shape == "slowclient-drop" {
						addr, rr, shutdown := slowClientServer1759(t, cell, wt, sse.ClientPolicyDrop)
						t.Cleanup(shutdown)
						r = rr
						before = runtime.NumGoroutine()
						c = dialH2c1759(t, addr, 0)
						deadline := time.Now().Add(5 * time.Second)
						for r.slow.Load() < 3 {
							if time.Now().After(deadline) {
								t.Fatal("OnSlowClient never ran")
							}
							time.Sleep(5 * time.Millisecond)
						}
						dropped = func() uint64 { return uint64(r.dropped.Load()) }
					} else {
						var b *sse.Broker
						c, r, before, b = brokerDropCase1759(t, cell, wt)
						dropped = b.DroppedEvents
					}
					if ev, ended := c.await(2 * stallBound1759); ended {
						t.Fatalf("a Drop answer ended the stream: %s", ev)
					}
					if dropped() == 0 {
						t.Error("no event was counted dropped: the policy's answer was not applied")
					}
					// The stream is alive: a window now brings the data that was held.
					c.grant(1 << 20)
					deadline := time.Now().Add(5 * time.Second)
					for {
						if _, n, _ := c.counts(); n > 0 {
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("no DATA after the client granted a window: the stream was lost")
						}
						time.Sleep(5 * time.Millisecond)
					}
					select {
					case <-r.disconnected:
						t.Fatal("OnDisconnect ran while the stream was alive")
					default:
					}
					c.close()
					select {
					case <-r.disconnected:
					case <-time.After(5 * time.Second):
						t.Fatal("OnDisconnect did not run after the client left")
					}
					noGoroutineLeft1759(t, before)
				})
			}
		}
	}
}

func brokerDropCase1759(t *testing.T, cell cell1759, wt time.Duration) (*h2c1759, *rec1759, int, *sse.Broker) {
	t.Helper()
	r := newRec1759()
	b := sse.NewBroker(sse.BrokerConfig{
		SubscriberBuffer: 2,
		OnSlowSubscriber: func(*sse.Client, *sse.PreparedEvent) sse.BrokerPolicy {
			r.slow.Add(1)
			r.dropped.Add(1)
			return sse.BrokerPolicyDrop
		},
	})
	t.Cleanup(b.Close)
	h := sse.New(sse.Config{
		HeartbeatInterval: -1,
		OnDisconnect:      r.onDisconnect,
		Handler: func(client *sse.Client) {
			unsub := b.Subscribe(client)
			defer unsub()
			r.subscribed <- struct{}{}
			<-client.Context().Done()
		},
	})
	addr, shutdown := serve1759(t, cell, wt, h)
	t.Cleanup(shutdown)
	before := runtime.NumGoroutine()
	c := dialH2c1759(t, addr, 0)
	select {
	case <-r.subscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("the subscriber never subscribed")
	}
	for i := 0; i < 8; i++ {
		b.Publish(sse.Event{Data: payload1759})
		time.Sleep(3 * time.Millisecond)
	}
	deadline := time.Now().Add(5 * time.Second)
	for r.slow.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("OnSlowSubscriber never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return c, r, before, b
}

// TestH2CControls1759: what must NOT change.
//
//   - teardown: a client that reads slowly (it IS reading: it grants window in
//     small steps) keeps its stream when the handler returns with events still
//     queued: every event arrives and the stream ends with END_STREAM, no reset;
//   - Close with no stall: a Close that finds no write in progress ends the
//     stream with END_STREAM after what was sent;
//   - Close before start: a Close in OnConnect answers with the headers and the
//     end of the response, no body, no reset; a ClientPolicyClose answered
//     before the start (OnConnect fills the queue) is not a reset either.
func TestH2CControls1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		// None of these waits on the abort's bound, so one WriteTimeout (-1, the hard
		// one) covers each.
		for _, wt := range []time.Duration{-1} {
			name := cell.name + "/" + wtName1759(wt)
			t.Run(name+"/teardown-flushes-a-slow-reader", func(t *testing.T) {
				r := newRec1759()
				const events = 8
				h := sse.New(sse.Config{
					HeartbeatInterval: -1,
					MaxQueueDepth:     16,
					OnDisconnect:      r.onDisconnect,
					Handler: func(client *sse.Client) {
						for i := 0; i < events; i++ {
							if err := client.Send(sse.Event{Data: payload1759}); err != nil {
								return
							}
						}
						// The drain is parked on the client's window; the handler returns, and
						// the teardown flushes the queue as the client grants.
						time.Sleep(50 * time.Millisecond)
					},
				})
				addr, shutdown := serve1759(t, cell, wt, h)
				t.Cleanup(shutdown)
				c := dialH2c1759(t, addr, 0)
				time.Sleep(150 * time.Millisecond) // the handler has returned, the drain waits
				if ev, ended := c.await(50 * time.Millisecond); ended {
					t.Fatalf("the stream ended before the client read: %s", ev)
				}
				stop := make(chan struct{})
				go func() {
					tk := time.NewTicker(20 * time.Millisecond)
					defer tk.Stop()
					for {
						select {
						case <-stop:
							return
						case <-tk.C:
							c.grant(64)
						}
					}
				}()
				defer close(stop)
				ev, ok := c.await(15 * time.Second)
				if !ok {
					t.Fatal("the stream did not end: a slow reader's stream was lost")
				}
				_, n, _ := c.counts()
				t.Logf("ended: %s after %d DATA bytes", ev, n)
				if ev.kind != "end_stream" {
					t.Errorf("the stream ended with %s, want END_STREAM after the flush", ev)
				}
				// Each event is "data: " + payload + "\n\n".
				if want := events * (len("data: ") + len(payload1759) + 2); n != want {
					t.Errorf("%d DATA bytes before END_STREAM, want %d: every queued event is flushed", n, want)
				}
				if rsts, _, _ := c.counts(); rsts != 0 {
					t.Errorf("%d RST_STREAM frames, want none", rsts)
				}
			})
			t.Run(name+"/close-without-a-stall-ends-gracefully", func(t *testing.T) {
				r := newRec1759()
				h := sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnDisconnect:      r.onDisconnect,
					Handler: func(client *sse.Client) {
						for i := 0; i < 3; i++ {
							if err := client.Send(sse.Event{Data: payload1759}); err != nil {
								return
							}
						}
						r.closeRet <- client.Close()
					},
				})
				addr, shutdown := serve1759(t, cell, wt, h)
				t.Cleanup(shutdown)
				c := dialH2c1759(t, addr, 65535)
				ev, ok := c.await(5 * time.Second)
				if !ok {
					t.Fatal("the stream did not end after Close")
				}
				if ev.kind != "end_stream" {
					t.Errorf("the stream ended with %s, want END_STREAM", ev)
				}
				if _, n, _ := c.counts(); n != 3*(len("data: ")+len(payload1759)+2) {
					t.Errorf("%d DATA bytes, want the 3 events", n)
				}
				if err := <-r.closeRet; err != nil {
					t.Errorf("Close returned %v", err)
				}
			})
			for _, how := range []string{"close-in-onconnect", "policy-close-before-start"} {
				t.Run(name+"/"+how+"-ends-gracefully", func(t *testing.T) {
					r := newRec1759()
					cfg := sse.Config{HeartbeatInterval: -1, OnDisconnect: r.onDisconnect, Handler: func(*sse.Client) {}}
					if how == "close-in-onconnect" {
						cfg.OnConnect = func(_ *celeris.Context, client *sse.Client) error { return client.Close() }
					} else {
						cfg.MaxQueueDepth = 1
						cfg.OnSlowClient = func(*sse.Client, sse.Event) sse.ClientPolicy { return sse.ClientPolicyClose }
						cfg.OnConnect = func(_ *celeris.Context, client *sse.Client) error {
							// Nothing drains the queue before the start: the second event is the
							// slow client, and the answer is Close.
							for i := 0; i < 3; i++ {
								_ = client.Send(sse.Event{Data: payload1759})
							}
							return nil
						}
					}
					addr, shutdown := serve1759(t, cell, wt, sse.New(cfg))
					t.Cleanup(shutdown)
					c := dialH2c1759(t, addr, 65535)
					ev, ok := c.await(5 * time.Second)
					if !ok {
						t.Fatal("the stream did not end")
					}
					if ev.kind != "end_stream" {
						t.Errorf("the stream ended with %s, want END_STREAM (headers and end, nothing reset)", ev)
					}
					if rsts, _, _ := c.counts(); rsts != 0 {
						t.Errorf("%d RST_STREAM frames, want none: a Close before the start is graceful", rsts)
					}
					if how == "close-in-onconnect" {
						if _, n, _ := c.counts(); n != 0 {
							t.Errorf("%d DATA bytes, want none", n)
						}
					}
				})
			}
		}
	}
}

// judgeWT1759 is the WriteTimeout at which the stall judge's verdict comes well
// before the abort's 2 s bound. The verdict for a client that grants nothing is
// not at WriteTimeout: the record of a pool handler's wait is held for three more
// windows as a "tail" (write_deadline.go holdsLocked: what is held is under one
// floor, and writeIdleWindows is 3), so it comes at the fourth window end, about
// 4 x WriteTimeout after the wait began: 0.8 s at 200 ms, against the abort's bound
// at about 2 s after the Close, which is made as soon as the Send is parked. At 1 s it is about 4 s, later
// than the abort's bound (docker-run-2/section-MAIN.txt: the 1 s cells ended at
// 4.63 s on main).
const judgeWT1759 = 200 * time.Millisecond

// TestH2CCloseReturnValueByCause1759: what Client.Close returns when its parked
// write ends, by the cause that cancelled the stream. A blocking Send parks for a
// client that grants nothing (window 0) and an external Close, made as soon as the Send is parked (waitParked1759), sets
// the abort intent and waits for the lock.
//
// The handler waits for that Close to return before it returns itself. Without
// that, the handler's teardown (Client.close(false), run when the Send returns)
// takes the lock first, sets the Client closed, and the external Close then finds
// it closed and returns nil whatever the cause: that is also what main's Close
// does in that order, and it hides the mapping this test is for.
//
//   - own-abort: nothing else happens: the engine's abort resets the stream 2 s
//     after the intent (the waiter's reset, marked as the abort's own): Close
//     returns nil;
//   - peer-reset: the client sends RST_STREAM(CANCEL) as soon as it sees the Close
//     start, long before the abort's bound: the peer's reset cancelled the stream
//     and sw.Close reports it (EndOutbound refuses a cancelled stream with
//     context.Canceled, on main too), so Close returns context.Canceled (native);
//   - judge: WriteTimeout judgeWT1759 (200 ms): the judge's verdict (INTERNAL_ERROR,
//     about 0.8 s after the write began to wait) comes before the abort's bound
//     (about 2 s after the Close): Close returns context.Canceled (native), and the cell
//     asserts the code, so that it fails loudly if the bounds ever raced.
//
// On std the abort is a cut of the write and Close ends with no error whichever
// cause ended the write (closed() returns nil, as it did on main): nil in all three.
func TestH2CCloseReturnValueByCause1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, cause := range []string{"own-abort", "peer-reset", "judge"} {
			t.Run(cell.name+"/"+cause, func(t *testing.T) {
				// The judge cell keeps the production bound: its verdict (0.8 s) must come
				// before the abort's bound (the bound after the Close, made at the park), which a
				// shortened 400 ms bound (0.55 s) would not leave room for.
				if cause == "judge" {
					useBound1759(t, prodBound1759)
				} else {
					useBound1759(t, shortBound1759)
				}
				r := newRec1759()
				h := sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnDisconnect:      r.onDisconnect,
					Handler: func(client *sse.Client) {
						closeDone := make(chan struct{})
						go func() {
							defer close(closeDone)
							waitParked1759(t) // the Send below is parked: it holds the lock
							r.markClose()
							r.closeRet <- client.Close()
						}()
						r.sendRet <- client.Send(sse.Event{Data: payload1759})
						// Not before the external Close has returned: see the test's doc.
						select {
						case <-closeDone:
						case <-time.After(10 * time.Second):
						}
					},
				})
				wt := 30 * time.Second
				if cause == "judge" {
					wt = judgeWT1759
				}
				addr, shutdown := serve1759(t, cell, wt, h)
				t.Cleanup(shutdown)
				before := runtime.NumGoroutine()
				c := dialH2c1759(t, addr, 0)
				if cause == "peer-reset" {
					for r.closeAt.Load() == 0 {
						time.Sleep(200 * time.Microsecond)
					}
					c.reset()
				}
				ev, ok := c.await(closeAfterPark1759 + closeBound1759() + 3*time.Second)
				if cause != "peer-reset" && !ok {
					t.Fatal("the stream did not end")
				}
				var err error
				select {
				case err = <-r.closeRet:
				case <-time.After(5 * time.Second):
					t.Fatal("Client.Close did not return")
				}
				t.Logf("%s: the stream ended with %s; Client.Close returned %v", cause, ev, err)
				switch {
				case !cell.native(), cause == "own-abort":
					if err != nil {
						t.Errorf("Client.Close returned %v, want nil", err)
					}
				default: // peer-reset, judge, native engines
					if !errors.Is(err, context.Canceled) {
						t.Errorf("Client.Close returned %v, want context.Canceled (the %s cancelled the stream, not our abort)", err, cause)
					}
				}
				if cause == "judge" && cell.native() && (ev.kind != "rst" || ev.code != http2.ErrCodeInternal) {
					t.Errorf("the stream ended with %s, want the judge's RST_STREAM(INTERNAL_ERROR): the abort's bound was reached first", ev)
				}
				if cause == "own-abort" && cell.native() && (ev.kind != "rst" || ev.code != http2.ErrCodeCancel) {
					t.Errorf("the stream ended with %s, want RST_STREAM(CANCEL)", ev)
				}
				select {
				case <-r.disconnected:
				case <-time.After(5 * time.Second):
					t.Error("OnDisconnect did not run")
				}
				c.close()
				noGoroutineLeft1759(t, before)
			})
		}
	}
}

// TestH2CCloseRacesTheJudgeAndThePeer1759: a Close that lands when the stall
// judge (WriteTimeout 1 s) or the client's own RST_STREAM ends the same stream
// sends no second reset and leaves nothing behind. The external-Close shape: a
// blocking Send parks in the window wait, and another goroutine's Close comes
// when the arm says.
//
//   - judge: the Close comes at 1 s, when the judge's verdict is due (the judge
//     waits WriteTimeout from the moment the write began to wait): whichever is
//     first, the stream gets one RST_STREAM, CANCEL if the Close was first and
//     INTERNAL_ERROR if the judge was (the test logs which), the parked Send
//     returns an error, and Close returns nil or, when the judge's reset came
//     first and the Close then found the lock free, the reset's error, as it did
//     before;
//   - peer: the client sends RST_STREAM(CANCEL) the moment it sees the Close
//     start; the server sends at most one RST_STREAM of its own;
//   - stall-peer: the client sends it when the engine's 2 s bound after the Close
//     runs out (the stall rule's own reset): the two race, one RST_STREAM goes.
func TestH2CCloseRacesTheJudgeAndThePeer1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, arm := range []string{"judge", "peer", "stall-peer"} {
			// Both arms pass on main (the judge's own reset, the peer's own reset ends
			// the parked Send there too): they are regression guards for the
			// one-reset rule, not detectors of #1759, and are named so.
			t.Run(cell.name+"/"+arm+"-control-passes-on-main", func(t *testing.T) {
				useBound1759(t, shortBound1759)
				r := newRec1759()
				// judge: WriteTimeout judgeWT1759 and the Close at 4 x that, where the
				// judge's verdict falls (see judgeWT1759), so the two race; the other arms
				// race the peer's reset against the Close and against the engine's own.
				closeAfter, wt := 4*judgeWT1759, judgeWT1759
				switch arm {
				case "peer":
					closeAfter, wt = closeAfterPark1759, 30*time.Second
				case "stall-peer":
					closeAfter, wt = closeAfterPark1759, 30*time.Second
				}
				h := sse.New(sse.Config{
					HeartbeatInterval: -1,
					OnDisconnect:      r.onDisconnect,
					Handler: func(client *sse.Client) {
						go func() {
							if arm == "judge" {
								time.Sleep(closeAfter) // the Close is meant to land when the verdict falls
							} else {
								waitParked1759(t) // the Send below is parked: it holds the lock
							}
							r.markClose()
							r.closeRet <- client.Close()
						}()
						r.sendRet <- client.Send(sse.Event{Data: payload1759})
					},
				})
				addr, shutdown := serve1759(t, cell, wt, h)
				t.Cleanup(shutdown)
				before := runtime.NumGoroutine()
				c := dialH2c1759(t, addr, 0)
				if arm != "judge" {
					for r.closeAt.Load() == 0 {
						time.Sleep(200 * time.Microsecond)
					}
					if arm == "stall-peer" {
						// The client resets when the engine's progress bound after the Close
						// runs out: the two resets race, and one RST_STREAM goes.
						time.Sleep(time.Until(r.closedAt().Add(stallBound1759)))
					}
					c.reset()
				}
				if arm == "judge" {
					ev, ok := c.await(closeAfter + closeBound1759() + 3*time.Second)
					if !ok {
						t.Fatal("the stream did not end")
					}
					t.Logf("the stream ended %v after the Close started: %s", ev.at.Sub(r.closedAt()).Round(time.Millisecond), ev)
				}
				// In the peer arm the client ended the stream itself: the server may send
				// no reset at all (the peer's came first), and what is asserted is below.
				select {
				case err := <-r.closeRet:
					t.Logf("Client.Close returned %v", err)
					// Peer arm: if the peer's reset wakes the Send before the Close's
					// TryLock, the Close finds the lock free and returns the reset's
					// error (context.Canceled), as on main. Where the abort is the cause
					// (every cell of TestH2CCloseAnswerEndsStream1759) nil is strict.
					if err != nil && arm != "judge" && !errors.Is(err, context.Canceled) {
						t.Errorf("Client.Close returned %v, want nil or context.Canceled", err)
					}
				case <-time.After(3 * time.Second):
					t.Error("Client.Close did not return")
				}
				select {
				case err := <-r.sendRet:
					// std: the Flush error is dropped (detachedWriter.flush), so the Send
					// may return nil after the cut; it returned, which is the assertion.
					if err == nil && cell.native() {
						t.Error("the parked Send returned nil, want its error")
					}
				case <-time.After(3 * time.Second):
					t.Error("the parked Send did not return")
				}
				select {
				case <-r.disconnected:
				case <-time.After(5 * time.Second):
					t.Error("OnDisconnect did not run")
				}
				time.Sleep(150 * time.Millisecond) // a second reset would be here
				rsts, _, after := c.counts()
				if rsts > 1 {
					t.Errorf("%d RST_STREAM frames from the server for the stream, want at most 1 (one for the stream)", rsts)
				}
				if arm == "judge" && cell.native() && rsts != 1 {
					t.Errorf("%d RST_STREAM frames, want exactly 1 on the native engines", rsts)
				}
				if after != 0 {
					t.Errorf("%d DATA frames after the end of the stream", after)
				}
				c.close()
				noGoroutineLeft1759(t, before)
			})
		}
	}
}

// TestH2CTeardownKeepsAHeartbeatsEnd1759 (HARD 6): the handler's teardown is not
// a Close answer. A default-like config with a short heartbeat, a client that
// grants no window at first: the heartbeat's write parks for the window holding
// the Client's lock; the handler returns; the teardown's close meets that held
// lock. It must wait for the write (the client then reads, granting a little
// at a time) and the stream must end with END_STREAM after the heartbeat bytes,
// never with RST_STREAM(CANCEL).
//
// Why it fails on a version that aborts in the teardown (reasoned from the
// code, not run): there the teardown's Close takes the contended branch (the
// heartbeat holds c.mu, parked in the window wait: sse.go heartbeat goroutine),
// calls abortWrite, and the stream is reset with CANCEL before the client has
// granted anything, so the client sees RST_STREAM and no END_STREAM.
func TestH2CTeardownKeepsAHeartbeatsEnd1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, wt := range []time.Duration{-1} { // no abort bound is involved: one WriteTimeout, the hard one
			t.Run(cell.name+"/"+wtName1759(wt), func(t *testing.T) {
				r := newRec1759()
				h := sse.New(sse.Config{
					HeartbeatInterval: 50 * time.Millisecond,
					OnDisconnect:      r.onDisconnect,
					Handler: func(client *sse.Client) {
						// Several heartbeats are due; the first parks for the window and
						// holds the lock. The handler returns then.
						time.Sleep(250 * time.Millisecond)
					},
				})
				addr, shutdown := serve1759(t, cell, wt, h)
				t.Cleanup(shutdown)
				before := runtime.NumGoroutine()
				c := dialH2c1759(t, addr, 0)
				time.Sleep(400 * time.Millisecond) // the handler has returned, the heartbeat write is parked
				if ev, ended := c.await(50 * time.Millisecond); ended {
					t.Fatalf("the stream ended before the client read: %s (the teardown aborted a write that a slow reader was about to flush?)", ev)
				}
				stop := make(chan struct{})
				go func() {
					tk := time.NewTicker(20 * time.Millisecond)
					defer tk.Stop()
					for {
						select {
						case <-stop:
							return
						case <-tk.C:
							c.grant(64)
						}
					}
				}()
				defer close(stop)
				ev, ok := c.await(15 * time.Second)
				if !ok {
					t.Fatal("the stream did not end")
				}
				_, n, _ := c.counts()
				t.Logf("ended: %s after %d DATA bytes", ev, n)
				if ev.kind != "end_stream" {
					t.Errorf("the stream ended with %s, want END_STREAM after the flush: the handler's teardown must not abort a write", ev)
				}
				if n == 0 {
					t.Error("no heartbeat bytes arrived before the end")
				}
				if rsts, _, _ := c.counts(); rsts != 0 {
					t.Errorf("%d RST_STREAM frames, want none", rsts)
				}
				select {
				case <-r.disconnected:
				case <-time.After(5 * time.Second):
					t.Error("OnDisconnect did not run")
				}
				c.close()
				noGoroutineLeft1759(t, before)
			})
		}
	}
}

// TestH2CReadingClientGetsEverythingAfterClose1759 is HARD 7: after a Close
// answer, a slow client that IS reading (it grants readStep1759 bytes every
// readEvery1759, starting after the answer, never 2 s without a grant) receives
// what was queued and then END_STREAM, never RST_STREAM, as over HTTP/1.1 and as
// on main for a client that reads.
//
//   - slowclient-close: OnSlowClient answering Close with a full queue
//     (MaxQueueDepth 4 plus the event in flight): all 5 events, in order;
//   - external-close: a blocking Send of 800 bytes (three steps) and Close from
//     another goroutine: the whole event, then the end;
//   - broker-close, broker-default-close-with-store: the events the subscriber's
//     drain had written, whole and in order from the first, at least one (the
//     Close takes the Client's lock when the in-flight write ends, sets it
//     closed, and the drain then drops what is left of its queue, as it does on
//     HTTP/1.1: this is not the rule's doing).
//
// It fails on cf69da53 and on f31858a2 (reasoned from the code, not run): there
// the Close answer resets the stream with CANCEL at once, before the first grant,
// so the client sees RST_STREAM and no END_STREAM.
func TestH2CReadingClientGetsEverythingAfterClose1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, sh := range closeShapes1759(800) {
			// One WriteTimeout (-1, the hard one: nothing but the rule ends the wait)
			// per shape; slowclient-close, the shape of the SOFT item (a client that
			// reads in steps under the bound is not cut), runs with the production
			// 2 s bound, the others with the short one.
			for _, wt := range []time.Duration{-1} {
				name := cell.name + "/" + sh.name + "/" + wtName1759(wt)
				bound := shortBound1759
				if sh.name == "slowclient-close" {
					bound = prodBound1759
					name += "/production-2s-bound"
				}
				t.Run(name, func(t *testing.T) {
					useBound1759(t, bound)
					c, r, before := sh.run(t, cell, wt)
					for deadline := time.Now().Add(5 * time.Second); r.closeAt.Load() == 0; time.Sleep(2 * time.Millisecond) {
						if time.Now().After(deadline) {
							t.Fatal("the Close answer was not given")
						}
					}
					if ev, ended := c.await(50 * time.Millisecond); ended {
						t.Fatalf("the stream ended %s at the Close answer, before the client granted anything: a Close answer must let a reading client finish", ev)
					}
					stop := make(chan struct{})
					c.readerSteps(readStep1759, readEvery1759(), 0, stop)
					defer close(stop)
					ev, ok := c.await(readBound1759)
					if !ok {
						t.Fatalf("the stream did not end within %v", readBound1759)
					}
					events, rest := parseEvents1759(c.received())
					t.Logf("ended: %s after %d events, %d bytes left over", ev, len(events), len(rest))
					if ev.kind != "end_stream" {
						t.Errorf("the stream ended with %s, want END_STREAM after what was queued", ev)
					}
					if rest != "" {
						t.Errorf("an event cut short: %q", rest)
					}
					switch sh.name {
					case "slowclient-close":
						if len(events) != 5 {
							t.Errorf("%d events, want 5 (the one in flight and the 4 queued)", len(events))
						}
					case "external-close":
						if len(events) != 1 || len(events[0]) != 800 {
							t.Errorf("events %d, want the one whole 800-byte event", len(events))
						}
					default:
						if len(events) < 1 {
							t.Error("no event: the in-flight event was lost")
						}
					}
					if sh.name != "external-close" {
						for i, e := range events {
							if want := eventData1759(i + 1); e != want {
								t.Errorf("event %d is %.24q, want %.24q: events must arrive whole and in order", i+1, e, want)
								break
							}
						}
					}
					if rsts, _, _ := c.counts(); rsts != 0 {
						t.Errorf("%d RST_STREAM frames, want none", rsts)
					}
					select {
					case <-r.disconnected:
					case <-time.After(5 * time.Second):
						t.Error("OnDisconnect did not run")
					}
					if sh.name == "external-close" {
						select {
						case err := <-r.closeRet:
							if err != nil {
								t.Errorf("Client.Close returned %v, want nil", err)
							}
						case <-time.After(2 * time.Second):
							t.Error("Client.Close did not return")
						}
						select {
						case err := <-r.sendRet:
							if err != nil {
								t.Errorf("the Send returned %v: its event was written whole, want nil", err)
							}
						case <-time.After(2 * time.Second):
							t.Error("the Send did not return")
						}
					}
					c.close()
					noGoroutineLeft1759(t, before)
				})
			}
		}
	}
}

// TestH2CStallAfterCloseIsCutTwoSecondsAfterTheLastProgress1759: the client reads
// for a few steps after the Close answer and then stops. The stream is cut 2 s
// (stallBound1759) after the last grant that let bytes go, not after the Close:
// RST_STREAM(CANCEL) on the native engines, which restart the bound at each grant;
// on std the write in flight is bound from its start (a write's progress inside
// it is not visible there), so only the upper bound is asserted: no later than
// 2 s plus the margin after the last grant. Three grants of 60 bytes, 300 ms
// apart, of a 148-byte event: the 180 bytes granted complete the first event and
// cut the second short, which is the write parked when the client stops.
func TestH2CStallAfterCloseIsCutTwoSecondsAfterTheLastProgress1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		// -1 only (the hard one): the restart of the bound at each grant does not
		// depend on the WriteTimeout. The bound is the short one (the production
		// 2 s is pinned by the cells of TestH2CCloseAnswerEndsStream1759 and
		// TestH2CReadingClientGetsEverythingAfterClose1759 that run with it).
		for _, wt := range []time.Duration{-1} {
			t.Run(cell.name+"/slowclient-close/"+wtName1759(wt), func(t *testing.T) {
				useBound1759(t, shortBound1759)
				addr, r, shutdown := slowClientServer1759(t, cell, wt, sse.ClientPolicyClose)
				t.Cleanup(shutdown)
				before := runtime.NumGoroutine()
				c := dialH2c1759(t, addr, 0)
				for deadline := time.Now().Add(5 * time.Second); r.closeAt.Load() == 0; time.Sleep(2 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("OnSlowClient never answered Close")
					}
				}
				time.Sleep(50 * time.Millisecond) // the intent is set and the write is waiting
				stop := make(chan struct{})
				defer close(stop)
				lastAt := c.readerSteps(60, readEvery1759(), 3, stop)
				ev, ok := c.await(closeBound1759() + 3*time.Second + 3*readEvery1759())
				if !ok {
					t.Fatal("the stream did not end: a client that stopped reading after the Close holds it")
				}
				sinceLast := ev.at.Sub(time.Unix(0, lastAt.Load()))
				t.Logf("ended: %s, %v after the last grant", ev, sinceLast.Round(time.Millisecond))
				if ev.kind == "end_stream" {
					t.Errorf("the stream ended with END_STREAM although the client stopped before the queue was flushed")
				}
				if sinceLast > closeBound1759() {
					t.Errorf("the stream ended %v after the last grant, want within %v", sinceLast, closeBound1759())
				}
				if cell.native() {
					if ev.kind != "rst" || ev.code != http2.ErrCodeCancel {
						t.Errorf("the stream ended with %s, want RST_STREAM(CANCEL)", ev)
					}
					if sinceLast < stallBound1759-300*time.Millisecond {
						t.Errorf("the stream ended %v after the last grant, want about %v: each grant that lets bytes go restarts the bound", sinceLast, stallBound1759)
					}
				}
				select {
				case <-r.disconnected:
				case <-time.After(5 * time.Second):
					t.Error("OnDisconnect did not run")
				}
				time.Sleep(150 * time.Millisecond)
				if rsts, _, after := c.counts(); rsts > 1 || after != 0 {
					t.Errorf("%d RST_STREAM frames (want at most 1), %d DATA frames after the end", rsts, after)
				}
				c.close()
				noGoroutineLeft1759(t, before)
			})
		}
	}
}

// TestH2CCloseAnswerWhileStarting1759: a ClientPolicyClose answered in OnConnect,
// while the Client is starting (MaxQueueDepth 1: the first event fills the queue,
// the second is the slow client, the answer is Close; nothing drains before the
// start). The intent is set then too, because it only affects a write that waits
// for the client's window.
//
//   - stalled: the client grants nothing. The drain writes the queued event after
//     the start and parks in the window wait; the intent set while starting makes
//     that wait end 2 s later (RST_STREAM(CANCEL) native, a stream end on std)
//     whatever the WriteTimeout, -1 included. It FAILS with the guard that skipped
//     the intent while starting (reasoned from the code, not run): the bit is then
//     never set, the drain parks with no bound at -1 (and at 30 s only the stall
//     judge or std's watchdog, 30 s later, ends it), and the handler's teardown
//     waits for it (<-drainDone). On std the answer comes before Detach: the
//     writer remembers it (abortPending) and Detach applies it;
//   - reading: the client grants readStep1759 every readEvery1759 from the start
//     of the response: it gets the one event that was queued, whole, then
//     END_STREAM, never RST_STREAM (a Close before the start stays graceful for a
//     client that reads). It passes with or without the guard.
func TestH2CCloseAnswerWhileStarting1759(t *testing.T) {
	for _, cell := range cells1759(t) {
		for _, wt := range []time.Duration{-1} { // the hard one; 30 s adds no case
			for _, mode := range []string{"stalled", "reading"} {
				t.Run(cell.name+"/"+mode+"/"+wtName1759(wt), func(t *testing.T) {
					useBound1759(t, shortBound1759)
					r := newRec1759()
					h := sse.New(sse.Config{
						HeartbeatInterval: -1,
						MaxQueueDepth:     1,
						OnSlowClient: func(*sse.Client, sse.Event) sse.ClientPolicy {
							r.slow.Add(1)
							r.markClose()
							return sse.ClientPolicyClose
						},
						OnDisconnect: r.onDisconnect,
						OnConnect: func(_ *celeris.Context, client *sse.Client) error {
							for i := 1; i <= 3; i++ {
								_ = client.Send(sse.Event{Data: eventData1759(i)})
							}
							return nil
						},
						Handler: func(client *sse.Client) { <-client.Context().Done() },
					})
					addr, shutdown := serve1759(t, cell, wt, h)
					t.Cleanup(shutdown)
					before := runtime.NumGoroutine()
					c := dialH2c1759(t, addr, 0)
					if r.slow.Load() == 0 {
						t.Fatal("OnSlowClient did not run in OnConnect")
					}
					if mode == "stalled" {
						wantClosed1759(t, cell, wt, c, r)
					} else {
						stop := make(chan struct{})
						c.readerSteps(readStep1759, readEvery1759(), 0, stop)
						defer close(stop)
						ev, ok := c.await(readBound1759)
						if !ok {
							t.Fatalf("the stream did not end within %v", readBound1759)
						}
						events, rest := parseEvents1759(c.received())
						if ev.kind != "end_stream" || rest != "" || len(events) != 1 || events[0] != eventData1759(1) {
							t.Errorf("ended %s with %d events %.24q and %q left over, want the one queued event whole, then END_STREAM", ev, len(events), events, rest)
						}
						if rsts, _, _ := c.counts(); rsts != 0 {
							t.Errorf("%d RST_STREAM frames, want none", rsts)
						}
						select {
						case <-r.disconnected:
						case <-time.After(5 * time.Second):
							t.Error("OnDisconnect did not run")
						}
					}
					c.close()
					noGoroutineLeft1759(t, before)
				})
			}
		}
	}
}

// TestH2CCloseInOnConnectWithARetryLine1759: Client.Close called from OnConnect
// takes a free lock, so no write is found in progress; the stream's start then
// writes the headers, the retry line and the end of the response (the
// closed-before-start response), and the retry line waits for the client's window
// when the client grants none (INITIAL_WINDOW_SIZE 0). The same holds for the
// Broker's failed replay read, which calls Close the same way (broker.go).
//
//   - stalled: the stream ends within the stall bound of the Close (RST_STREAM
//     CANCEL native, a stream end on std), at WriteTimeout 30 s and -1. It FAILS
//     without the intent that Client.close sets when it is starting (reasoned from
//     the code, not run): with the lock free the contended branch, which set the
//     intent before, is not taken, so nothing marks the stream; the retry line
//     parks in the wait with no abort bound; at -1 nothing ends it (no judge),
//     at 30 s the judge does, 30 s later, past the bound; on std the Close came
//     before the Detach and nothing was remembered for it. The stream and the
//     goroutine that runs it are held until the client leaves;
//   - reading: the client grants readStep1759 every readEvery1759 from the start
//     of the response: HEADERS, the retry line (and nothing else), END_STREAM, no
//     RST_STREAM, OnDisconnect. It passes with or without the fix.
func TestH2CCloseInOnConnectWithARetryLine1759(t *testing.T) {
	const retryLine = "retry: 3000\n\n"
	for _, cell := range cells1759(t) {
		for _, wt := range []time.Duration{30 * time.Second, -1} {
			for _, mode := range []string{"stalled", "reading"} {
				for _, how := range []string{"close"} {
					// The hold-limit variants of this test are in middleware/sse
					// (TestH2CHoldLimitCloseWithARetryLine1759: they need its in-package
					// SetHoldLimit). Per engine here: stalled/close at -1 and 30 s (the
					// judge does not end it either way) and reading/close at -1.
					if wt != -1 && mode != "stalled" {
						continue
					}
					t.Run(cell.name+"/"+mode+"/"+how+"/"+wtName1759(wt), func(t *testing.T) {
						useBound1759(t, shortBound1759)
						r := newRec1759()
						h := sse.New(sse.Config{
							HeartbeatInterval: -1,
							RetryInterval:     3000,
							OnDisconnect:      r.onDisconnect,
							OnConnect: func(_ *celeris.Context, client *sse.Client) error {
								r.markClose()
								return client.Close()
							},
							Handler: func(*sse.Client) {},
						})
						addr, shutdown := serve1759(t, cell, wt, h)
						t.Cleanup(shutdown)
						before := runtime.NumGoroutine()
						c := dialH2c1759(t, addr, 0)
						if mode == "stalled" {
							wantClosed1759(t, cell, wt, c, r)
						} else {
							stop := make(chan struct{})
							c.readerSteps(readStep1759, readEvery1759(), 0, stop)
							defer close(stop)
							ev, ok := c.await(readBound1759)
							if !ok {
								t.Fatalf("the stream did not end within %v", readBound1759)
							}
							if got := string(c.received()); ev.kind != "end_stream" || got != retryLine {
								t.Errorf("ended %s with %q, want END_STREAM after %q", ev, got, retryLine)
							}
							if rsts, _, _ := c.counts(); rsts != 0 {
								t.Errorf("%d RST_STREAM frames, want none", rsts)
							}
							select {
							case <-r.disconnected:
							case <-time.After(5 * time.Second):
								t.Error("OnDisconnect did not run")
							}
						}
						c.close()
						noGoroutineLeft1759(t, before)
					})
				}
			}
		}
	}
}
