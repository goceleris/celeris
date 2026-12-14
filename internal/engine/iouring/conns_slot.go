//go:build linux

package iouring

import (
	"github.com/goceleris/celeris/internal/engine/internal/abandon"
)

// The conn table, w.conns, is the worker goroutine's: it reads and writes it
// with no lock, and everything the worker does with a slot (the dispatch of a
// CQE, the timeout sweep, the close paths) stays that way. One reader is not
// the worker: RegisterConn, on a driver's goroutine, asks whether a descriptor
// number is an HTTP connection's, and answered from the slot (celeris#959; the
// epoll engine's twin was celeris#775). So every write of a slot goes through
// setConnSlot or clearConnSlot, which take connsMu around the store alone, and
// RegisterConn reads through connSlotBusy under the same lock; a test pins
// that no other code writes a slot (TestConnSlotWritesGoThroughTheHelpers959).
// len(w.conns) is fixed when the worker is built and needs no lock.
//
// connsMu is a leaf. It is held for one store or one load: never across a
// callback (OnConnect, OnDisconnect), a syscall (but for abandonConns's
// bounded batch of descriptor duplications, at a shutdown that ran out of time),
// or another lock, and nothing
// is acquired while it is held, so it can sit under any lock the worker or a
// driver goroutine holds (RegisterConn takes it under driverMu) without a
// cycle. It is not driverMu, which the epoll engine's fix uses, because the
// io_uring worker would then wait behind every driver Write and every CQE
// lookup of a driver conn on its accept and close paths.
//
// Order at a close: the slot is cleared before the descriptor is closed (as
// finishClose has always done), so a driver that is handed the freed number
// reads an empty slot and is not refused for a connection that is gone.

// setConnSlot installs cs as the HTTP connection on descriptor number fd.
// Worker goroutine only.
func (w *Worker) setConnSlot(fd int, cs *connState) {
	w.connsMu.Lock()
	w.conns[fd] = cs
	w.connsMu.Unlock()
}

// clearConnSlot empties fd's slot. Worker goroutine only.
func (w *Worker) clearConnSlot(fd int) {
	w.connsMu.Lock()
	w.conns[fd] = nil
	w.connsMu.Unlock()
}

// ownsDescriptorNumber reports whether the conn in a slot owns the descriptor
// number the slot is at. A fixed-file conn (the development-only
// CELERIS_IOURING_FIXED_FILES=1, ACCEPT_DIRECT) does not: its slot is its index
// in the ring's file table, and the process has no descriptor of that number to
// collide with, so a driver may register a real descriptor with the same
// number (celeris#884 item 57). cs.fixedFile is set before the conn is
// installed and is not written again until it is released, after its slot has
// been cleared, so it is read here safely under connsMu or on the worker.
func ownsDescriptorNumber(cs *connState) bool {
	return cs != nil && !cs.fixedFile
}

// connSlotBusy reports whether fd is an HTTP connection's descriptor number on
// this worker: the one read of the table off the worker goroutine. A fixed-file
// conn's slot is an index, not a descriptor (ownsDescriptorNumber).
func (w *Worker) connSlotBusy(fd int) bool {
	if fd < 0 || fd >= len(w.conns) {
		return false
	}
	w.connsMu.Lock()
	busy := ownsDescriptorNumber(w.conns[fd])
	w.connsMu.Unlock()
	return busy
}

// markConnsClosing records, under connsMu, that this worker is about to close
// its connections' descriptors and leave their slots set (shutdown does, on
// purpose: the table stays reachable until the Worker is collected), so that
// abandonConns, which trusts a set slot to name an open descriptor, stops.
// Worker thread, first thing in shutdown.
func (w *Worker) markConnsClosing() {
	w.connsMu.Lock()
	w.connsClosing = true
	w.connsMu.Unlock()
}

// abandonBatchHook, when non-nil, runs in abandonConns between a batch's
// duplication and its shutdowns, with no lock held: where a worker can enter
// shutdown between two batches. Tests only (nil in production).
var abandonBatchHook func()

// abandonBatch is how many descriptors abandonConns duplicates under one hold
// of connsMu.
const abandonBatch = 256

// abandonConns shuts down every HTTP connection this worker holds
// (abandon.ShutdownDup). It duplicates, under connsMu, the descriptor of each
// connection, abandonBatch at a time, and shuts the duplicates down after the
// lock is released: connsMu is held for the dups alone, a bounded number of
// them (one syscall each), the one place it is held across syscalls, and a
// batch's duplicates are closed before the next batch is taken, so the pass
// never holds more than abandonBatch extra descriptors. A slot is cleared before
// its descriptor is closed (clearConnSlot's order), so a descriptor whose slot
// is set under connsMu is open and the worker's own for that instant, and its
// duplicate names that connection whatever the worker does next. Any other
// goroutine: the worker may be inside a handler.
//
// Lock order, which is the proof (connsMu orders a descriptor's close against
// this pass's read of its slot):
//  1. Every close path of a running worker clears the slot under connsMu
//     before it closes the descriptor, and this pass duplicates under connsMu:
//     a slot seen set under the lock names an open descriptor, and the
//     duplicate is a reference to that socket whatever happens next.
//  2. Worker.shutdown closes descriptors and keeps their slots set, so it sets
//     connsClosing under connsMu before its first close, and this pass reads
//     it under connsMu at the start of every batch, before the batch's first
//     duplicate.
//  3. So this pass's hold of the lock is either before shutdown's (every
//     descriptor it duplicates is still open) or after it (it duplicates
//     nothing, and a slot's number may be another socket's).
//
// This pass is only ever asked once per server (Server.abandonListen). A
// fixed-file connection (CELERIS_IOURING_FIXED_FILES=1, development only) has
// no descriptor of its own to reach and is skipped.
func (w *Worker) abandonConns(port int) abandon.Counts {
	var c abandon.Counts
	dups := make([]int, 0, abandonBatch)
	for next := 0; next < len(w.conns); {
		dups = dups[:0]
		w.connsMu.Lock()
		if w.connsClosing {
			// Read under the lock for every batch: a worker can enter
			// shutdown between two of them. Its descriptors are closed or
			// about to be, and a slot that is set no longer says open.
			w.connsMu.Unlock()
			break
		}
		for ; next < len(w.conns) && len(dups) < abandonBatch; next++ {
			if ownsDescriptorNumber(w.conns[next]) {
				if nfd, err := abandon.Dup(next); err == nil {
					dups = append(dups, nfd)
				}
			}
		}
		w.connsMu.Unlock()
		if abandonBatchHook != nil {
			abandonBatchHook()
		}
		for _, nfd := range dups {
			c = c.Add(abandon.ShutdownDup(nfd, 0, port))
		}
	}
	return c
}
