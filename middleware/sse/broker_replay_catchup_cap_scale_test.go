package sse

// Tests for the cap on the reads of a catch-up past its backlog when the backlog
// is long: the cap is 32 plus the reads the backlog took, so that a client that
// keeps up is not closed for the size of its backlog. The 32 in the tests is a
// literal on purpose: it pins catchUpReadCap.

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/celeristest"
)

// bigStores are stores that keep tens of thousands of events.
func bigStores(t *testing.T) []tailStore {
	return []tailStore{
		{"ring", newHookPager(NewRingBuffer(1 << 17))},
		{"kv", newHookPager(newKVStoreT(t, 1<<17))},
	}
}

// A backlog of 64 pages (16,384 events) with 200 events published before each of
// the first 64 reads, then nothing: a publisher that a fast client outruns. The
// 12,800 events published meanwhile take about 50 reads past the backlog, more
// than 32. The subscriber must go live, with every event once and in order, and
// not be closed. A cap of 32 flat closes it at read 97.
func TestBrokerCatchUpCapLargeBacklogWithPublishesIsNotClosed(t *testing.T) {
	for _, st := range bigStores(t) {
		t.Run(st.name, func(t *testing.T) {
			b := NewBroker(BrokerConfig{ReplayStore: st.h})
			defer b.Close()
			publishN(b, 64*256)
			base := st.h.reads.Load()
			st.h.hook = func(n int64) {
				if k := n - base; k >= 1 && k <= 64 {
					publishN(b, 200)
				}
			}
			j := join(t, b, "0")
			end := 64*256 + 64*200
			g, ok := waitIDs(j, 20*time.Second, func(g []int) bool { return len(g) > 0 && g[len(g)-1] == end || b.ClosedSubscribers() > 0 })
			reads := st.h.reads.Load() - base
			t.Logf("%s: reads %d, wire %d events, closed %d", st.name, reads, len(g), b.ClosedSubscribers())
			if !ok || b.ClosedSubscribers() != 0 || len(g) != end || g[0] != 1 || firstGap(g) >= 0 || b.SubscriberCount() != 1 || j.ctx.Err() != nil {
				t.Fatalf("closed %d, wire %d events (want %d once and in order), subs %d", b.ClosedSubscribers(), len(g), end, b.SubscriberCount())
			}
			if reads <= 64+32 {
				t.Fatalf("%d reads: the test is meant to need more than 32 reads past the backlog", reads)
			}
		})
	}
}

// A backlog of 12,000 events and a steady publisher (2,000 events a second, a
// store that takes 1 ms a read): the client keeps up, goes live and is not closed.
func TestBrokerCatchUpCapLargeBacklogSteadyPublisherGoesLive(t *testing.T) {
	for _, st := range bigStores(t) {
		t.Run(st.name, func(t *testing.T) {
			b := NewBroker(BrokerConfig{ReplayStore: st.h})
			defer b.Close()
			publishN(b, 12000)
			st.h.hook = func(int64) { time.Sleep(time.Millisecond) }
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				tick := time.NewTicker(500 * time.Microsecond)
				defer tick.Stop()
				for {
					select {
					case <-stop:
						return
					case <-tick.C:
						b.Publish(Event{Data: "x"})
					}
				}
			})
			j := join(t, b, "0")
			live := func() bool {
				b.mu.RLock()
				defer b.mu.RUnlock()
				for _, s := range b.subscribers {
					return !s.rs.catchingUp.Load() && !s.rs.inTail.Load()
				}
				return false
			}
			deadline := time.Now().Add(20 * time.Second)
			for !live() && j.ctx.Err() == nil && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			close(stop)
			wg.Wait()
			t.Logf("%s: reads %d, closed %d, live %v", st.name, st.h.reads.Load(), b.ClosedSubscribers(), live())
			if b.ClosedSubscribers() != 0 || j.ctx.Err() != nil || !live() {
				t.Fatalf("closed %d, ctx err %v, live %v: want a client that keeps up to go live", b.ClosedSubscribers(), j.ctx.Err(), live())
			}
		})
	}
}

// The cap is 32 plus the reads the backlog took. A backlog of 1,024 events is
// 4 reads (Subscribe's and 3 more; the fourth holds the event with the id the
// Broker had recorded last, head). Every read from the second has 70 events
// published before it, so none is ever short. The reads past the backlog are then
// allowed up to 32 + 3 = 35: 4 + 35 = 39 reads, and the policy runs before the
// 40th. A cap of 32 flat gives 36, one of 31 or 33 plus 3 gives 38 or 40.
func TestBrokerCatchUpCapIsThirtyTwoPlusTheBacklogReads(t *testing.T) {
	for _, st := range bigStores(t) {
		t.Run(st.name, func(t *testing.T) {
			b := NewBroker(BrokerConfig{ReplayStore: st.h, SubscriberBuffer: tailBuf})
			publishN(b, 1024)
			before := runtime.NumGoroutine()
			base := st.h.reads.Load()
			st.h.after = nil
			st.h.hook = func(n int64) {
				if k := n - base; k >= 2 {
					publishN(b, 70)
				}
			}
			j := join(t, b, "0")
			waitDone(t, j, st.name)
			reads := st.h.reads.Load() - base
			t.Logf("%s: reads %d, closed %d", st.name, reads, b.ClosedSubscribers())
			if reads != 39 || b.ClosedSubscribers() != 1 || b.SubscriberCount() != 0 || j.ctx.Err() == nil {
				t.Fatalf("reads %d (want 39), closed %d (want 1), subs %d", reads, b.ClosedSubscribers(), b.SubscriberCount())
			}
			b.Close()
			j.finish()
			goroutinesSettleTo(t, before)
		})
	}
}

// A Broker that has recorded nothing yet (a store kept across a restart: 600
// events appended to the store directly, no Publish) and a backlog above one
// page. A publisher that outpaces every read (300 events before each read from
// the second, more than a page) must still be counted and closed after the cap.
// The Broker gets its head from its first Publish.
func TestBrokerCatchUpCapBrokerThatRecordedNothingYet(t *testing.T) {
	for _, st := range bigStores(t) {
		t.Run(st.name, func(t *testing.T) {
			for range 600 {
				if _, err := st.h.Append(context.Background(), Event{Data: "x"}); err != nil {
					t.Fatal(err)
				}
			}
			b := NewBroker(BrokerConfig{ReplayStore: st.h, SubscriberBuffer: tailBuf})
			defer b.Close()
			before := runtime.NumGoroutine()
			base := st.h.reads.Load()
			st.h.hook = func(n int64) {
				if k := n - base; k >= 2 {
					publishN(b, 300)
				}
			}
			j := join(t, b, "0")
			waitDone(t, j, st.name)
			reads := st.h.reads.Load() - base
			t.Logf("%s: reads %d, closed %d", st.name, reads, b.ClosedSubscribers())
			if b.ClosedSubscribers() != 1 || b.SubscriberCount() != 0 || j.ctx.Err() == nil || reads > 100 {
				t.Fatalf("closed %d (want 1), subs %d, reads %d (want about 40)", b.ClosedSubscribers(), b.SubscriberCount(), reads)
			}
			b.Close()
			j.finish()
			goroutinesSettleTo(t, before)
		})
	}
}

// A callback that ends the subscription with the function Subscribe returned,
// which waits for the drain, while the drain waits for the callback at the cap:
// no deadlock. The callback returns, the handler returns, the goroutines settle.
// Each wait has a timeout, so that a hang fails the test and does not hang it.
func TestBrokerCatchUpCapCallbackUnsubscribes(t *testing.T) {
	h := newHookPager(NewRingBuffer(100000))
	var unsubs sync.Map // *Client -> func()
	var returned atomic.Bool
	b := NewBroker(BrokerConfig{ReplayStore: h, SubscriberBuffer: 2, OnSlowSubscriber: func(c *Client, _ *PreparedEvent) BrokerPolicy {
		if u, ok := unsubs.Load(c); ok {
			u.(func())()
		}
		returned.Store(true)
		return BrokerPolicyDrop
	}})
	defer b.Close()
	publishN(b, 5)
	before := runtime.NumGoroutine()
	armPreTail(h, b, 1000)
	done := make(chan struct{})
	started := make(chan struct{})
	c2, _ := newSSEContext(t, celeristest.WithHeader("last-event-id", "3"))
	var client atomic.Pointer[Client]
	go func() {
		defer close(done)
		_ = New(Config{HeartbeatInterval: -1, Handler: func(c *Client) {
			client.Store(c)
			u := b.Subscribe(c)
			unsubs.Store(c, u)
			close(started)
			<-c.Context().Done()
			u()
		}})(c2)
	}()
	<-started
	deadline := time.Now().Add(5 * time.Second)
	for !returned.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !returned.Load() {
		t.Fatalf("DEADLOCK: the callback's unsubscribe waits for the drain, which waits for the callback (reads %d)", h.reads.Load())
	}
	if b.SubscriberCount() != 0 {
		t.Fatalf("%d subscribers after the callback ended the subscription", b.SubscriberCount())
	}
	client.Load().cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("the handler did not return in 5 s after the callback ended the subscription")
	}
	b.Close()
	goroutinesSettleTo(t, before)
}
