//go:build linux && lpcause

package epoll

// LPCAUSE diag (throwaway branch ab/lpcause-20612b71, not for merge; built
// only with -tags lpcause). Counts, per loop, the connections it accepted and
// the requests it served, and logs one line per loop to stderr when the loop
// shuts down:
//
//	LPCAUSE loop=<index> cpu=<pinned CPU, -1 if unpinned> capacity=<cpu_capacity or na> accepted=<n> requests=<n> bytes_read=<n> bytes_written=<n>
//
// requests is what celeris counts as RequestCount (reqBatch): one per recv
// that carried request bytes, which for HTTP/1 without pipelining is one per
// request, for WebSocket one per recv of frames and for HTTP/2 one per recv of
// frames (not per stream). bytes_read and bytes_written are the loop's share
// of the engine's payload byte counters. Every counter is written only by its
// own loop's thread (the accept site and the per-iteration flush), and the
// line is written by that thread on its way out, after the shutdown flush, so
// no atomics are needed. The counters live in a package-level array indexed by
// the loop's id, outside the Loop struct: the release build (lpcause_off.go)
// keeps the struct layout of 20612b71.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const lpDiag = true

const lpcMaxLoops = 1024

type lpcLoopCounts struct {
	accepted     uint64
	requests     uint64
	bytesRead    uint64
	bytesWritten uint64
	_            [96]byte // one 128-byte block per loop: no false sharing between loops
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
	c := lpcCounts[l.id]
	fmt.Fprintf(os.Stderr, "LPCAUSE loop=%d cpu=%d capacity=%s accepted=%d requests=%d bytes_read=%d bytes_written=%d\n",
		l.id, l.cpuID, lpcCapacity(l.cpuID), c.accepted, c.requests, c.bytesRead, c.bytesWritten)
}
