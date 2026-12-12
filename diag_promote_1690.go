package celeris

import (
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

// diagLogPromotion logs one promotion of key. trigger is "immediate" (one run over adaptiveBlockingThreshold) or "streak" (the run that completed
// adaptivePromoteStreak consecutive runs over adaptivePromoteThreshold); runNs is that run's measured length (the learner's own dur) and thresholdNs the
// threshold it was compared with. DIAGNOSTIC (never merged).
//
//go:noinline
func diagLogPromotion(key, trigger string, runNs, thresholdNs int64) {
	now := time.Now()
	v, _ := diagPromoKeys.LoadOrStore(key, new(diagPromoKey))
	k := v.(*diagPromoKey)
	n := k.count.Add(1)
	sincePrev := int64(-1) // -1: first promotion of this key
	if prev := k.lastNano.Swap(now.UnixNano()); prev != 0 {
		sincePrev = now.UnixNano() - prev
	}
	log.Printf("DIAGNOSTIC celeris#1690 promote t=%s kind=%s key=%q trigger=%s run_ns=%d threshold_ns=%d streak=%d count=%d since_prev_promote_ns=%d",
		now.UTC().Format(time.RFC3339Nano), diagKind(key), key, trigger, runNs, thresholdNs, adaptivePromoteStreak, n, sincePrev)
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
