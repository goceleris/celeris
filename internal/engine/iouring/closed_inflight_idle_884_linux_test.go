//go:build linux

package iouring

import (
	"fmt"
	"testing"
)

// closeRegister884 is the registration the two close paths make
// (finishClose, finishCloseDetached): the inlined idle body for a conn that
// closedInflightIdle accepts, noteClosedInflight otherwise. Kept in step with
// worker.go by hand: a helper holding the selection for both close paths and
// this test would not be inlined (inline cost 166 against the budget of 80,
// measured), so every close would pay a call that the fix removes, and the
// four lines stay in the close paths. The test below checks the selection
// against the formula the close paths used before celeris#884 box 2.
func closeRegister884(w *Worker, cs *connState) {
	if closedInflightIdle(cs) {
		w.noteClosedInflightIdle(cs)
	} else {
		w.noteClosedInflight(cs)
	}
}

// TestClosedInflightIdleRegistersAsTheFullBody884: for every combination of
// the fields the registration reads (sendIsZC, sending, zcNotifPending, the
// held send completions, kernelInflight), the close paths' registration and
// noteClosedInflight must leave the closedOps entry the formula of main left:
// inflight plus kernelInflight, fdOps plus int16(fdOps(cs)), zcOwed plus one
// when zcSendOwed(cs), and cs appended. Combinations the worker never forms
// (zcNotifPending without sendIsZC, a held F_MORE without sendIsZC) are kept:
// closedInflightIdle promises the equality for every conn it accepts, not
// only for reachable ones, so a predicate that drops a term fails here
// without a kernel.
func TestClosedInflightIdleRegistersAsTheFullBody884(t *testing.T) {
	const fd, gen = 9, 77
	key := encodeConnOpKey(fd, gen)
	helds := map[string][]completionEntry{
		"none":   nil,
		"plain":  {{UserData: encodeUserDataGen(udSend, fd, gen), Res: 10}},
		"f_more": {{UserData: encodeUserDataGen(udSend, fd, gen), Res: 10, Flags: cqeFMore}},
		"notif":  {{UserData: encodeUserDataGen(udSend, fd, gen), Flags: cqeFNotif}},
		"both": {
			{UserData: encodeUserDataGen(udSend, fd, gen), Res: 10, Flags: cqeFMore},
			{UserData: encodeUserDataGen(udSend, fd, gen), Flags: cqeFNotif},
		},
	}
	mk := func(zc, sending, notif bool, held []completionEntry, k int32) *connState {
		return &connState{fd: fd, generation: gen, sendIsZC: zc, sending: sending,
			zcNotifPending: notif, heldSends: held, kernelInflight: k}
	}
	idleSeen, fullSeen := 0, 0
	for _, zc := range []bool{false, true} {
		for _, sending := range []bool{false, true} {
			for _, notif := range []bool{false, true} {
				for hname, held := range helds {
					for k := int32(0); k <= 2; k++ {
						name := fmt.Sprintf("zc=%t/sending=%t/notif=%t/held=%s/k=%d", zc, sending, notif, hname, k)
						// The reference: main's noteClosedInflight, as a formula.
						ref := mk(zc, sending, notif, held, k)
						var want closedOpsEntry
						wantPresent := k > 0
						if wantPresent {
							want.inflight = k
							want.fdOps = int16(fdOps(ref))
							if zcSendOwed(ref) {
								want.zcOwed = 1
							}
						}
						for _, arm := range []struct {
							name string
							reg  func(*Worker, *connState)
						}{
							{"close-path", closeRegister884},
							{"noteClosedInflight", (*Worker).noteClosedInflight},
						} {
							w := &Worker{}
							cs := mk(zc, sending, notif, held, k)
							if arm.name == "close-path" {
								if closedInflightIdle(cs) {
									idleSeen++
								} else {
									fullSeen++
								}
							}
							arm.reg(w, cs)
							e, present := w.closedOps[key]
							if present != wantPresent {
								t.Fatalf("%s %s: entry present=%v, want %v", name, arm.name, present, wantPresent)
							}
							if !present {
								continue
							}
							if e.inflight != want.inflight || e.fdOps != want.fdOps || e.zcOwed != want.zcOwed ||
								e.handoff || len(e.conns) != 1 || e.conns[0] != cs {
								t.Errorf("%s %s: entry inflight=%d fdOps=%d zcOwed=%d handoff=%v conns=%d, "+
									"want inflight=%d fdOps=%d zcOwed=%d handoff=false conns=1 (cs)",
									name, arm.name, e.inflight, e.fdOps, e.zcOwed, e.handoff, len(e.conns),
									want.inflight, want.fdOps, want.zcOwed)
							}
						}
					}
				}
			}
		}
	}
	if idleSeen == 0 || fullSeen == 0 {
		t.Fatalf("the table took the idle body %d times and the full one %d times: both must be taken", idleSeen, fullSeen)
	}
}
