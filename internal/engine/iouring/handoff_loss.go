//go:build linux

package iouring

import (
	"sync/atomic"

	"github.com/goceleris/celeris/internal/recvtheft"
)

// handoffLossStats are the celeris#657 witnesses: the request loss a
// reverse (io_uring→epoll) hand-off can cause, counted where it happens.
// Exported through engine.EngineMetrics.
//
// The #383 hand-off detaches a connection with its recv still armed: the
// dup'd descriptor goes to epoll, the original is closed, and the armed
// recv is cancelled. Closing a descriptor does not end an io_uring recv
// (the op holds its own file reference), so until that cancel lands the
// recv is still reading the socket epoll now owns — and if the recv SQE
// had not reached the kernel yet, it resolves the fd NUMBER at submit
// time, which a later dup may already have reused for another connection.
// Either way a recv that completes with data has consumed a request some
// client is still waiting on. Its CQE carries the old (fd, generation), so
// staleConnCQE drops it as stale, and nothing counted it: the #624
// hand-off ledger balances exactly while requests go missing.
//
//   - staleRecvData{Closed,Transplanted,Unattributed}: a stale recv CQE
//     with res > 0 — bytes that were read from some socket and thrown
//     away. Split by what Worker.closedOps holds for the CQE's (fd,
//     generation) identity at that moment: a connection this worker
//     closed or hijacked, one it handed off (the celeris#657 loss), or
//     nothing registered. Counted once per CQE, so a multishot recv's
//     intermediate F_MORE completions count too.
//
//     Closed is not proof of a benign race. hijackConn and the close
//     paths all register through noteClosedInflight. After hijackConn
//     the socket lives on under the hijacker's net.Conn, so a recv that
//     completes with data before its cancel lands has read bytes from a
//     connection its client is still using. After a close, a recv that
//     had not been issued yet resolved the fd NUMBER when it was, and a
//     new connection could hold that number by then (celeris#715). Both
//     are closed off by the fd-lifetime rule on those paths
//     (celeris#685): hijackConn submits its cancels before handing the
//     socket over, and a close keeps the number while an op is owed.
//     What Closed still counts is a closed conn's recv reading its OWN
//     client's late bytes, which that client sees end with the close.
//
//     A stale CQE whose (fd, generation) equals the fd's current
//     occupant's (a generation collision, which needs the process-wide
//     32-bit connGenSeq to wrap while the op is in flight) is taken by
//     staleConnCQE's live branch and counted in none of the three. That
//     residual predates these counters (see the KNOWN RESIDUAL note in
//     staleConnCQE).
//
//   - handoffInFlight: a hand-off (tryTransplant or finishAsyncTransplant)
//     that detached a connection with recvArmed, a kernel op outstanding
//     (kernelInflight != 0) or a SEND_ZC notification pending — the
//     precondition of every loss above.
//
// The fd-lifetime rule that removes that loss (celeris#657 PR-2: no hand-off
// while a read can still resolve the fd) keeps its own counters here too:
//
//   - held: responses flushed with the next recv HELD, because a drain was
//     set and the conn was one the hand-off at that SEND's completion
//     accepts (HOLD). A rate.
//   - reaps / reapMisses: reported cancels of an armed recv submitted so a
//     conn could be handed off (REAP), and those whose own completion said
//     they matched nothing (the recv had completed, or was not issued yet).
//     A miss is retried, never followed by a hand-off. Rates.
//   - reapFailed: reaps whose completion was neither a hit nor a miss (for
//     example -EINVAL from a kernel that rejects the cancel flags the
//     startup probe found accepted). Not retried and never followed by a
//     hand-off. Must stay 0.
//   - reapUnsupported: reaps not placed because the startup probe did not
//     find the IORING_ASYNC_CANCEL flags a reap needs accepted
//     (probeAsyncCancelFlags; they exist from 5.19). The conn stays until
//     its recv completes on its own. A promoted async conn is never offered
//     for the hand-off on such a worker, so it is not counted. A rate, 0
//     wherever the probe finds the flags, which it does on every kernel from
//     5.19 measured.
//   - holdRescued: held conns the timeout sweep found with their response
//     sent, not handed off and no recv armed — a path that skipped the
//     release. The belt under releaseHold. Must stay 0.
//   - doubleClaim: hand-offs refused at finishAsyncTransplant because the
//     connState no longer owns its fd slot: something moved it out of the
//     table since its dispatch goroutine claimed the hand-off, and in async
//     mode that something is another hand-off of the same conn (a close
//     marks the queued claim detachClosed first, and hijack is refused).
//     Before the checks existed one identity was measured moving twice in
//     167 runs. Must stay 0.
//   - claimDeferred: a worker-side hand-off attempt (tryTransplant, or
//     rerunHandOff for a reap's retry or landing, celeris#758) finding a
//     conn whose dispatch goroutine has claimed its own hand-off
//     (transplantPending) and leaving it to that claim. Counted before the
//     site's other gates, so it is ordering, not a fault: it fires whenever
//     a completion of the conn (its own response SEND, typically) or a reap
//     retry lands between the goroutine's park and the drain of its claim. A
//     rate.
//   - exitDeferred: a worker-side hand-off attempt finding a promoted async
//     conn whose dispatch goroutine is on its way out through the close or
//     the h2c exit and leaving the conn to the entry that goroutine queues
//     (celeris#780). Two sites count it: rerunHandOff (asyncClosed, or a
//     protocol other than HTTP/1) and tryTransplant (asyncClosed only; an
//     H2C conn is refused there by a later gate that is not counted).
//     Ordering, not a fault. Unexported and read by tests only (a witness
//     that the exit window those tests build was reached), not an
//     EngineMetrics field (api/observe.txt).
//
// All are direct atomic adds: they fire on the stale-CQE, drain and hand-off
// paths only, never on the per-request path while no drain is set, and like
// the celeris#586 witnesses they are per-event invariants that a
// per-iteration batch could lose at loop exit.
//
// The same rule on the close paths (celeris#685; see the close-path section
// of fd_lifetime.go) keeps two more:
//
//   - closeFDDeferred: closes whose descriptor was left open because the
//     kernel still owed an op on it, and closed at that op's terminal CQE. A
//     rate, and on an async-handler engine with Connection: close traffic
//     close to one per request, so it is the one counter here that is
//     batched per loop iteration (Worker.closeFDDeferredBatch).
//   - closeFDForced: such descriptors the pendingRelease backstop closed
//     with an op still owed. Must stay 0.
//
// And what a SEND_ZC's send buffer is kept for (celeris#812; see
// zc_send_buffer.go), three more and two gauges:
//
//   - zcNotifHeld: holds the pendingRelease backstop started past its 5 s
//     because a SEND_ZC was still owed on the send buffer, each until the
//     notification. A rate: a connection closed on a peer that stopped
//     reading mid-send.
//   - zcHeldNow, zcHeldBytes: GAUGES, the send buffers held right now and
//     their capacity in bytes, summed over the workers: each adds at a hold
//     and takes off at its end, and a worker that shuts down takes off what
//     it still held (retractZCHolds).
//   - zcNotifForced: closed identities whose accounting was dropped with a
//     SEND_ZC still owed, i.e. a send buffer given up to the pool or the GC
//     while the kernel may still send from it. Must stay 0. The hold is
//     decided on the identity, so only a change that breaks it can move this.
//   - zcBufRetained: send buffers worker shutdown kept for the life of the
//     process, because a SEND_ZC may still read them when the ring closes.
//
// And one for the shutdown drain of the ops owed on connection descriptors:
//
//   - shutdownDrainGaveUp: worker shutdowns whose drain ended with an op still
//     owed (its bound ran out or the ring failed), so descriptors were closed
//     under it (celeris#873). Must stay 0.
//   - shutdownListenCancelGaveUp: worker shutdowns that closed their listen
//     socket with the accept armed on it not yet ended (the cancel could not
//     be queued, was refused, or its completion did not come within the
//     drain's bound), so the port stayed bound until the ring's teardown
//     (celeris#896). Must stay 0.
//   - shutdownSendDrainGaveUp: worker shutdowns whose send drain ended at its
//     bound with response bytes still unsent, so connections were closed on
//     them (celeris#806). A rate: it needs a client that does not read.
type handoffLossStats struct {
	staleRecvDataClosed       atomic.Uint64
	staleRecvDataTransplanted atomic.Uint64
	staleRecvDataUnattributed atomic.Uint64
	handoffInFlight           atomic.Uint64
	held                      atomic.Uint64
	reaps                     atomic.Uint64
	reapMisses                atomic.Uint64
	holdRescued               atomic.Uint64
	doubleClaim               atomic.Uint64
	claimDeferred             atomic.Uint64
	reapFailed                atomic.Uint64
	reapUnsupported           atomic.Uint64
	closeFDDeferred           atomic.Uint64
	closeFDForced             atomic.Uint64
	closeCancelMissedHeld     atomic.Uint64
	zcNotifHeld               atomic.Uint64
	zcNotifForced             atomic.Uint64
	zcBufRetained             atomic.Uint64
	shutdownDrainGaveUp       atomic.Uint64
	shutdownSendDrainGaveUp   atomic.Uint64
	zcHeldNow                 atomic.Int64
	zcHeldBytes               atomic.Int64

	// Appended after the rest, as a section of its own, so no field moves
	// (celeris#896).
	shutdownListenCancelGaveUp atomic.Uint64

	// exitDeferred: see the list above. Tests only.
	exitDeferred atomic.Uint64
}

func (s *handoffLossStats) noteCloseFDForced() {
	if s != nil {
		s.closeFDForced.Add(1)
	}
}

// noteCloseCancelMissedHeld counts a pendingRelease entry the backstop held
// because the cancel of an op it still owed had never been placed
// (celeris#869). Once per entry. Must stay 0: it takes a full SQ ring that a
// submit does not clear, and the kernel to leave the op running after the
// close's shutdown. Not an EngineMetrics field: the WARN is the signal.
func (s *handoffLossStats) noteCloseCancelMissedHeld() {
	if s != nil {
		s.closeCancelMissedHeld.Add(1)
	}
}

// noteShutdownDrainGaveUp counts a worker shutdown whose drain of the ops owed
// on connection descriptors (endOwedOpsAtShutdown) ended with some still owed:
// its bound ran out or the ring failed (celeris#873). Once per worker
// shutdown. Must stay 0 on a healthy kernel. Not an EngineMetrics field: the
// WARN is the signal.
func (s *handoffLossStats) noteShutdownDrainGaveUp() {
	if s != nil {
		s.shutdownDrainGaveUp.Add(1)
	}
}

// noteShutdownListenCancelGaveUp counts a worker shutdown that closed its
// listen socket with the accept armed on it not yet ended (celeris#896). Once
// per worker shutdown. Must stay 0 on a healthy kernel. Not an EngineMetrics
// field: the WARN is the signal.
func (s *handoffLossStats) noteShutdownListenCancelGaveUp() {
	if s != nil {
		s.shutdownListenCancelGaveUp.Add(1)
	}
}

// noteShutdownSendDrainGaveUp counts a worker shutdown whose send drain ended
// at its bound with response bytes still queued or in flight, which the close
// that follows cuts (celeris#806). Once per worker shutdown; a rate with a
// client that does not read. Not an EngineMetrics field: the WARN is the
// signal.
func (s *handoffLossStats) noteShutdownSendDrainGaveUp() {
	if s != nil {
		s.shutdownSendDrainGaveUp.Add(1)
	}
}

func (s *handoffLossStats) noteCloseZCNotifHeld() {
	if s != nil {
		s.zcNotifHeld.Add(1)
	}
}

func (s *handoffLossStats) noteCloseZCNotifForced() {
	if s != nil {
		s.zcNotifForced.Add(1)
	}
}

func (s *handoffLossStats) noteShutdownZCBufRetained(n uint64) {
	if s != nil {
		s.zcBufRetained.Add(n)
	}
}

// addZCHeld moves the held-now gauges by n buffers of bytes in all.
func (s *handoffLossStats) addZCHeld(n, bytes int64) {
	if s != nil && (n != 0 || bytes != 0) {
		s.zcHeldNow.Add(n)
		s.zcHeldBytes.Add(bytes)
	}
}

// The fd-lifetime counters are nil-safe: a hand-built test Worker has none.

func (s *handoffLossStats) noteHeld() {
	if s != nil {
		s.held.Add(1)
	}
}

func (s *handoffLossStats) noteReap() {
	if s != nil {
		s.reaps.Add(1)
	}
}

func (s *handoffLossStats) noteReapMiss() {
	if s != nil {
		s.reapMisses.Add(1)
	}
}

func (s *handoffLossStats) noteHoldRescued() {
	if s != nil {
		s.holdRescued.Add(1)
	}
}

func (s *handoffLossStats) noteDoubleClaim() {
	if s != nil {
		s.doubleClaim.Add(1)
	}
}

func (s *handoffLossStats) noteClaimDeferred() {
	if s != nil {
		s.claimDeferred.Add(1)
	}
}

// noteExitDeferred counts a worker-side hand-off attempt that found a promoted
// async conn on its dispatch goroutine's close or h2c exit and left it to the
// entry that goroutine queues (celeris#780). Not an EngineMetrics field; the
// tests of the exit window read it so they stay non-vacuous if their fixture
// stops reaching the branch (celeris#884 item 30).
func (s *handoffLossStats) noteExitDeferred() {
	if s != nil {
		s.exitDeferred.Add(1)
	}
}

func (s *handoffLossStats) noteReapFailed() {
	if s != nil {
		s.reapFailed.Add(1)
	}
}

func (s *handoffLossStats) noteReapUnsupported() {
	if s != nil {
		s.reapUnsupported.Add(1)
	}
}

// noteStaleRecvData counts one stale recv CQE that carried data, under the
// class of its (fd, generation) identity. Must run BEFORE
// retireStaleTerminalOp, which deletes the closedOps entry once the kernel
// owes it nothing — after that, every identity would read as unattributed.
// Worker thread only (closedOps is worker-owned).
func (w *Worker) noteStaleRecvData(ud uint64) {
	s := w.handoffLoss
	if s == nil {
		return
	}
	e := w.closedOps[connOpKey(ud)]
	switch {
	case e == nil:
		s.staleRecvDataUnattributed.Add(1)
	case e.handoff:
		s.staleRecvDataTransplanted.Add(1)
	default:
		s.staleRecvDataClosed.Add(1)
	}
}

// noteStaleRecvExemplar hands an armed recvtheft trial what a stale recv
// with data read: its identity, its result and the first bytes of the closed
// conn's cs.buf, where every single-shot recv except the direct-body one
// lands (celeris#715). Validation builds only (the caller is guarded by
// recvtheft.Enabled). Must run before retireStaleTerminalOp retires the
// closedOps entry. Worker thread only.
func (w *Worker) noteStaleRecvExemplar(c *completionEntry, fd int, ud uint64) {
	var head []byte
	if e := w.closedOps[connOpKey(ud)]; e != nil && w.bufRing == nil {
		// The first conn still registered: a SEND_ZC hold may have released
		// one and left its slot nil (releaseHeldConnState).
		for _, cs := range e.conns {
			if cs != nil {
				buf := cs.buf
				n := min(int(c.Res), len(buf), 64)
				head = buf[:n]
				break
			}
		}
	}
	recvtheft.NoteStaleRecvData(w.id, fd, decodeGen(ud), c.Res, head)
}

// noteHandoffInFlight counts a hand-off that detached cs while the kernel
// still held, or was about to be handed, an op on its descriptor. Called at
// both hand-off sites after the hand-off is committed and before the close
// path's cancels are queued. Worker thread only.
//
// When the accounting is consistent, kernelInflight != 0 alone would do.
// Every arm that sets recvArmed (prepareRecv, flushSendLink's linked recv)
// also counts the recv in kernelInflight. A SEND_ZC keeps its count until
// its notification CQE, and that CQE is also what clears zcNotifPending.
// The other two terms stay because that accounting has one known way to
// go wrong. A generation-collision misroute (the KNOWN RESIDUAL in
// staleConnCQE) can take kernelInflight to 0 while a recv is still armed
// or a notification is still pending. The three terms are also the
// condition the celeris#657 fix refuses a hand-off on, so this counts
// exactly the hand-offs that fix removes. The unit tests check each term
// on its own.
func (w *Worker) noteHandoffInFlight(cs *connState) {
	if w.handoffLoss == nil {
		return
	}
	if cs.recvArmed || cs.kernelInflight != 0 || cs.zcNotifPending {
		w.handoffLoss.handoffInFlight.Add(1)
	}
}

// noteHandedOffInflight is noteClosedInflight for a connection detached
// for a hand-off rather than closed: it registers the same closedOps entry
// (so the kernel accounting and the release gate are unchanged) and marks
// it as a hand-off, so a stale data CQE for this identity is attributed to
// the hand-off and not to a close. Under an (fd, generation) collision the
// entry is shared, and one hand-off among the colliding conns marks it.
func (w *Worker) noteHandedOffInflight(cs *connState) {
	w.noteClosedInflight(cs)
	if cs.kernelInflight <= 0 {
		return // noteClosedInflight registered nothing
	}
	if e := w.closedOps[encodeConnOpKey(cs.fd, cs.generation)]; e != nil {
		e.handoff = true
	}
}
