package celeris

// What a paced WaitDrain test records while it runs, so that a failure explains
// itself: when the writer wrote, when the client read, how much the kernel had
// queued and what the socket buffers were (celeris#887). Nothing here is
// printed unless the test failed, and nothing here changes what the test does:
// every method is safe on a nil *wdTrace and only appends to bounded slices
// under one mutex. The parts that read the kernel are in
// stream_waitdrain_linux_test.go.

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// wdTraceMax bounds each series; later samples only count in `dropped`.
const wdTraceMax = 8192

type wdWriteSample struct {
	at     time.Duration
	sent   int64
	unsent int
}

type wdReadSample struct {
	at  time.Duration
	got int64
}

// wdSockSample is one look at the connection pair, taken by the client when it
// had read `got` bytes. err names what could not be read; the other fields are
// then zero or -1.
type wdSockSample struct {
	at       time.Duration
	got      int64
	snd, rcv int    // client socket SO_SNDBUF and SO_RCVBUF, -1 when unread
	queues   string // the kernel's tx/rx queues of both ends, "" until read
	err      string

	srvPort, cliPort int // the ports of the pair, for the read of the queues
}

type wdTrace struct {
	start  time.Time
	expect int64 // size of the body, to place the socket samples; 0 samples none

	// writes is filled by the one writer goroutine without a lock, so that
	// recording does not slow the writer this test paces: the slice is made
	// whole up front, and nWrites publishes how much of it is filled.
	writes        []wdWriteSample
	nWrites       atomic.Int64
	writesDropped atomic.Int64

	mu          sync.Mutex
	reads       []wdReadSample
	socks       []wdSockSample
	dropped     int
	writerEnd   time.Duration
	writerEnded bool
	clientEnd   time.Duration
	clientEnded bool
	waits       int
	waitTotal   time.Duration
	nextMark    int // index into wdSockMarks of the next socket sample
}

// wdSockMarks are the fractions of the body (in eighths) at which the client
// looks at the sockets.
var wdSockMarks = []int64{1, 2, 4, 6, 7}

func newWdTrace(expect int64) *wdTrace {
	return &wdTrace{start: time.Now(), expect: expect, writes: make([]wdWriteSample, wdTraceMax)}
}

func (tr *wdTrace) now() time.Duration { return time.Since(tr.start) }

// written records one Write of the writer: the bytes written so far and what
// the engine reported unsent after it. Only the writer goroutine calls it. It
// takes no lock and allocates nothing.
func (tr *wdTrace) written(sent int64, unsent int) {
	if tr == nil {
		return
	}
	n := tr.nWrites.Load()
	if n >= int64(len(tr.writes)) {
		tr.writesDropped.Add(1)
		return
	}
	tr.writes[n] = wdWriteSample{tr.now(), sent, unsent}
	tr.nWrites.Store(n + 1)
}

// writerDone marks the end of the writer's loop (the first call counts).
func (tr *wdTrace) writerDone() {
	if tr == nil {
		return
	}
	at := tr.now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.writerEnded {
		tr.writerEnded, tr.writerEnd = true, at
	}
}

// waited records one WaitDrain of the writer and how long it took.
func (tr *wdTrace) waited(d time.Duration) {
	if tr == nil {
		return
	}
	tr.mu.Lock()
	tr.waits++
	tr.waitTotal += d
	tr.mu.Unlock()
}

// clientRead records the client's running total after one Read.
func (tr *wdTrace) clientRead(got int64) {
	if tr == nil {
		return
	}
	at := tr.now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.reads) >= wdTraceMax {
		tr.dropped++
		return
	}
	tr.reads = append(tr.reads, wdReadSample{at, got})
}

// clientDone marks the end of the client's read loop (the first call counts).
func (tr *wdTrace) clientDone() {
	if tr == nil {
		return
	}
	at := tr.now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.clientEnded {
		tr.clientEnded, tr.clientEnd = true, at
	}
}

// sockDue reports whether the client, having read got bytes, should take the
// next socket sample, and moves to the one after it.
func (tr *wdTrace) sockDue(got int64) bool {
	if tr == nil || tr.expect <= 0 {
		return false
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.nextMark >= len(wdSockMarks) || got < tr.expect*wdSockMarks[tr.nextMark]/8 {
		return false
	}
	for tr.nextMark < len(wdSockMarks) && got >= tr.expect*wdSockMarks[tr.nextMark]/8 {
		tr.nextMark++
	}
	return true
}

// sockSampled stores a sample and returns its index for sockQueues.
func (tr *wdTrace) sockSampled(s wdSockSample) int {
	if tr == nil {
		return -1
	}
	s.at = tr.now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.socks = append(tr.socks, s)
	return len(tr.socks) - 1
}

// sockQueues sets the kernel queues of sample i, read after the sample was
// taken (the read of /proc/net/tcp is made off the client's goroutine).
func (tr *wdTrace) sockQueues(i int, queues string) {
	if tr == nil || i < 0 {
		return
	}
	tr.mu.Lock()
	if i < len(tr.socks) {
		tr.socks[i].queues = queues
	}
	tr.mu.Unlock()
}

// report is the text printed when the test failed. extra (the kernel's
// settings, from the linux file) is appended as it is.
func (tr *wdTrace) report(name, extra string) string {
	var b strings.Builder
	tr.mu.Lock()
	defer tr.mu.Unlock()
	fmt.Fprintf(&b, "paced WaitDrain state (%s), times from the start of the request:\n", name)
	writes := tr.writes[:tr.nWrites.Load()]
	var writerFirst, writerLast time.Duration
	if n := len(writes); n > 0 {
		writerFirst, writerLast = writes[0].at, writes[n-1].at
		if tr.writerEnded {
			writerLast = tr.writerEnd
		}
	}
	if len(writes) == 0 {
		b.WriteString("  writer: wrote nothing\n")
	} else {
		var maxU int
		for _, w := range writes {
			maxU = max(maxU, w.unsent)
		}
		last := writes[len(writes)-1].sent
		first := "never"
		for i, w := range writes {
			if w.unsent > 0 {
				first = fmt.Sprintf("write %d of %d at %v, after %d KiB written", i+1, len(writes), w.at.Round(time.Millisecond), w.sent>>10)
				break
			}
		}
		fmt.Fprintf(&b, "  writer: unsent first above zero: %s\n", first)
		fmt.Fprintf(&b, "  writer: %d writes (%d KiB), first at %v, last at %v, elapsed %v (ended %v), %d WaitDrain calls (%v in them), max unsent %d KiB\n",
			len(writes), last>>10, writerFirst.Round(time.Millisecond), writerLast.Round(time.Millisecond),
			(writerLast - writerFirst).Round(time.Millisecond), tr.writerEnded, tr.waits, tr.waitTotal.Round(time.Millisecond), maxU>>10)
	}
	var total int64
	if n := len(tr.reads); n > 0 {
		total = tr.reads[n-1].got
	}
	fmt.Fprintf(&b, "  client: %d reads (%d KiB), elapsed %v (ended %v)\n", len(tr.reads), total>>10, tr.clientEnd.Round(time.Millisecond), tr.clientEnded)
	if dropped := tr.dropped + int(tr.writesDropped.Load()); dropped > 0 {
		fmt.Fprintf(&b, "  (%d samples past the bound of %d per series were not kept)\n", dropped, wdTraceMax)
	}
	if len(writes) > 0 {
		b.WriteString("  phases of the writer's elapsed time: bytes the writer had written and the client had read, KiB\n")
		for _, pct := range []int64{25, 50, 75, 100} {
			at := writerFirst + (writerLast-writerFirst)*time.Duration(pct)/100
			var sent int64
			var maxU int
			for _, w := range writes {
				if w.at > at {
					break
				}
				sent, maxU = w.sent, max(maxU, w.unsent)
			}
			var read int64
			for _, r := range tr.reads {
				if r.at > at {
					break
				}
				read = r.got
			}
			fmt.Fprintf(&b, "    %3d%% at %v: written %d, read by the client %d, difference %d, max unsent so far %d\n",
				pct, at.Round(time.Millisecond), sent>>10, read>>10, (sent-read)>>10, maxU>>10)
		}
	}
	if len(tr.socks) == 0 {
		b.WriteString("  socket samples: none taken\n")
	}
	for _, s := range tr.socks {
		if s.err != "" {
			fmt.Fprintf(&b, "  sockets at %v, client had read %d KiB: %s\n", s.at.Round(time.Millisecond), s.got>>10, s.err)
			continue
		}
		q := s.queues
		if q == "" {
			q = "(not read)"
		}
		fmt.Fprintf(&b, "  sockets at %v, client had read %d KiB: client SO_SNDBUF %d, SO_RCVBUF %d; kernel queues %s (server port %d, client port %d)\n",
			s.at.Round(time.Millisecond), s.got>>10, s.snd, s.rcv, q, s.srvPort, s.cliPort)
	}
	b.WriteString("  server-side socket options: not reachable from the test (the engine owns that fd); its kernel send queue is the server tx_queue above\n")
	b.WriteString(extra)
	return b.String()
}

// wdParseTCPQueues finds, in the text of /proc/net/tcp, the two rows of a
// connection between the server's port and the client's port, and returns
// "server tx_queue=a rx_queue=b, client tx_queue=c rx_queue=d" (bytes), or why
// it could not. Bounded by the text it is given.
func wdParseTCPQueues(text string, serverPort, clientPort int) string {
	sp := fmt.Sprintf(":%04X", serverPort)
	cp := fmt.Sprintf(":%04X", clientPort)
	var srv, cli string
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		local, remote := f[1], f[2]
		isSrv := strings.HasSuffix(local, sp) && strings.HasSuffix(remote, cp)
		isCli := strings.HasSuffix(local, cp) && strings.HasSuffix(remote, sp)
		if !isSrv && !isCli {
			continue
		}
		tx, rx, ok := strings.Cut(f[4], ":")
		if !ok {
			continue
		}
		txv, err1 := strconv.ParseUint(tx, 16, 64)
		rxv, err2 := strconv.ParseUint(rx, 16, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		switch {
		case isSrv:
			srv = fmt.Sprintf("tx_queue=%d rx_queue=%d", txv, rxv)
		case isCli:
			cli = fmt.Sprintf("tx_queue=%d rx_queue=%d", txv, rxv)
		}
	}
	if srv == "" || cli == "" {
		return fmt.Sprintf("(rows not both found: server %q, client %q)", srv, cli)
	}
	return "server " + srv + ", client " + cli
}

// The report a failed paced test prints: built here from a made-up run, so the
// text is exercised without waiting for a failure.
func TestWdTraceReportNamesPhasesSocketsAndQueues(t *testing.T) {
	tr := newWdTrace(8 << 20)
	tr.start = time.Now().Add(-10 * time.Second) // times in the report are from here; only the shape is checked
	// A nil trace is inert.
	var none *wdTrace
	none.written(1, 1)
	none.clientRead(1)
	none.writerDone()
	none.clientDone()
	none.waited(time.Second)
	none.sockSampled(wdSockSample{})
	none.sockQueues(0, "x")
	if none.sockDue(1 << 40) {
		t.Fatal("a nil trace asked for a socket sample")
	}
	for i := int64(1); i <= 8; i++ {
		tr.written(i<<20, int(i)<<17)
		tr.clientRead(i << 19)
	}
	tr.writerDone()
	tr.clientDone()
	tr.waited(3 * time.Millisecond)
	if tr.sockDue(1<<20 - 1) {
		t.Fatal("a sample was due before the first mark (an eighth of 8 MiB)")
	}
	if !tr.sockDue(1 << 20) {
		t.Fatal("the first mark was not due at an eighth of the body")
	}
	if tr.sockDue(1 << 20) {
		t.Fatal("the same mark was due twice")
	}
	if !tr.sockDue(2 << 20) {
		t.Fatal("the second mark was not due at a quarter of the body")
	}
	i := tr.sockSampled(wdSockSample{got: 2 << 20, snd: 2626560, rcv: 131072})
	if rep := tr.report("epoll", ""); !strings.Contains(rep, "kernel queues (not read)") {
		t.Fatalf("a sample whose queues are not read yet:\n%s", rep)
	}
	tr.sockQueues(i, "server tx_queue=1 rx_queue=0, client tx_queue=0 rx_queue=2")
	tr.sockSampled(wdSockSample{got: 4 << 20, err: "getsockopt: boom"})
	rep := tr.report("epoll", "  kernel: tcp_wmem 4096 16384 4194304\n")
	for _, want := range []string{
		"paced WaitDrain state (epoll)", "unsent first above zero: write 1 of 8", "writer: 8 writes (8192 KiB)", "1 WaitDrain calls", "max unsent 1024 KiB",
		"client: 8 reads (4096 KiB)", " 25% at ", " 50% at ", " 75% at ", "100% at ", "max unsent so far",
		"client SO_SNDBUF 2626560, SO_RCVBUF 131072; kernel queues server tx_queue=1 rx_queue=0, client tx_queue=0 rx_queue=2",
		"getsockopt: boom", "not reachable from the test", "kernel: tcp_wmem 4096 16384 4194304",
	} {
		if !strings.Contains(rep, want) {
			t.Fatalf("the report lacks %q:\n%s", want, rep)
		}
	}
	if empty := newWdTrace(0).report("x", ""); !strings.Contains(empty, "wrote nothing") || !strings.Contains(empty, "none taken") {
		t.Fatalf("report of a trace that saw nothing:\n%s", empty)
	}
	text := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 0100007F:C350 01 00000400:00000000 00:00000000 00000000     0        0 11 1 0 100 0 0 10 0\n" +
		"   1: 0100007F:C350 0100007F:1F90 01 00000000:00010000 00:00000000 00000000     0        0 12 1 0 100 0 0 10 0\n" +
		"   2: 0100007F:1F91 0100007F:C351 01 00000007:00000007 00:00000000 00000000     0        0 13 1 0 100 0 0 10 0\n"
	if got, want := wdParseTCPQueues(text, 0x1F90, 0xC350), "server tx_queue=1024 rx_queue=0, client tx_queue=0 rx_queue=65536"; got != want {
		t.Fatalf("queues = %q, want %q", got, want)
	}
	if got := wdParseTCPQueues(text, 0x1F90, 0x1234); !strings.HasPrefix(got, "(rows not both found") {
		t.Fatalf("queues of a pair that is not there = %q", got)
	}
}
