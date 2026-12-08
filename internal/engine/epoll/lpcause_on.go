//go:build linux && lpcause

package epoll

// LPCAUSE diag (throwaway branches ab/job2diag-*, not for merge; built only
// with -tags lpcause). Per loop, it counts the connections the loop accepted
// and the requests it served (the LPCAUSE lane's counters, unchanged), and,
// for the JOB 2 worst-request question, where a request can sit on the server:
//
//   - batch: the longest time the loop spent between an epoll_wait that
//     returned events and its next epoll_wait (the loop was busy and read
//     nothing new meanwhile), with that batch's event count and the loop's
//     open connections at that moment;
//   - ob: the longest time an HTTP/2 connection of this loop kept response
//     DATA buffered for the client's WINDOW_UPDATE (flow control: the client
//     holds it), with the connection's open streams and its outbound bytes
//     held at that moment;
//   - wb: the longest time an HTTP/2 connection of this loop kept bytes in its
//     write buffer that the kernel had not taken (socket back-pressure: the
//     client is not reading), with the same two figures;
//   - held_max: the most response bytes one HTTP/2 connection of this loop
//     held (stream.OutboundBudget is 4 MiB: at or over it, new streams of that
//     connection run on the shared HTTP/2 goroutine pool, not inline);
//   - pool_seen: how many samples found a connection of this loop with a
//     handler running on that pool;
//   - rq: the longest time an HTTP/2 connection of this loop had request bytes
//     in its socket that the loop had not read yet (SIOCINQ above 0 at every
//     sample: the loop is not keeping up with that connection), with the
//     unread bytes at that moment; inq_max and outq_max are the most bytes
//     seen unread in a socket of this loop and unsent or unacknowledged in
//     its send queue (SIOCOUTQ: what the client has not taken yet).
//
// The HTTP/2 figures are sampled at most once per millisecond per loop, after
// the loop's H2 write-queue drain, so an age is known to about a millisecond
// (plus the loop's own batch time, reported beside it). One line per loop to
// stderr when the loop shuts down:
//
//	LPCAUSE loop=<i> cpu=<c> capacity=<cap|na> accepted=<n> requests=<n> bytes_read=<n> bytes_written=<n> batch_max_us=<n> batch_max_events=<n> batch_max_conns=<n> batches=<n> ob_max_us=<n> ob_max_streams=<n> ob_max_held=<n> wb_max_us=<n> wb_max_streams=<n> wb_max_held=<n> held_max=<n> pool_seen=<n> h2_samples=<n> h2_conns_max=<n> rq_max_us=<n> rq_max_inq=<n> inq_max=<n> outq_max=<n>
//
// Every counter is written only by its own loop's thread; the line is written
// by that thread on its way out. The counters live in a package-level array
// indexed by the loop's id, outside the Loop struct: the release build
// (lpcause_off.go) keeps the struct layout of its base.

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/mono"
)

const lpDiag = true

const lpcMaxLoops = 1024

// lpcH2Since is the first sample at which a connection was seen waiting, 0
// when it was not waiting at the last sample.
type lpcH2Since struct {
	ob int64
	wb int64
	rq int64
}

type lpcLoopCounts struct {
	accepted     uint64
	requests     uint64
	bytesRead    uint64
	bytesWritten uint64

	batchStart     int64 // mono ns of the last epoll_wait return with events; 0 when none is open
	batchEvents    int
	batchMaxNs     int64
	batchMaxEvents int
	batchMaxConns  int
	batches        uint64

	lastSample   int64
	h2Samples    uint64
	h2ConnsMax   int
	obMaxNs      int64
	obMaxStreams int
	obMaxHeld    int64
	wbMaxNs      int64
	wbMaxStreams int
	wbMaxHeld    int64
	heldMax      int64
	poolSeen     uint64
	rqMaxNs      int64
	rqMaxInq     int
	inqMax       int
	outqMax      int
	since        map[*connState]*lpcH2Since

	_ [64]byte // no false sharing between loops
}

var lpcCounts [lpcMaxLoops]lpcLoopCounts

func lpcAccept(l *Loop) {
	if l.id >= 0 && l.id < lpcMaxLoops {
		lpcCounts[l.id].accepted++
	}
}

// lpcFlush adds the loop's per-iteration batches, called just before they are
// moved into the engine-wide counters and zeroed.
func lpcFlush(l *Loop, reqs, bytesRead, bytesWritten uint64) {
	if l.id >= 0 && l.id < lpcMaxLoops {
		c := &lpcCounts[l.id]
		c.requests += reqs
		c.bytesRead += bytesRead
		c.bytesWritten += bytesWritten
	}
}

// lpcAfterWait opens a batch when epoll_wait returned events.
func lpcAfterWait(l *Loop, n int) {
	if l.id < 0 || l.id >= lpcMaxLoops || n <= 0 {
		return
	}
	c := &lpcCounts[l.id]
	c.batchStart = mono.Now()
	c.batchEvents = n
}

// lpcBeforeWait closes the open batch, if any, just before the next epoll_wait.
func lpcBeforeWait(l *Loop) {
	if l.id < 0 || l.id >= lpcMaxLoops {
		return
	}
	c := &lpcCounts[l.id]
	if c.batchStart == 0 {
		return
	}
	d := mono.Now() - c.batchStart
	c.batchStart = 0
	c.batches++
	if d > c.batchMaxNs {
		c.batchMaxNs = d
		c.batchMaxEvents = c.batchEvents
		c.batchMaxConns = l.connCount
	}
}

// lpcH2Sample looks at every HTTP/2 connection of the loop, at most once per
// millisecond. Loop thread, after drainH2Writes.
func lpcH2Sample(l *Loop) {
	if l.id < 0 || l.id >= lpcMaxLoops {
		return
	}
	c := &lpcCounts[l.id]
	now := mono.Now()
	if now-c.lastSample < 1_000_000 {
		return
	}
	c.lastSample = now
	c.h2Samples++
	if len(l.h2Conns) > c.h2ConnsMax {
		c.h2ConnsMax = len(l.h2Conns)
	}
	if c.since == nil {
		c.since = make(map[*connState]*lpcH2Since)
	}
	for _, fd := range l.h2Conns {
		if fd < 0 || fd >= len(l.conns) {
			continue
		}
		cs := l.conns[fd]
		if cs == nil || cs.h2State == nil {
			continue
		}
		held, poolRunning, streams, ob := conn.LPCDiagH2(cs.h2State)
		wb := cs.writePos < len(cs.writeBuf)
		inq, _ := unix.IoctlGetInt(cs.fd, unix.SIOCINQ)
		outq, _ := unix.IoctlGetInt(cs.fd, unix.SIOCOUTQ)
		if inq > c.inqMax {
			c.inqMax = inq
		}
		if outq > c.outqMax {
			c.outqMax = outq
		}
		if held > c.heldMax {
			c.heldMax = held
		}
		if poolRunning {
			c.poolSeen++
		}
		s := c.since[cs]
		if s == nil {
			s = &lpcH2Since{}
			c.since[cs] = s
		}
		if ob {
			if s.ob == 0 {
				s.ob = now
			} else if d := now - s.ob; d > c.obMaxNs {
				c.obMaxNs, c.obMaxStreams, c.obMaxHeld = d, streams, held
			}
		} else {
			s.ob = 0
		}
		if inq > 0 {
			if s.rq == 0 {
				s.rq = now
			} else if d := now - s.rq; d > c.rqMaxNs {
				c.rqMaxNs, c.rqMaxInq = d, inq
			}
		} else {
			s.rq = 0
		}
		if wb {
			if s.wb == 0 {
				s.wb = now
			} else if d := now - s.wb; d > c.wbMaxNs {
				c.wbMaxNs, c.wbMaxStreams, c.wbMaxHeld = d, streams, held
			}
		} else {
			s.wb = 0
		}
	}
}

func lpcCapacity(cpu int) string {
	if cpu < 0 {
		return "na"
	}
	b, err := os.ReadFile("/sys/devices/system/cpu/cpu" + strconv.Itoa(cpu) + "/cpu_capacity")
	if err != nil {
		return "na"
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "na"
	}
	return s
}

func lpcReport(l *Loop) {
	if l.id < 0 || l.id >= lpcMaxLoops {
		fmt.Fprintf(os.Stderr, "LPCAUSE loop=%d out-of-range\n", l.id)
		return
	}
	c := &lpcCounts[l.id]
	fmt.Fprintf(os.Stderr, "LPCAUSE loop=%d cpu=%d capacity=%s accepted=%d requests=%d bytes_read=%d bytes_written=%d"+
		" batch_max_us=%d batch_max_events=%d batch_max_conns=%d batches=%d"+
		" ob_max_us=%d ob_max_streams=%d ob_max_held=%d wb_max_us=%d wb_max_streams=%d wb_max_held=%d"+
		" held_max=%d pool_seen=%d h2_samples=%d h2_conns_max=%d rq_max_us=%d rq_max_inq=%d inq_max=%d outq_max=%d\n",
		l.id, l.cpuID, lpcCapacity(l.cpuID), c.accepted, c.requests, c.bytesRead, c.bytesWritten,
		c.batchMaxNs/1000, c.batchMaxEvents, c.batchMaxConns, c.batches,
		c.obMaxNs/1000, c.obMaxStreams, c.obMaxHeld, c.wbMaxNs/1000, c.wbMaxStreams, c.wbMaxHeld,
		c.heldMax, c.poolSeen, c.h2Samples, c.h2ConnsMax, c.rqMaxNs/1000, c.rqMaxInq, c.inqMax, c.outqMax)
}
