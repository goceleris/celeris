package sse

// Tests for the bound on tail overflows during a catch-up: a subscriber whose
// tail overflows catchUpTailOverflows times in a row, with no going live
// between, goes to the slow-subscriber policy. Each test forces the overflows
// with the store-read hooks of broker_replay_tail_test.go, so none needs a
// sleep to be right.
//
// The rig, with SubscriberBuffer 2, a store of 1..5 and Last-Event-ID 3: read 1
// is Subscribe's (2 events recorded behind it, so the catch-up goes live with a
// tail); each even read is a fence read, where a burst of 5 overflows the queue
// of 2; each odd read after the first is a catch-up from the fence, with 2 more
// events behind it, so that it has a tail. The ids are then fixed: the tails
// end at 7, 14, 21, 28, and the fourth burst is 29..33.

import (
	"context"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

const tailBuf = 2

// tailStore is a store with hooked reads, in-tree.
type tailStore struct {
	name string
	h    *hookPager
}

func tailStores(t *testing.T) []tailStore {
	return []tailStore{
		{"ring", newHookPager(NewRingBuffer(100))},
		{"kv", newHookPager(newKVStoreT(t, 1000))},
	}
}

func publishN(b *Broker, n int) {
	for range n {
		b.Publish(Event{Data: "x"})
	}
}

// armTails sets the hooks for the next subscriber: overflows tails overflow, and with
// finalTail one more tail follows that does not (the subscriber goes live from
// it). Reads are counted from the call.
func armTails(h *hookPager, b *Broker, overflows int, finalTail bool) {
	base := h.reads.Load()
	h.hook = func(n int64) {
		if k := n - base; k%2 == 0 && int(k/2) <= overflows {
			publishN(b, tailBuf+3) // the fence read: 5 into a queue of 2
		}
	}
	h.after = func(n int64, _ context.Context, _ string, _ error) {
		k := n - base
		limit := overflows
		if finalTail {
			limit++
		}
		if k%2 == 1 && int((k+1)/2) <= limit {
			publishN(b, 2) // behind the read: the catch-up goes live with a tail
		}
	}
}

func waitDone(t *testing.T, j *joiner, what string) {
	t.Helper()
	select {
	case <-j.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: the handler of the client did not return in 5 s: its connection did not end", what)
	}
}

// T1 (H1, H2, H3, H4): a publisher that outpaces the tail four times in a row
// closes the subscriber, with the default Close and with a callback that answers
// Close. The client's context is cancelled and its handler returns; the store is
// read no more; the wire holds each event once and in order up to the close; no
// goroutine is left behind.
func TestBrokerCatchUpBoundClosesAfterFourTailOverflows(t *testing.T) {
	for _, pol := range []string{"default", "callback-close"} {
		for _, st := range tailStores(t) {
			t.Run(pol+"/"+st.name, func(t *testing.T) {
				var policyRuns atomic.Int64
				cfg := BrokerConfig{ReplayStore: st.h, SubscriberBuffer: tailBuf}
				if pol == "callback-close" {
					cfg.OnSlowSubscriber = func(*Client, *PreparedEvent) BrokerPolicy {
						policyRuns.Add(1)
						return BrokerPolicyClose
					}
				}
				b := NewBroker(cfg)
				publishN(b, 5)
				before := runtime.NumGoroutine()
				armTails(st.h, b, catchUpTailOverflows, false)
				j := join(t, b, "3")
				waitDone(t, j, pol+"/"+st.name)
				g := rvIDs(j.wire())
				reads := st.h.reads.Load()
				t.Logf("%s/%s: reads %d wire %v closed %d dropped %d policy runs %d subs %d", pol, st.name, reads, g, b.ClosedSubscribers(), b.DroppedEvents(), policyRuns.Load(), b.SubscriberCount())
				if b.ClosedSubscribers() != 1 || b.SubscriberCount() != 0 || b.DroppedEvents() != 0 || b.RemovedSubscribers() != 0 || b.ReplayErrors() != 0 {
					t.Fatalf("closed %d, subs %d, dropped %d, removed %d, replayErrors %d: want 1, 0, 0, 0, 0", b.ClosedSubscribers(), b.SubscriberCount(), b.DroppedEvents(), b.RemovedSubscribers(), b.ReplayErrors())
				}
				if pol == "callback-close" && policyRuns.Load() != 1 {
					t.Fatalf("the policy callback ran %d times, want once (the fourth overflow)", policyRuns.Load())
				}
				if j.ctx.Err() == nil {
					t.Fatalf("the subscriber is closed but the client's context is not cancelled")
				}
				if len(g) == 0 || g[0] != 4 || firstGap(g) >= 0 || g[len(g)-1] > 28 {
					t.Fatalf("wire %v: want a run of each event once and in order from 4, up to the last fence (28)", g)
				}
				// Four fence reads and four catch-up reads: the store is read
				// a bounded number of times, and no more once the subscriber is gone.
				if want := int64(2 * catchUpTailOverflows); reads != want {
					t.Fatalf("%d store reads, want %d (K catch-ups and K fence reads)", reads, want)
				}
				time.Sleep(30 * time.Millisecond)
				if st.h.reads.Load() != reads {
					t.Fatalf("the store was read again after the close: %d reads, was %d", st.h.reads.Load(), reads)
				}
				b.Close()
				j.finish()
				goroutinesSettleTo(t, before)
			})
		}
	}
}

// T2: with an explicit Drop policy the fourth overflow drops and the subscriber
// goes live. The queue of 2 holds 29 and 30; 31, 32 and 33 do not fit and are
// lost to this client, each counted once in DroppedEvents and each one policy
// run. Everything else is on the wire once and in order: 4..30, then the next
// event, 34. The client is not closed.
func TestBrokerCatchUpBoundDropGoesLiveWithALoss(t *testing.T) {
	for _, st := range tailStores(t) {
		t.Run(st.name, func(t *testing.T) {
			var policyRuns atomic.Int64
			b := NewBroker(BrokerConfig{ReplayStore: st.h, SubscriberBuffer: tailBuf, OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy {
				policyRuns.Add(1)
				return BrokerPolicyDrop
			}})
			defer b.Close()
			publishN(b, 5)
			armTails(st.h, b, catchUpTailOverflows, false)
			j := join(t, b, "3")
			g, ok := waitIDs(j, 5*time.Second, lastIs(30))
			if !ok {
				t.Fatalf("wire %v: 30 never arrived (dropped %d, closed %d, subs %d)", g, b.DroppedEvents(), b.ClosedSubscribers(), b.SubscriberCount())
			}
			b.Publish(Event{Data: "end"}) // 34
			g, ok = waitIDs(j, 5*time.Second, lastIs(34))
			t.Logf("%s: reads %d wire %v closed %d dropped %d policy runs %d subs %d", st.name, st.h.reads.Load(), g, b.ClosedSubscribers(), b.DroppedEvents(), policyRuns.Load(), b.SubscriberCount())
			want := append(seq(4, 30), 34)
			if !ok || !slices.Equal(g, want) {
				t.Fatalf("wire %v, want %v (31..33 lost, the rest once and in order)", g, want)
			}
			if b.DroppedEvents() != 3 || policyRuns.Load() != 3 || b.ClosedSubscribers() != 0 || b.RemovedSubscribers() != 0 || b.ReplayErrors() != 0 || b.SubscriberCount() != 1 || j.ctx.Err() != nil {
				t.Fatalf("dropped %d, policy runs %d, closed %d, removed %d, replayErrors %d, subs %d, ctx err %v: want 3, 3, 0, 0, 0, 1, nil", b.DroppedEvents(), policyRuns.Load(), b.ClosedSubscribers(), b.RemovedSubscribers(), b.ReplayErrors(), b.SubscriberCount(), j.ctx.Err())
			}
			if r := st.h.reads.Load(); r != int64(2*catchUpTailOverflows) {
				t.Fatalf("%d store reads, want %d", r, 2*catchUpTailOverflows)
			}
		})
	}
}

// T3: three tail overflows are not enough, four are, and the count belongs to
// the subscriber. Subscriber A has three overflows and goes live from a fourth
// tail that does not overflow: not closed, every event once and in order, and
// a later live event reaches it. B, on the same Broker, does the same: its count
// does not start from A's. C has four and is closed.
func TestBrokerCatchUpBoundThreeIsNotEnoughAndTheCountIsPerSubscriber(t *testing.T) {
	for _, st := range tailStores(t) {
		t.Run(st.name, func(t *testing.T) {
			b := NewBroker(BrokerConfig{ReplayStore: st.h, SubscriberBuffer: tailBuf})
			defer b.Close()
			publishN(b, 5)
			for _, who := range []string{"A", "B"} {
				base := st.h.reads.Load()
				armTails(st.h, b, catchUpTailOverflows-1, true)
				j := join(t, b, "3")
				// The fourth tail does not overflow: once its fence read has begun
				// (read 8) the subscriber is live and an event published now is
				// queued behind it.
				deadline := time.Now().Add(5 * time.Second)
				for st.h.reads.Load() < base+int64(2*catchUpTailOverflows) && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				b.Publish(Event{Data: "end"})
				end := storeHead(st.h)
				g, ok := waitIDs(j, 5*time.Second, lastIs(end))
				t.Logf("%s/%s: reads %d wire %d..%d (%d events) closed %d dropped %d subs %d", st.name, who, st.h.reads.Load(), g[0], g[len(g)-1], len(g), b.ClosedSubscribers(), b.DroppedEvents(), b.SubscriberCount())
				if !ok || g[0] != 4 || firstGap(g) >= 0 {
					t.Fatalf("%s: wire %v: want every event once and in order from 4 up to %d", who, g, end)
				}
				if b.ClosedSubscribers() != 0 || b.DroppedEvents() != 0 || b.RemovedSubscribers() != 0 || b.ReplayErrors() != 0 || b.SubscriberCount() != 1 || j.ctx.Err() != nil {
					t.Fatalf("%s: closed %d, dropped %d, removed %d, replayErrors %d, subs %d, ctx err %v: want 0, 0, 0, 0, 1, nil", who, b.ClosedSubscribers(), b.DroppedEvents(), b.RemovedSubscribers(), b.ReplayErrors(), b.SubscriberCount(), j.ctx.Err())
				}
				j.finish() // gone: the next subscriber is the only one
				if b.SubscriberCount() != 0 {
					t.Fatalf("%s: still subscribed after its handler returned", who)
				}
			}
			armTails(st.h, b, catchUpTailOverflows, false)
			j := join(t, b, "3")
			waitDone(t, j, "C")
			if b.ClosedSubscribers() != 1 || b.SubscriberCount() != 0 || j.ctx.Err() == nil {
				t.Fatalf("C: closed %d, subs %d, ctx err %v: want 1, 0, a cancelled context", b.ClosedSubscribers(), b.SubscriberCount(), j.ctx.Err())
			}
		})
	}
}

// T4: with OnSlowSubscriber answering Remove, the fourth overflow removes the
// subscriber: RemovedSubscribers, not ClosedSubscribers, and the callback ran
// once. A removal leaves the connection open and ends the subscription (the
// handler, which holds it, unsubscribes).
func TestBrokerCatchUpBoundRemove(t *testing.T) {
	for _, st := range tailStores(t) {
		t.Run(st.name, func(t *testing.T) {
			var policyRuns atomic.Int64
			b := NewBroker(BrokerConfig{ReplayStore: st.h, SubscriberBuffer: tailBuf, OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy {
				policyRuns.Add(1)
				return BrokerPolicyRemove
			}})
			defer b.Close()
			publishN(b, 5)
			before := runtime.NumGoroutine()
			armTails(st.h, b, catchUpTailOverflows, false)
			j := join(t, b, "3")
			deadline := time.Now().Add(5 * time.Second)
			for b.RemovedSubscribers() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(30 * time.Millisecond)
			reads := st.h.reads.Load()
			t.Logf("%s: reads %d removed %d closed %d dropped %d policy runs %d subs %d", st.name, reads, b.RemovedSubscribers(), b.ClosedSubscribers(), b.DroppedEvents(), policyRuns.Load(), b.SubscriberCount())
			if b.RemovedSubscribers() != 1 || b.ClosedSubscribers() != 0 || b.DroppedEvents() != 0 || policyRuns.Load() != 1 || b.SubscriberCount() != 0 || b.ReplayErrors() != 0 {
				t.Fatalf("removed %d, closed %d, dropped %d, policy runs %d, subs %d, replayErrors %d: want 1, 0, 0, 1, 0, 0", b.RemovedSubscribers(), b.ClosedSubscribers(), b.DroppedEvents(), policyRuns.Load(), b.SubscriberCount(), b.ReplayErrors())
			}
			if reads != int64(2*catchUpTailOverflows) {
				t.Fatalf("%d store reads, want %d", reads, 2*catchUpTailOverflows)
			}
			if g := rvIDs(j.wire()); len(g) == 0 || g[0] != 4 || firstGap(g) >= 0 {
				t.Fatalf("wire %v: want a run of each event once and in order from 4", g)
			}
			j.finish()
			b.Close()
			goroutinesSettleTo(t, before)
		})
	}
}
