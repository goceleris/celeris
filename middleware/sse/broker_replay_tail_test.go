package sse

// Regression tests for the last read of a catch-up (the tail: the store read up
// to the fence while the publishers already queue for the subscriber) and for a
// Last-Event-ID past the store's newest id. Each forces its interleaving with a
// store hook; none needs a sleep to be right.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// hookPager is a store that can limit a read (the Broker reads it in pieces,
// as the in-tree stores), whose n-th read (1 is Subscribe's) runs hook before
// the inner read and after behind it.
type hookPager struct {
	ReplayStore
	p     pagedStore
	reads atomic.Int64
	hook  func(n int64)
	after func(n int64, ctx context.Context, id string, err error)
}

func newHookPager(inner ReplayStore) *hookPager {
	return &hookPager{ReplayStore: inner, p: inner.(pagedStore)}
}

func (h *hookPager) sinceLimit(ctx context.Context, id string, limit int) (replayPage, error) {
	n := h.reads.Add(1)
	if h.hook != nil {
		h.hook(n)
	}
	pg, err := h.p.sinceLimit(ctx, id, limit)
	if h.after != nil {
		h.after(n, ctx, id, err)
	}
	return pg, err
}

// hookSince is the same over a store's Since alone: a store that has only Since
// (an in-tree store behind a wrapper that hides its paged read).
type hookSince struct {
	ReplayStore
	reads atomic.Int64
	hook  func(n int64)
	after func(n int64, ctx context.Context, id string, err error)
}

func (h *hookSince) Since(ctx context.Context, id string) ([]Event, error) {
	n := h.reads.Add(1)
	if h.hook != nil {
		h.hook(n)
	}
	evs, err := h.ReplayStore.Since(ctx, id)
	if h.after != nil {
		h.after(n, ctx, id, err)
	}
	return evs, err
}

// tailArm is a store whose reads can be hooked: the ring and the KV store as
// pagers, and the ring with Since only.
type tailArm struct {
	name  string
	st    ReplayStore
	reads func() int64
	set   func(hook func(int64), after func(int64))
}

func tailArms(t *testing.T) []tailArm {
	ring := newHookPager(NewRingBuffer(100))
	kv := newHookPager(newKVStoreT(t, 1000))
	since := &hookSince{ReplayStore: NewRingBuffer(100)}
	pagerSet := func(h *hookPager) func(func(int64), func(int64)) {
		return func(hook func(int64), after func(int64)) {
			h.hook = hook
			h.after = func(n int64, _ context.Context, _ string, _ error) { after(n) }
		}
	}
	return []tailArm{
		{"ring", ring, ring.reads.Load, pagerSet(ring)},
		{"kv", kv, kv.reads.Load, pagerSet(kv)},
		{"ring-since-only", since, since.reads.Load, func(hook func(int64), after func(int64)) {
			since.hook = hook
			since.after = func(n int64, _ context.Context, _ string, _ error) { after(n) }
		}},
	}
}

// storeHead is the newest id an in-tree store holds (0: none).
func storeHead(st ReplayStore) int {
	switch s := st.(type) {
	case *hookPager:
		return storeHead(s.ReplayStore)
	case *ringStore:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.count == 0 {
			return 0
		}
		return int(s.nextSeq)
	case *kvStore:
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		if len(s.index) == 0 {
			return 0
		}
		return int(s.index[len(s.index)-1])
	}
	panic(fmt.Sprintf("storeHead: %T", st))
}

// waitIDs polls j's wire until pred holds or d passes, and returns the ids.
func waitIDs(j *joiner, d time.Duration, pred func([]int) bool) ([]int, bool) {
	deadline := time.Now().Add(d)
	for {
		g := rvIDs(j.wire())
		if pred(g) {
			return g, true
		}
		if time.Now().After(deadline) {
			return g, false
		}
		time.Sleep(time.Millisecond)
	}
}

func lastIs(n int) func([]int) bool {
	return func(g []int) bool { return len(g) > 0 && g[len(g)-1] == n }
}

func seq(from, to int) []int {
	out := make([]int, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// firstGap is the index of the first id that does not follow its predecessor
// by one (a hole, a duplicate or a reorder), or -1.
func firstGap(g []int) int {
	for i := 1; i < len(g); i++ {
		if g[i] != g[i-1]+1 {
			return i
		}
	}
	return -1
}

// The events published while the tail is read overflow the subscriber's queue
// (SubscriberBuffer 4, 10 published during the fence read). Under every policy
// nothing is dropped and no policy runs: the subscriber goes back to catching up
// and reads them from the store. Store 1..5, Last-Event-ID 3.
func TestBrokerReplayTailOverflowGoesBackToCatchingUp(t *testing.T) {
	for _, pol := range []string{"default-drop", "close", "remove"} {
		for _, arm := range tailArms(t) {
			t.Run(pol+"/"+arm.name, func(t *testing.T) {
				cfg := BrokerConfig{ReplayStore: arm.st, SubscriberBuffer: 4}
				var policyRuns atomic.Int64
				if pol != "default-drop" {
					answer := BrokerPolicyClose
					if pol == "remove" {
						answer = BrokerPolicyRemove
					}
					cfg.OnSlowSubscriber = func(*Client, *PreparedEvent) BrokerPolicy {
						policyRuns.Add(1)
						return answer
					}
				}
				b := NewBroker(cfg)
				defer b.Close()
				for range 5 {
					b.Publish(Event{Data: "x"})
				}
				arm.set(func(n int64) {
					if n == 2 { // the fence read (fence 7): 8..17 are offered to a queue of 4
						for range 10 {
							b.Publish(Event{Data: "x"})
						}
					}
				}, func(n int64) {
					if n == 1 { // Subscribe's read (4, 5): 6, 7 are recorded, not offered
						for range 2 {
							b.Publish(Event{Data: "x"})
						}
					}
				})
				j := join(t, b, "3")
				// The end event is published once the subscriber is live: published during the
				// last catch-up (between its read and its check) it is another tail and another
				// read, which is right, but not this interleaving (celeris c1301e56, the sibling
				// TestBrokerReplayTailSecondOverflow).
				live := func() bool {
					b.mu.RLock()
					defer b.mu.RUnlock()
					for _, s := range b.subscribers {
						return !s.rs.catchingUp.Load() && !s.rs.inTail.Load()
					}
					return false
				}
				waitIDs(j, 5*time.Second, func(g []int) bool { return (len(g) >= 8 && live()) || b.SubscriberCount() == 0 })
				b.Publish(Event{Data: "end"}) // 18
				g, ok := waitIDs(j, 5*time.Second, lastIs(18))
				t.Logf("%s/%s: reads %d wire %v dropped %d closed %d removed %d policy runs %d replayErrors %d subs %d", pol, arm.name, arm.reads(), g, b.DroppedEvents(), b.ClosedSubscribers(), b.RemovedSubscribers(), policyRuns.Load(), b.ReplayErrors(), b.SubscriberCount())
				if !ok || !slices.Equal(g, seq(4, 18)) {
					t.Fatalf("%s/%s: wire %v, want 4..18 once each and in order (dropped %d, closed %d, removed %d)", pol, arm.name, g, b.DroppedEvents(), b.ClosedSubscribers(), b.RemovedSubscribers())
				}
				if b.DroppedEvents() != 0 || policyRuns.Load() != 0 || b.ClosedSubscribers() != 0 || b.RemovedSubscribers() != 0 || b.ReplayErrors() != 0 || b.SubscriberCount() != 1 {
					t.Fatalf("%s/%s: dropped %d, policy runs %d, closed %d, removed %d, replayErrors %d, subs %d: want 0, 0, 0, 0, 0, 1", pol, arm.name, b.DroppedEvents(), policyRuns.Load(), b.ClosedSubscribers(), b.RemovedSubscribers(), b.ReplayErrors(), b.SubscriberCount())
				}
				if r := arm.reads(); r != 3 {
					t.Fatalf("%s/%s: %d store reads, want 3", pol, arm.name, r)
				}
			})
		}
	}
}

// A second overflow during the second tail: SubscriberBuffer 2, store 1..5,
// Last-Event-ID 3. The first tail (fence 7) overflows with 8..12; the catch-up
// from the fence reads 8..12, goes live with fence 14 and that tail overflows
// with 15..20; the third catch-up reads 15..20 and goes live. Five reads, and
// each burst finds the subscriber in its tail and sends it back. The end event
// is published once the subscriber is live: published during the last catch-up
// (between its read and its check) it is a third tail and a sixth read, which
// is right, but not this interleaving.
func TestBrokerReplayTailSecondOverflow(t *testing.T) {
	for _, arm := range tailArms(t) {
		t.Run(arm.name, func(t *testing.T) {
			b := NewBroker(BrokerConfig{ReplayStore: arm.st, SubscriberBuffer: 2})
			defer b.Close()
			for range 5 {
				b.Publish(Event{Data: "x"})
			}
			sub := func() *brokerSubscriber {
				b.mu.RLock()
				defer b.mu.RUnlock()
				for _, s := range b.subscribers {
					return s
				}
				return nil
			}
			var overflows atomic.Int64
			burst := func(k int) { // k events at a fence read: an overflow if it sends the subscriber back
				s := sub()
				inTail := s != nil && s.rs.inTail.Load() && !s.rs.catchingUp.Load()
				for range k {
					b.Publish(Event{Data: "x"})
				}
				if inTail && s.rs.catchingUp.Load() {
					overflows.Add(1)
				}
			}
			arm.set(func(n int64) {
				switch n {
				case 2: // first fence read: 8..12 into a queue of 2
					burst(5)
				case 4: // second fence read: 15..20 into a queue of 2
					burst(6)
				}
			}, func(n int64) {
				switch n {
				case 1, 3: // 6, 7 after Subscribe's read; 13, 14 after the first catch-up's read (a second tail)
					for range 2 {
						b.Publish(Event{Data: "x"})
					}
				}
			})
			j := join(t, b, "3")
			live := func() bool {
				s := sub()
				return s != nil && !s.rs.catchingUp.Load() && !s.rs.inTail.Load()
			}
			waitIDs(j, 5*time.Second, func(g []int) bool { return (len(g) >= 17 && live()) || b.SubscriberCount() == 0 })
			b.Publish(Event{Data: "end"}) // 21
			g, ok := waitIDs(j, 5*time.Second, lastIs(21))
			t.Logf("%s: reads %d tail overflows %d wire %v dropped %d replayErrors %d subs %d", arm.name, arm.reads(), overflows.Load(), g, b.DroppedEvents(), b.ReplayErrors(), b.SubscriberCount())
			if !ok || !slices.Equal(g, seq(4, 21)) {
				t.Fatalf("%s: wire %v, want 4..21 once each and in order (dropped %d)", arm.name, g, b.DroppedEvents())
			}
			if o := overflows.Load(); o != 2 {
				t.Fatalf("%s: %d tail overflows, want 2: the second tail did not overflow", arm.name, o)
			}
			if r := arm.reads(); r != 5 {
				t.Fatalf("%s: %d store reads, want 5", arm.name, r)
			}
			if b.DroppedEvents() != 0 || b.ReplayErrors() != 0 || b.SubscriberCount() != 1 {
				t.Fatalf("%s: dropped %d, replayErrors %d, subs %d: want 0, 0, 1", arm.name, b.DroppedEvents(), b.ReplayErrors(), b.SubscriberCount())
			}
		})
	}
}

// A publisher that never stops for the length of the test, at SubscriberBuffer
// 1 and 64, and a burst larger than the queue at each of the first fence reads
// (the subscriber is no longer catching up, the drain reads the tail): the
// client receives a contiguous run, with nothing dropped. The steady publisher
// publishes only when the subscriber's queue has room, so that once the
// subscriber is live (where Drop is lossy by contract) it cannot overflow it;
// every overflow is one of a tail. A catch-up read is followed by one more
// event, so that each catch-up has a tail until the bursts are done.
func TestBrokerReplayTailOverflowSteadyPublisher(t *testing.T) {
	for _, buf := range []int{1, 64} {
		t.Run(fmt.Sprintf("buffer=%d", buf), func(t *testing.T) {
			const prefill, burstTails = 500, 4
			h := newHookPager(NewRingBuffer(1 << 17))
			b := NewBroker(BrokerConfig{ReplayStore: h, SubscriberBuffer: buf})
			defer b.Close()
			for range prefill {
				b.Publish(Event{Data: "x"})
			}
			var tails atomic.Int64
			// The only subscriber, as soon as Subscribe has registered it (before its
			// drain starts), not once the test has stored the client: the drain's
			// second read must already find it catching up, or no "after" event is
			// recorded behind that read and the subscriber goes live with no tail.
			sub := func() *brokerSubscriber {
				b.mu.RLock()
				defer b.mu.RUnlock()
				for _, s := range b.subscribers {
					return s
				}
				return nil
			}
			h.hook = func(int64) {
				if s := sub(); s != nil && !s.rs.catchingUp.Load() && tails.Load() < burstTails {
					tails.Add(1) // a fence read: the publishers queue for the subscriber
					for range buf + 8 {
						b.Publish(Event{Data: "burst"})
					}
				}
			}
			h.after = func(int64, context.Context, string, error) {
				if s := sub(); s != nil && s.rs.catchingUp.Load() && tails.Load() < burstTails {
					// A catch-up read: one more event recorded behind it, so that
					// the catch-up goes live with a fence ahead of its cursor (a
					// tail), whatever the steady publisher does.
					b.Publish(Event{Data: "after"})
				}
			}
			j := join(t, b, "1")
			room := func() bool {
				s := sub()
				return s != nil && len(s.queue) < cap(s.queue)
			}
			stop := make(chan struct{})
			var wg sync.WaitGroup
			var steady atomic.Int64
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if steady.Load() < 100000 && room() {
						b.Publish(Event{Data: "steady"})
						steady.Add(1)
						time.Sleep(5 * time.Microsecond)
					} else {
						time.Sleep(10 * time.Microsecond)
					}
				}
			})
			deadline := time.Now().Add(5 * time.Second)
			for tails.Load() < burstTails && time.Now().Before(deadline.Add(-3*time.Second)) {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond) // the publisher keeps going after the bursts
			close(stop)
			wg.Wait()
			for !room() && time.Now().Before(deadline) {
				time.Sleep(100 * time.Microsecond)
			}
			b.Publish(Event{Data: "end"})
			end := storeHead(h)
			g, ok := waitIDs(j, 10*time.Second, lastIs(end))
			t.Logf("buffer %d: tails with a burst %d, reads %d, steady %d, %d events on the wire (last %v), dropped %d, replayErrors %d, subs %d", buf, tails.Load(), h.reads.Load(), steady.Load(), len(g), g[max(0, len(g)-1):], b.DroppedEvents(), b.ReplayErrors(), b.SubscriberCount())
			if tails.Load() < 1 {
				t.Fatalf("buffer %d: the tail was not set up: tails with a burst %d, reads %d", buf, tails.Load(), h.reads.Load())
			}
			if i := firstGap(g); i >= 0 {
				t.Fatalf("buffer %d: a hole, duplicate or reorder at %d -> %d", buf, g[i-1], g[i])
			}
			if !ok || len(g) == 0 || g[0] != 2 {
				t.Fatalf("buffer %d: the wire is not 2..%d (got %d events, first %v)", buf, end, len(g), g[:min(1, len(g))])
			}
			if tails.Load() < burstTails {
				t.Fatalf("buffer %d: the tail was set up %d times, want %d (reads %d)", buf, tails.Load(), burstTails, h.reads.Load())
			}
			if b.DroppedEvents() != 0 || b.ReplayErrors() != 0 || b.SubscriberCount() != 1 {
				t.Fatalf("buffer %d: dropped %d, replayErrors %d, subs %d: want 0, 0, 1", buf, b.DroppedEvents(), b.ReplayErrors(), b.SubscriberCount())
			}
		})
	}
}

// A Last-Event-ID past the newest id of the store (8 with 1..5 recorded) is a
// fresh start, on the ring and on the KV store: no replay error, the stream stays
// open, live events once each. On the unfixed stores the first read was empty
// with no error, the subscriber went live with fence 5, events recorded before
// the fence read (6..10) were read after 8, and the fence was never reached: a
// false ReplayErrors count and an ended stream.
func TestBrokerReplayCursorPastTheHeadPager(t *testing.T) {
	for _, kind := range []string{"ring", "kv"} {
		t.Run(kind, func(t *testing.T) {
			var inner ReplayStore
			if kind == "ring" {
				inner = NewRingBuffer(100)
			} else {
				inner = newKVStoreT(t, 1000)
			}
			h := newHookPager(inner)
			b := NewBroker(BrokerConfig{ReplayStore: h})
			defer b.Close()
			for range 5 {
				b.Publish(Event{Data: "x"})
			}
			var once sync.Once
			publish5 := func() {
				once.Do(func() {
					for range 5 {
						b.Publish(Event{Data: "x"})
					}
				})
			} // 6..10
			h.hook = func(n int64) {
				if n == 2 { // a fence read, if there is one
					publish5()
				}
			}
			j := join(t, b, "8")
			for i := 0; i < 100 && h.reads.Load() < 2; i++ {
				time.Sleep(time.Millisecond)
			}
			publish5()
			b.Publish(Event{Data: "end"}) // 11
			g, ok := waitIDs(j, 3*time.Second, func(g []int) bool { return lastIs(11)(g) || b.SubscriberCount() == 0 })
			t.Logf("%s: reads %d wire %v replayErrors %d subs %d", kind, h.reads.Load(), g, b.ReplayErrors(), b.SubscriberCount())
			if !ok || !slices.Equal(g, seq(6, 11)) || b.ReplayErrors() != 0 || b.SubscriberCount() != 1 {
				t.Fatalf("%s: wire %v, replayErrors %d, subs %d: want 6..11, 0, 1 (a fresh start)", kind, g, b.ReplayErrors(), b.SubscriberCount())
			}
		})
	}
}

// The same with a store that has only Since (the ring behind a wrapper that
// hides its paged read). On the unfixed ring the wire was 9 10 6 7 8 9 10 11:
// twice and out of order, with no error.
func TestBrokerReplayCursorPastTheHeadSinceOnly(t *testing.T) {
	var b *Broker
	var once sync.Once
	publish5 := func() {
		once.Do(func() {
			for range 5 {
				b.Publish(Event{Data: "x"})
			}
		})
	}
	sp := &spyStore{ReplayStore: NewRingBuffer(100)}
	var calls atomic.Int64
	sp.sinceHook = func(string) ([]Event, error, bool) {
		if calls.Add(1) == 2 {
			publish5()
		}
		return nil, nil, false
	}
	b = NewBroker(BrokerConfig{ReplayStore: sp})
	defer b.Close()
	for range 5 {
		b.Publish(Event{Data: "x"})
	}
	j := join(t, b, "8")
	for i := 0; i < 100 && calls.Load() < 2; i++ {
		time.Sleep(time.Millisecond)
	}
	publish5()
	b.Publish(Event{Data: "end"}) // 11
	g, ok := waitIDs(j, 3*time.Second, func(g []int) bool { return lastIs(11)(g) || b.SubscriberCount() == 0 })
	t.Logf("since-only: Since calls %d wire %v replayErrors %d subs %d", calls.Load(), g, b.ReplayErrors(), b.SubscriberCount())
	if !ok || !slices.Equal(g, seq(6, 11)) || b.ReplayErrors() != 0 || b.SubscriberCount() != 1 {
		t.Fatalf("since-only: wire %v, replayErrors %d, subs %d: want 6..11, 0, 1 (a fresh start)", g, b.ReplayErrors(), b.SubscriberCount())
	}
}

// A store of your own that breaks the contract: an empty read with no error for
// an id past its newest. The Broker cannot tell that from a client that is
// caught up, but when the read up to the fence comes back empty after the
// catch-up has written events, it ends the stream and counts it, rather than
// going on with the queue, which repeats what was written (the unfixed wire was
// 9 10 6 7 8 9 10 11, no error).
func TestBrokerReplayEmptyTailReadAfterWritesEndsTheStream(t *testing.T) {
	var b *Broker
	var once sync.Once
	publish5 := func() {
		once.Do(func() {
			for range 5 {
				b.Publish(Event{Data: "x"})
			}
		})
	}
	inner := NewRingBuffer(100)
	sp := &spyStore{ReplayStore: inner}
	var calls atomic.Int64
	sp.sinceHook = func(id string) ([]Event, error, bool) {
		if calls.Add(1) == 2 {
			publish5()
		}
		evs, err := inner.Since(context.Background(), id)
		if errors.Is(err, ErrLastIDUnknown) {
			return nil, nil, true // the contract says ErrLastIDUnknown
		}
		return evs, err, true
	}
	b = NewBroker(BrokerConfig{ReplayStore: sp})
	defer b.Close()
	for range 5 {
		b.Publish(Event{Data: "x"})
	}
	j := join(t, b, "8")
	for i := 0; i < 100 && calls.Load() < 2; i++ {
		time.Sleep(time.Millisecond)
	}
	publish5()
	b.Publish(Event{Data: "end"}) // 11
	waitIDs(j, 3*time.Second, func(g []int) bool { return lastIs(11)(g) || b.SubscriberCount() == 0 })
	time.Sleep(20 * time.Millisecond) // anything still on its way
	g := rvIDs(j.wire())
	t.Logf("contract-breaking store: Since calls %d wire %v replayErrors %d subs %d", calls.Load(), g, b.ReplayErrors(), b.SubscriberCount())
	if i := firstGap(g); i >= 0 && g[i] <= g[i-1] {
		t.Fatalf("wire %v: %d after %d (twice or out of order)", g, g[i], g[i-1])
	}
	// 11 is on the wire when it was recorded before the third read of the tail
	// (Since after 10 returns it), which races the test's Publish: the wire is
	// a run of recorded events in order from 9, up to the newest, either way.
	newest := storeHead(inner)
	if len(g) < 2 || g[0] != 9 || firstGap(g) >= 0 || g[len(g)-1] > newest || b.ReplayErrors() != 1 || b.SubscriberCount() != 0 {
		t.Fatalf("wire %v, replayErrors %d, subs %d: want a consecutive run from 9 (9 10, or 9 10 11), none past the newest recorded (%d), the stream ended and counted once", g, b.ReplayErrors(), b.SubscriberCount(), newest)
	}
	if j.ctx.Err() == nil {
		t.Fatalf("the replay error was counted and the subscriber removed, but the client's stream is still open (its context is not done): the client must reconnect from 10 or 11")
	}
}

// parkedPrepared is publishPreparedStore's step for the one subscriber, run by
// the test so that it can stop between the catchingUp read and the send, where
// a PublishPrepared can be preempted, with no hook on the publish path: it holds
// b.mu shared across both, as publishPreparedStore does, and its queue-full
// branch is that function's. It is a copy of that step:
// TestBrokerReplayTailBarrierSource1538 is what ties it to the real function
// (and endTail's barrier and fanOut's flip to what this test assumes).
func parkedPrepared(b *Broker, pe *PreparedEvent, checked chan<- struct{}, release <-chan struct{}) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, s := range b.subscribers {
		if s.rs.catchingUp.Load() {
			close(checked)
			return
		}
		close(checked)
		<-release
		select {
		case s.queue <- pe:
		default:
			if s.rs.inTail.Load() {
				return
			}
			b.droppedEvents.Add(1)
		}
		return
	}
	close(checked)
}

// wireTokens is the id of each event with data on the wire, or its data when
// it has no id.
func wireTokens(wire string) (out []string) {
	for _, e := range wireEvents(wire) {
		if e.Data == "" {
			continue
		}
		if e.ID != "" {
			out = append(out, e.ID)
		} else {
			out = append(out, e.Data)
		}
	}
	return out
}

// A PublishPrepared that read catchingUp before a tail overflow and sends after
// it must not land in the queue after endTail has discarded it: it would be
// written after 11, a Publish that began after the PublishPrepared returned
// (store 1..5, SubscriberBuffer 2, Last-Event-ID 3: the fence read is 6, 7; 8, 9
// fill the queue, 10 sends the subscriber back). With endTail's barrier the
// prepared event's send finds the queue still full and the subscriber still in
// its tail: it is skipped, not written and not counted.
func TestBrokerReplayTailPreparedEventIsNotReordered(t *testing.T) {
	for _, arm := range tailArms(t) {
		t.Run(arm.name, func(t *testing.T) {
			b := NewBroker(BrokerConfig{ReplayStore: arm.st, SubscriberBuffer: 2})
			defer b.Close()
			for range 5 {
				b.Publish(Event{Data: "x"})
			}
			checked := make(chan struct{})
			release := make(chan struct{})
			pDone := make(chan struct{})
			arm.set(func(n int64) {
				switch n {
				case 2: // the fence read (fence 7): P reads catchingUp (false) and stops
					go func() {
						parkedPrepared(b, NewPreparedEvent(Event{Data: "P"}), checked, release)
						close(pDone)
					}()
					<-checked
					for range 3 { // 8, 9 fill the queue; 10 sends the subscriber back
						b.Publish(Event{Data: "x"})
					}
					time.AfterFunc(100*time.Millisecond, func() { close(release) }) // P goes on later, on its own
				case 3: // the read from the fence, after endTail
					<-pDone                     // P has returned
					b.Publish(Event{Data: "x"}) // 11, after P
				}
			}, func(n int64) {
				if n == 1 { // 6, 7 recorded, not offered
					for range 2 {
						b.Publish(Event{Data: "x"})
					}
				}
			})
			j := join(t, b, "3")
			deadline := time.Now().Add(5 * time.Second)
			for !slices.Contains(wireTokens(j.wire()), "11") && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond) // a late P
			g := wireTokens(j.wire())
			t.Logf("%s: reads %d wire %v dropped %d replayErrors %d subs %d", arm.name, arm.reads(), g, b.DroppedEvents(), b.ReplayErrors(), b.SubscriberCount())
			want := []string{"4", "5", "6", "7", "8", "9", "10", "11"}
			if !slices.Equal(g, want) || b.DroppedEvents() != 0 || b.ReplayErrors() != 0 || b.SubscriberCount() != 1 {
				t.Fatalf("%s: wire %v dropped %d replayErrors %d subs %d: want %v (P skipped, not counted), 0, 0, 1", arm.name, g, b.DroppedEvents(), b.ReplayErrors(), b.SubscriberCount(), want)
			}
		})
	}
}
