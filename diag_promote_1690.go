package celeris

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// DIAGNOSTIC (never merged): promotion log for the #1690 mechanism read (ROWS56 diagnostic lane, 12 Dec 2026). Not a cost build, never judged.
//
// This file only LOGS. Every function here is called after the learner has made its decision (the key is already promoted or released) and none of them
// writes anything the learner reads: the only state is diagPromoKeys, which nothing else looks at. Each call is on a rare path: a promotion (at most one
// per adaptivePromoteTTL per key, plus the few in-flight re-promotions of a burst), a release (one CompareAndDelete winner per key per promotion), or a
// re-opener tick that cleared a non-empty settled set. No call is on the per-request path of a settled or learning key.
//
// Sink: the standard library log package, the same as the adapter's own lines, so the line lands in the server's stderr (server.log).

// diagPromoKey is the per-key running state of the promotion log.
type diagPromoKey struct {
	count    atomic.Int64 // promotions of this key so far
	lastNano atomic.Int64 // wall time (unix ns) of the previous promotion of this key, 0 before the first
}

// diagPromoKeys maps a key (unmatchedAdaptiveKey or a route's fullPath) to its *diagPromoKey.
var diagPromoKeys sync.Map

// diagKind names the key's kind: "unmatched" for the one key every unmatched request shares, "route" for an adaptive route's fullPath.
func diagKind(key string) string {
	if key == unmatchedAdaptiveKey {
		return "unmatched"
	}
	return "route"
}

// diagCountPromotion bumps the key's running count and returns the wall time of this promotion, the count, and the time since the previous promotion
// of the key (-1 for the first). It only reads and writes diagPromoKeys.
func diagCountPromotion(key string) (now time.Time, n, sincePrev int64) {
	now = time.Now()
	v, _ := diagPromoKeys.LoadOrStore(key, new(diagPromoKey))
	k := v.(*diagPromoKey)
	n = k.count.Add(1)
	sincePrev = -1 // -1: first promotion of this key
	if prev := k.lastNano.Swap(now.UnixNano()); prev != 0 {
		sincePrev = now.UnixNano() - prev
	}
	return now, n, sincePrev
}

// diagLogPromotion logs one promotion of a route key. trigger is "immediate" (one run over adaptiveBlockingThreshold) or "streak" (the run that completed
// adaptivePromoteStreak consecutive runs over adaptivePromoteThreshold); runNs is that run's measured length (the learner's own dur) and thresholdNs the
// threshold it was compared with. rule= repeats trigger= (the #1690 A2 read looks at rule=). DIAGNOSTIC (never merged).
//
//go:noinline
func diagLogPromotion(key, trigger string, runNs, thresholdNs int64) {
	now, n, sincePrev := diagCountPromotion(key)
	log.Printf("DIAGNOSTIC celeris#1690 promote t=%s kind=%s key=%q trigger=%s rule=%s run_ns=%d threshold_ns=%d streak=%d count=%d since_prev_promote_ns=%d",
		now.UTC().Format(time.RFC3339Nano), diagKind(key), key, trigger, trigger, runNs, thresholdNs, adaptivePromoteStreak, n, sincePrev)
}

// diagLogUnmatched logs one promotion of the unmatched key by rule: "immediate" (one run over unmatchedImmediateThreshold), "streak" (the run that
// completed adaptivePromoteStreak consecutive runs over adaptivePromoteThreshold) or "budget" (the per-loop slow-time sum of unmatchedBudget reached
// unmatchedBudget). The line has every field of diagLogPromotion's (trigger= is the rule too, so rows56-diag-read.py reads it) plus the run's worker id
// (worker_id=, workerid_set=), and for rule=budget the slot used (0..unmatchedBudgetSlots; unmatchedBudgetSlots = the slot of a run with no worker id,
// printed "slot=64 noid"; HTTP/2 streams carry no worker id, so every h2 run is slot 64), loop_sum_ns (the sum that reached the budget), window_ns and
// window_age_ns (now minus the window's start), and also=streak when the same run also completed the streak. No lock is held here or in the slot code
// (unmatchedBudgetSlot is atomics only). DIAGNOSTIC (never merged).
//
//go:noinline
func diagLogUnmatched(rule string, runNs, thresholdNs int64, workerID int32, workerIDSet bool, slot int, loopSumNs, windowAgeNs int64, alsoStreak bool) {
	now, n, sincePrev := diagCountPromotion(unmatchedAdaptiveKey)
	extra := ""
	if rule == "budget" {
		slotText := fmt.Sprintf("slot=%d", slot)
		if slot == unmatchedBudgetSlots {
			slotText += " noid"
		}
		extra = fmt.Sprintf(" %s loop_sum_ns=%d window_ns=%d window_age_ns=%d budget_ns=%d", slotText, loopSumNs, int64(unmatchedBudgetWindow), windowAgeNs, int64(unmatchedBudget))
		if alsoStreak {
			extra += " also=streak"
		}
	}
	log.Printf("DIAGNOSTIC celeris#1690 promote t=%s kind=unmatched key=%q trigger=%s rule=%s run_ns=%d threshold_ns=%d streak=%d count=%d since_prev_promote_ns=%d worker_id=%d workerid_set=%t%s",
		now.UTC().Format(time.RFC3339Nano), unmatchedAdaptiveKey, rule, rule, runNs, thresholdNs, adaptivePromoteStreak, n, sincePrev, workerID, workerIDSet, extra)
}

// diagLogRelease logs the end of a promotion: the promoted stamp of key had outlived adaptivePromoteTTL and this caller removed it, so the next request of
// the key runs inline and is timed again. stamp is the promotion's own nowNano stamp (already in hand in isPromoted). DIAGNOSTIC (never merged).
//
//go:noinline
func diagLogRelease(key string, stamp int64) {
	now := time.Now()
	var n int64
	if v, ok := diagPromoKeys.Load(key); ok {
		n = v.(*diagPromoKey).count.Load()
	}
	log.Printf("DIAGNOSTIC celeris#1690 release t=%s kind=%s key=%q held_ns=%d ttl_ns=%d count=%d",
		now.UTC().Format(time.RFC3339Nano), diagKind(key), key, now.UnixNano()-stamp, int64(adaptivePromoteTTL), n)
}

// diagLogReopen logs one tick of the settle re-opener that cleared a non-empty settled set: settled is how many keys it held. The unmatched key never
// settles (recordInlineRun returns before the settle for it), so a tick never lists it; the line proves the re-opener ran. DIAGNOSTIC (never merged).
//
//go:noinline
func diagLogReopen(settled int, unmatchedSettled bool) {
	log.Printf("DIAGNOSTIC celeris#1690 reopen t=%s kind=route settled_keys=%d unmatched_settled=%t",
		time.Now().UTC().Format(time.RFC3339Nano), settled, unmatchedSettled)
}
