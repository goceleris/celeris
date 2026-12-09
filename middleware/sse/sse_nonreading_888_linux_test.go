//go:build linux

package sse_test

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// A client that stays connected and reads nothing of an SSE stream
// (celeris#888 items 38 and 39, celeris#884 item 69).
//
// On epoll and io_uring a detached connection was exempt from WriteTimeout
// (checkTimeouts skipped it), and Client.Send never parks there: the stream's
// drain goroutine empties the 4-slot queue into the engine's own buffer, so
// ClientPolicyClose was never reached either. Nothing ended the stream of a
// client that took nothing, short of the 64 MiB cap on what the engine holds
// for it. WriteTimeout now bounds it as "no progress for WriteTimeout" (the
// peer takes no byte of what the engine has queued for it), and the close
// reaches the stream through SetWSDetachClose, so OnDisconnect runs about
// WriteTimeout after the stream stalled, as it does on std.

const nonReadWriteTimeout888 = time.Second

// disconnect888 is what OnDisconnect reports: when it ran, and how many events
// dropEarly dropped on a full queue before that (logged by the test, never by
// OnDisconnect, which can run after the subtest has returned).
type disconnect888 struct {
	at    time.Time
	early int64
	// slowClose is when OnSlowClient answered ClientPolicyClose for the first
	// time (zero: it never did), and started when the handler began: a stream
	// ended by a full queue is not one ended by the stall bound.
	slowClose time.Time
	started   time.Time
	// slowDepth and slowDropped are the queue depth and the client's dropped
	// count when OnSlowClient first answered ClientPolicyClose (zero without
	// slowClose). exit is how the handler's loop ended: the first of a Send
	// error, the context's end, or a Send that found the queue closed, with
	// the time and the queue depth at that moment (nil when the handler is
	// still running at OnDisconnect, which cannot happen: the stream's
	// teardown follows the handler's return).
	slowDepth   int
	slowDropped uint64
	exit        *handlerExit888
}

// handlerExit888 is where serve888's handler stopped sending, and why: the
// observable end of the stream from the producer's side. The engine's own
// reason for a close (the stall sweep, the send cap, a peer reset) is not
// visible to the middleware: it reaches the handler only as a cancelled
// context (SetWSDetachClose, SetWSErrorHandler) or a failed write, so those
// show here as "ctx done" or a Send error that is not the queue's own.
type handlerExit888 struct {
	at    time.Time
	why   string
	depth int
}

// nonReadCell888 is one engine configuration of the matrix.
type nonReadCell888 struct {
	name   string
	engine celeris.EngineType
	async  bool
	// routeAsync marks /events .Async(): on HTTP/2 the stream then runs on the
	// worker pool (the cells of sse_nonreading_h2c_884_linux_test.go).
	routeAsync bool
}

func nonReadCells888(t *testing.T) []nonReadCell888 {
	t.Helper()
	var cells []nonReadCell888
	hasURing := false
	for _, kind := range sseNativeEngineKinds(t) {
		if kind == celeris.IOUring {
			hasURing = true
		}
		cells = append(cells,
			nonReadCell888{kind.String() + "/async", kind, true, false},
			nonReadCell888{kind.String() + "/sync", kind, false, false},
		)
	}
	if hasURing {
		cells = append(cells, nonReadCell888{"adaptive/async", celeris.Adaptive, true, false})
	}
	// std is the control: its writes are bounded by WriteTimeout one at a time.
	return append(cells, nonReadCell888{"std/async", celeris.Std, true, false})
}

// producer888 shapes what the handler sends: one event of burstBytes at once,
// which fills the socket buffers (a few MB on a loopback connection whose peer
// has a 4 KiB receive buffer) and leaves the rest queued in the engine, then,
// after settle, trickleBytes every trickleEvery until the client is gone. One
// event, not many, and a pause before the next: while the engine moves a burst
// of MB into the socket, it holds the connection's write lock for each partial
// send, the drain goroutine waits for it, and events sent meanwhile overflow the
// 4-slot queue: ClientPolicyClose would end the stream for that reason,
// whatever the engine did about the peer. The totals stay far
// below the 64 MiB the engine holds for a detached conn (celeris#1067): that
// cap closes the conn too, and a test that reached it would pass without the
// stall bound.
//
// With fastFor set, the burst is skipped and fastBytes every fastEvery is sent
// for fastFor first (the shape of a chat or ticker stream whose peer stopped
// reading: many small events, until the socket is full), then the trickle.
type producer888 struct {
	burstBytes   int
	settle       time.Duration
	fastBytes    int
	fastEvery    time.Duration
	fastFor      time.Duration
	trickleBytes int
	trickleEvery time.Duration
	// flood is how many trickle events are sent back to back when the settle
	// ends, before the trickle: the 4-slot queue cannot take them all, which is
	// what a drain goroutine that was not scheduled for a few milliseconds
	// (a starved runner under -race and coverage) does to the producer's pace.
	flood int

	// writeTimeout is the server's WriteTimeout (nonReadWriteTimeout888 when
	// zero). noHeaderTimer sets ReadHeaderTimeout -1, which used to take away
	// the epoll engine's 25 ms timerfd, so that the sweep depended on the
	// loop's own iterations (celeris#1194: every epoll loop has the timerfd
	// now; the cell keeps the bound for a server without a header deadline).
	writeTimeout  time.Duration
	noHeaderTimer bool

	// dropEarly makes a full queue drop the event, not close the stream, for
	// the first WriteTimeout of the handler's run. Every producer sets it: the
	// test's lower bound (the stream does not end before WriteTimeout) is for
	// the stall bound, and a close by a full queue is a different one (CI saw
	// the trickle of "steady" cut at 0.82 s, and so did a run of this test with
	// two processes on one CPU: celeris#1104). The fast phase sends 2000
	// events a second; a drain goroutine that falls 4 events behind (the loop
	// holds the connection's write lock for a partial send, or the runner is
	// starved under -race and coverage) is a full queue, and
	// ClientPolicyClose would end the stream at once, which says nothing about
	// the stall bound this test measures (CI saw cuts at 0.5 s, when the
	// socket fills). From WriteTimeout on the policy is Close, as in the other
	// producers.
	dropEarly bool
	// dropAlways makes a full queue drop the event for the whole run (the
	// control for a reading client: the stall bound is what it measures).
	// With OnSlowClient set the drain also waits for a client that reads
	// slowly once more than 4 MiB are unsent, which fills the 4-slot queue
	// as well.
	dropAlways bool
}

func (p producer888) wt() time.Duration {
	if p.writeTimeout > 0 {
		return p.writeTimeout
	}
	return nonReadWriteTimeout888
}

// burstFor888 is a burst that exceeds the send queue of a loopback connection
// whose peer has a 4 KiB receive buffer: twice the largest send buffer the
// kernel autotunes to (tcp_wmem), at least 8 MiB. It skips the test where that
// is over 24 MiB (a tuned host), since the engine's own cap is 64 MiB.
func burstFor888(tb testing.TB) int {
	tb.Helper()
	wmem := 4 << 20
	if b, err := os.ReadFile("/proc/sys/net/ipv4/tcp_wmem"); err == nil {
		if f := strings.Fields(string(b)); len(f) == 3 {
			if n, err := strconv.Atoi(f[2]); err == nil {
				wmem = n
			}
		}
	}
	n := max(2*wmem, 8<<20)
	if n > 24<<20 {
		tb.Skipf("tcp_wmem allows a send buffer of %d MiB: a burst that fills it nears the engine's 64 MiB cap", wmem>>20)
	}
	return n
}

// serve888 runs an SSE stream that produces by p until the client is gone,
// and reports when OnDisconnect ran. MaxQueueDepth 4 with ClientPolicyClose is
// the shape the finding names: the policy that was never reached.
func serve888(tb testing.TB, cell nonReadCell888, p producer888) (addr string, disconnected <-chan disconnect888, shutdown func()) {
	tb.Helper()
	done := make(chan disconnect888, 1)
	var started, early, slowClose atomic.Int64 // handler start (unix nanos), events dropped by dropEarly, first ClientPolicyClose (unix nanos)
	var slowDepth, slowDropped atomic.Int64    // queue depth and dropped count at that first ClientPolicyClose
	var exit atomic.Pointer[handlerExit888]    // the first way the handler stopped sending
	wt := p.wt()
	var burst string
	if p.fastFor == 0 {
		burst = strings.Repeat("x", p.burstBytes)
	}
	trickle := strings.Repeat("y", p.trickleBytes)
	handler := sse.New(sse.Config{
		HeartbeatInterval: -1,
		MaxQueueDepth:     4,
		OnSlowClient: func(c *sse.Client, _ sse.Event) sse.ClientPolicy {
			if p.dropAlways || (p.dropEarly && time.Since(time.Unix(0, started.Load())) < wt) {
				early.Add(1)
				return sse.ClientPolicyDrop
			}
			if slowClose.CompareAndSwap(0, time.Now().UnixNano()) {
				slowDepth.Store(int64(c.QueueDepth()))
				slowDropped.Store(int64(c.DroppedEvents()))
			}
			return sse.ClientPolicyClose
		},
		OnDisconnect: func(*celeris.Context, *sse.Client) {
			d := disconnect888{at: time.Now(), early: early.Load(), started: time.Unix(0, started.Load()), exit: exit.Load()}
			if n := slowClose.Load(); n != 0 {
				d.slowClose = time.Unix(0, n)
				d.slowDepth = int(slowDepth.Load())
				d.slowDropped = uint64(slowDropped.Load())
			}
			select {
			case done <- d:
			default:
			}
		},
		Handler: func(client *sse.Client) {
			started.Store(time.Now().UnixNano())
			ctx := client.Context()
			// stopped records how the handler's loop ended (the first time only).
			stopped := func(why string) {
				exit.CompareAndSwap(nil, &handlerExit888{at: time.Now(), why: why, depth: client.QueueDepth()})
			}
			send := func(e sse.Event) bool {
				if err := client.Send(e); err != nil {
					stopped("Send: " + err.Error())
					return false
				}
				return true
			}
			if p.fastFor > 0 {
				fast := strings.Repeat("z", p.fastBytes)
				tk := time.NewTicker(p.fastEvery)
				defer tk.Stop()
				for end := time.Now().Add(p.fastFor); time.Now().Before(end); {
					select {
					case <-ctx.Done():
						stopped("ctx done")
						return
					case <-tk.C:
						if !send(sse.Event{Event: "fast", Data: fast}) {
							return
						}
					}
				}
			} else if !send(sse.Event{Event: "burst", Data: burst}) {
				return
			}
			select {
			case <-ctx.Done():
				stopped("ctx done")
				return
			case <-time.After(p.settle):
			}
			for range p.flood {
				if !send(sse.Event{Event: "tick", Data: trickle}) {
					return
				}
			}
			tick := time.NewTicker(p.trickleEvery)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					stopped("ctx done")
					return
				case <-tick.C:
					if !send(sse.Event{Event: "tick", Data: trickle}) {
						return
					}
				}
			}
		},
	})
	cfg := celeris.Config{
		Engine:          cell.engine,
		AsyncHandlers:   cell.async,
		WriteTimeout:    p.wt(),
		ShutdownTimeout: 2 * time.Second,
	}
	if p.noHeaderTimer {
		cfg.ReadHeaderTimeout = -1
	}
	addr, shutdown = startSSEServerCfg(tb, cfg, cell.routeAsync, handler)
	return addr, done, shutdown
}

// dialSmallRcvBuf888 dials addr with a 4 KiB receive buffer set before the
// connect, so that the server's send queue to this client fills within the
// first few hundred KiB, sends the SSE request and reads exactly the response
// head, byte by byte. It returns the conn with nothing more read.
func dialSmallRcvBuf888(tb testing.TB, addr string) net.Conn {
	tb.Helper()
	d := net.Dialer{
		Timeout: 2 * time.Second,
		Control: func(_, _ string, c syscall.RawConn) error {
			var serr error
			if err := c.Control(func(fd uintptr) {
				serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, 4096)
			}); err != nil {
				return err
			}
			return serr
		},
	}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		tb.Fatalf("dial: %v", err)
	}
	tb.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	req := "GET /events HTTP/1.1\r\nHost: " + addr + "\r\nAccept: text/event-stream\r\nConnection: keep-alive\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		tb.Fatalf("write request: %v", err)
	}
	var head []byte
	one := make([]byte, 1)
	for !strings.HasSuffix(string(head), "\r\n\r\n") {
		if _, err := conn.Read(one); err != nil {
			tb.Fatalf("read head after %q: %v", head, err)
		}
		head = append(head, one[0])
	}
	if !strings.HasPrefix(string(head), "HTTP/1.1 200") {
		tb.Fatalf("response head %q, want 200", head)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn
}

// TestNonReadingClientEndsStream888 pins the finding: a client that took the
// head and reads nothing more ends its stream about WriteTimeout after the
// engine's queue for it stalled, and not before WriteTimeout. The lower bound
// is what tells this close from an early one (a cut at accept or at the first
// event); the producers here stay far below the 64 MiB cap (celeris#1067) for
// the whole run, so it is not the cap that ends the stream either.
func TestNonReadingClientEndsStream888(t *testing.T) {
	prods := []struct {
		name string
		p    producer888
	}{
		// The burst fills the socket and queues the rest in the engine; then
		// a trickle of 1 KB every 5 ms.
		{"steady", producer888{burstBytes: burstFor888(t), settle: 700 * time.Millisecond, trickleBytes: 1000, trickleEvery: 5 * time.Millisecond, dropEarly: true}},
		// The same, with 50 events sent back to back where the trickle starts: a
		// full queue before WriteTimeout (a drain goroutine that was not
		// scheduled for a few ms does that to the 5 ms trickle too: celeris#1104)
		// must not end the stream.
		{"steady-flood", producer888{burstBytes: burstFor888(t), settle: 700 * time.Millisecond, trickleBytes: 1000, trickleEvery: 5 * time.Millisecond, flood: 50, dropEarly: true}},
		// The same, then one event every 300 ms: a sweep must still reach the
		// conn when almost nothing wakes the worker.
		{"sparse", producer888{burstBytes: burstFor888(t), settle: 700 * time.Millisecond, trickleBytes: 1000, trickleEvery: 300 * time.Millisecond, dropEarly: true}},
		// No burst: 4 KB events every 0.5 ms for 1.2 s fill the socket with
		// small sends (an io_uring SEND of under 64 KiB is not one the worker
		// is told to expect to wait for), then one event every 300 ms.
		// WriteTimeout 2 s puts the close after the fast phase.
		{"small-events", producer888{fastBytes: 4 << 10, fastEvery: 500 * time.Microsecond, fastFor: 1200 * time.Millisecond, settle: 100 * time.Millisecond,
			trickleBytes: 1000, trickleEvery: 300 * time.Millisecond, writeTimeout: 2 * time.Second, dropEarly: true}},
		// The same with ReadHeaderTimeout -1, which used to take the epoll
		// timerfd away, so that nothing but the loop's own iterations reached
		// the sweep (celeris#1194).
		{"small-events-no-header-timer", producer888{fastBytes: 4 << 10, fastEvery: 500 * time.Microsecond, fastFor: 1200 * time.Millisecond, settle: 100 * time.Millisecond,
			trickleBytes: 1000, trickleEvery: 300 * time.Millisecond, writeTimeout: 2 * time.Second, noHeaderTimer: true, dropEarly: true}},
	}
	for _, cell := range nonReadCells888(t) {
		for _, pr := range prods {
			t.Run(cell.name+"/"+pr.name, func(t *testing.T) {
				addr, disconnected, shutdown := serve888(t, cell, pr.p)
				defer shutdown()
				began := time.Now()
				_ = dialSmallRcvBuf888(t, addr)
				const slack = 5 * time.Second
				wt := pr.p.wt()
				select {
				case d := <-disconnected:
					el := d.at.Sub(began)
					t.Logf("OnDisconnect %v after connect (WriteTimeout %v), %d events dropped on a full queue before WriteTimeout", el.Round(time.Millisecond), wt, d.early)
					// std ends a stream whose write is blocked as soon as the
					// queue behind it is full (ClientPolicyClose), earlier than
					// WriteTimeout: the lower bound is for the native engines.
					if cell.engine != celeris.Std && el < wt {
						why := "OnSlowClient never answered ClientPolicyClose"
						if !d.slowClose.IsZero() {
							why = fmt.Sprintf("OnSlowClient answered ClientPolicyClose %v after the handler began (a full queue)", d.slowClose.Sub(d.started).Round(time.Millisecond))
						}
						t.Errorf("OnDisconnect ran %v after connect, before WriteTimeout %v: the stream was ended by something other than the stall bound (%s)", el, wt, why)
					}
				case <-time.After(wt + slack):
					t.Fatalf("OnDisconnect never ran %v after connect (WriteTimeout %v): a client that reads nothing holds its stream for ever (celeris#888 item 38)",
						wt+slack, wt)
				}
			})
		}
	}
}

// TestSlowReadingClientKeepsStream888 is the control that the bound is not
// "the stream is older than WriteTimeout": a client that reads steadily, but
// slower than the producer writes, keeps a backlog queued for the whole run
// (the stall bound's trigger is on all that time) and its stream must live for
// several WriteTimeouts. Bytes the client takes restart the clock; a clock
// keyed on the last read of the connection (the request, which is long ago)
// would end it.
func TestSlowReadingClientKeepsStream888(t *testing.T) {
	for _, cell := range nonReadCells888(t) {
		if cell.engine == celeris.Std {
			continue // std closes a stream whose queue is full (ClientPolicyClose) at once
		}
		t.Run(cell.name, func(t *testing.T) {
			// The burst fills the socket and queues the rest in the engine;
			// then 400 KB/s into a client that takes about 100 KB/s: bytes are
			// queued for it the whole run, and the backlog (a few MB) stays far
			// below 64 MiB. dropAlways: a full 4-slot queue (about 40 ms of
			// delay in the drain goroutine at one event per 10 ms) must not end
			// the stream through OnSlowClient's ClientPolicyClose, which is not
			// the limit this control measures; on a starved runner it did.
			addr, disconnected, shutdown := serve888(t, cell, producer888{burstBytes: burstFor888(t), settle: 700 * time.Millisecond, trickleBytes: 4 << 10, trickleEvery: 10 * time.Millisecond, dropAlways: true})
			defer shutdown()
			began := time.Now()
			conn := dialSmallRcvBuf888(t, addr)
			stop := make(chan struct{})
			readDone := make(chan slowRead888, 1)
			go func() {
				var r slowRead888
				buf := make([]byte, 4096)
				tk := time.NewTicker(40 * time.Millisecond)
				defer tk.Stop()
				last := time.Now()
				for {
					select {
					case <-stop:
						r.end = time.Now()
						readDone <- r
						return
					case <-tk.C:
					}
					before := time.Now()
					_ = conn.SetReadDeadline(before.Add(time.Second))
					n, err := conn.Read(buf)
					now := time.Now()
					r.lastBlock = now.Sub(before)
					r.maxBlock = max(r.maxBlock, r.lastBlock)
					r.total += int64(n)
					if n > 0 {
						r.reads++
						r.maxGap = max(r.maxGap, now.Sub(last))
						last = now
						r.lastRead = now
					}
					if err != nil {
						r.err, r.end = err, now
						readDone <- r
						return
					}
				}
			}()
			lag := probeSchedLag888(10*time.Millisecond, stop)
			const run = 5 * nonReadWriteTimeout888
			select {
			case d := <-disconnected:
				close(stop)
				r := <-readDone
				// One line per failure, for tabulating which limit ended the
				// stream: cause is the condition that fired.
				t.Logf("%s", describeEnd888(cell.name, began, d, r, <-lag))
				t.Fatalf("the stream of a client that kept reading (%d bytes taken) was ended before %v (WriteTimeout %v)",
					r.total, run, nonReadWriteTimeout888)
			case <-time.After(run):
			}
			close(stop)
			r := <-readDone
			t.Logf("T888-OK cell=%s read_bytes=%d reads=%d reader_max_gap=%v reader_max_block=%v reader_err=%v sched_lag_max=%v", cell.name, r.total, r.reads, r.maxGap.Round(time.Millisecond), r.maxBlock.Round(time.Millisecond), r.err, (<-lag).Round(time.Millisecond))
			if r.total < 100<<10 {
				t.Fatalf("the client took only %d bytes in %v: the control did not read", r.total, run)
			}
			t.Logf("the stream lived %v with a reading client", run)
		})
	}
}

// slowRead888 is what the slow reader saw: bytes taken, the longest time
// between two reads that took bytes (a reader that was not scheduled for about
// WriteTimeout is a peer that took nothing for that long, and the stall bound
// is then right to end the stream), how long its reads blocked, and the error
// that ended it, if one did.
type slowRead888 struct {
	lastRead, end time.Time
	total         int64
	reads         int
	maxGap        time.Duration
	// maxBlock and lastBlock are the longest and the last time a Read spent
	// blocked. The server holds a backlog of MB for this client, so a Read
	// returns at once while it sends: a long block means the server stopped
	// sending (then the engine sees no byte acknowledged and blames the peer),
	// where a long maxGap with short blocks means the reader itself was not
	// scheduled (the runner).
	maxBlock, lastBlock time.Duration
	err                 error
}

// probeSchedLag888 measures how late a 10 ms ticker fires while the test runs:
// the worst case is how long this process went without being scheduled, which
// is the noise of the runner that the timing bounds of the test live in. It
// stops when stop is closed and sends the worst lateness on the channel it
// returns.
func probeSchedLag888(every time.Duration, stop <-chan struct{}) <-chan time.Duration {
	out := make(chan time.Duration, 1)
	go func() {
		var worst time.Duration
		tk := time.NewTicker(every)
		defer tk.Stop()
		prev := time.Now()
		for {
			select {
			case <-stop:
				out <- worst
				return
			case now := <-tk.C:
				worst = max(worst, now.Sub(prev)-every)
				prev = now
			}
		}
	}()
	return out
}

// describeEnd888 renders the one-line account of a stream that ended while its
// client was reading. cause names the limit that fired, as far as the
// middleware and the client can tell:
//
//	queue-full: OnSlowClient answered ClientPolicyClose (a full 4-slot queue)
//	engine-close: the handler stopped on a cancelled context or a failed write
//	  with no full queue before it. Here that is the engine's WriteTimeout
//	  (stall) sweep by elimination: the client never closes its side, the
//	  64 MiB cap is far out of reach, and the server's shutdown comes after
//	  the run. reader_max_block and since_last_read say whether the server
//	  had stopped sending (blocked reads: the engine saw nothing acknowledged
//	  for the bound) or the reader was not scheduled (long gaps, short blocks)
//	other: neither
//
// The client never closes its side before the end of the run, so a peer close
// is not a cause here.
func describeEnd888(cell string, began time.Time, d disconnect888, r slowRead888, schedLag time.Duration) string {
	cause := "other"
	switch {
	case !d.slowClose.IsZero():
		cause = "queue-full"
	case d.exit != nil:
		cause = "engine-close"
	}
	exit := "none"
	if d.exit != nil {
		exit = fmt.Sprintf("%q at %v depth %d", d.exit.why, d.exit.at.Sub(began).Round(time.Millisecond), d.exit.depth)
	}
	slow := "none"
	if !d.slowClose.IsZero() {
		slow = fmt.Sprintf("%v after connect (%v after the handler began) depth %d dropped %d", d.slowClose.Sub(began).Round(time.Millisecond), d.slowClose.Sub(d.started).Round(time.Millisecond), d.slowDepth, d.slowDropped)
	}
	rerr := "none"
	if r.err != nil {
		rerr = fmt.Sprintf("%v at %v", r.err, r.end.Sub(began).Round(time.Millisecond))
	}
	sinceRead := time.Duration(-1)
	if !r.lastRead.IsZero() {
		sinceRead = d.at.Sub(r.lastRead).Round(time.Millisecond)
	}
	return fmt.Sprintf("T888-END cell=%s cause=%s elapsed=%v onslowclient_close=[%s] handler_exit=[%s] reader_bytes=%d reader_reads=%d reader_max_gap=%v reader_max_block=%v reader_last_block=%v reader_err=[%s] since_last_read=%v sched_lag_max=%v",
		cell, cause, d.at.Sub(began).Round(time.Millisecond), slow, exit, r.total, r.reads, r.maxGap.Round(time.Millisecond), r.maxBlock.Round(time.Millisecond), r.lastBlock.Round(time.Millisecond), rerr, sinceRead, schedLag.Round(time.Millisecond))
}
