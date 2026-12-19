package sse

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestBrokerReplayPolicyCounters is TestBrokerPolicyCounters (celeris#1567) on a
// Broker with a ReplayStore, whose publishes run their own fan-out loops: a
// recorded Publish runs fanOut, a PublishPrepared runs publishPreparedStore. The
// default policy of a Broker with a store is Close, so a full queue with no
// callback feeds ClosedSubscribers, and settleSlow feeds DroppedEvents,
// RemovedSubscribers and ClosedSubscribers with the callback's answer, by exactly
// what the loop of a Broker without a store does.
func TestBrokerReplayPolicyCounters(t *testing.T) {
	const subs, extra = 3, 5
	for _, pub := range []struct {
		name string
		do   func(*Broker)
	}{
		{"Publish", func(b *Broker) { b.Publish(Event{Data: "x"}) }},
		{"PublishPrepared", func(b *Broker) { b.PublishPrepared(NewPreparedEvent(Event{Data: "x"})) }},
	} {
		newBroker := func(policy func(*Client, *PreparedEvent) BrokerPolicy) *Broker {
			return NewBroker(BrokerConfig{SubscriberBuffer: 1, OnSlowSubscriber: policy, ReplayStore: NewRingBuffer(1024)})
		}
		// With a store the default policy is Close: every slow subscriber is
		// closed by the first publish that finds its queue full, and nothing is
		// dropped. The Drop that this subtest asserted before the default changed
		// is asserted by callback-drop, with the callback that keeps it.
		t.Run(pub.name+"/default-close", func(t *testing.T) {
			b := newBroker(nil)
			defer b.Close()
			defer subscribeGatedSlow(t, b, subs)()
			for range extra {
				pub.do(b)
			}
			if b.ClosedSubscribers() != subs || b.RemovedSubscribers() != 0 || b.DroppedEvents() != 0 || b.SubscriberCount() != 0 {
				t.Fatalf("closed %d removed %d dropped %d registered %d, want %d 0 0 0", b.ClosedSubscribers(), b.RemovedSubscribers(), b.DroppedEvents(), b.SubscriberCount(), subs)
			}
		})
		t.Run(pub.name+"/callback-drop", func(t *testing.T) {
			var calls atomic.Int64
			b := newBroker(func(*Client, *PreparedEvent) BrokerPolicy {
				calls.Add(1)
				return BrokerPolicyDrop
			})
			defer b.Close()
			defer subscribeGatedSlow(t, b, subs)()
			for range extra {
				pub.do(b)
			}
			if got := b.DroppedEvents(); got != subs*extra || calls.Load() != subs*extra {
				t.Fatalf("DroppedEvents %d, callback calls %d, want %d", got, calls.Load(), subs*extra)
			}
		})
		t.Run(pub.name+"/callback-remove", func(t *testing.T) {
			b := newBroker(func(*Client, *PreparedEvent) BrokerPolicy { return BrokerPolicyRemove })
			defer b.Close()
			defer subscribeGatedSlow(t, b, subs)()
			for range extra {
				pub.do(b)
			}
			if b.RemovedSubscribers() != subs || b.ClosedSubscribers() != 0 || b.DroppedEvents() != 0 || b.SubscriberCount() != 0 {
				t.Fatalf("removed %d closed %d dropped %d registered %d, want %d 0 0 0", b.RemovedSubscribers(), b.ClosedSubscribers(), b.DroppedEvents(), b.SubscriberCount(), subs)
			}
		})
		t.Run(pub.name+"/callback-close", func(t *testing.T) {
			b := newBroker(func(*Client, *PreparedEvent) BrokerPolicy { return BrokerPolicyClose })
			defer b.Close()
			defer subscribeGatedSlow(t, b, subs)()
			for range extra {
				pub.do(b)
			}
			if b.ClosedSubscribers() != subs || b.RemovedSubscribers() != 0 || b.DroppedEvents() != 0 || b.SubscriberCount() != 0 {
				t.Fatalf("closed %d removed %d dropped %d registered %d, want %d 0 0 0", b.ClosedSubscribers(), b.RemovedSubscribers(), b.DroppedEvents(), b.SubscriberCount(), subs)
			}
		})
		t.Run(pub.name+"/callback-panic", func(t *testing.T) {
			b := newBroker(func(*Client, *PreparedEvent) BrokerPolicy { panic("policy") })
			defer b.Close()
			defer subscribeGatedSlow(t, b, subs)()
			pub.do(b)
			if b.CallbackPanics() != subs || b.DroppedEvents() != 0 || b.RemovedSubscribers() != 0 || b.ClosedSubscribers() != 0 {
				t.Fatalf("panics %d dropped %d removed %d closed %d, want %d 0 0 0", b.CallbackPanics(), b.DroppedEvents(), b.RemovedSubscribers(), b.ClosedSubscribers(), subs)
			}
		})
	}
}

// TestBrokerReplayPendingSkipsAreCounted: a recorded Publish does not offer an
// event to a subscriber whose callback for an earlier event is still running
// (pending), so that none overtakes the event that did not fit. Those events are
// lost to the subscriber exactly as the full queue loses them on a Broker without
// a store, and they are counted with the callback's answer: in DroppedEvents when
// it is Drop (the subscriber stays), not at all when it is Remove (as the event
// that did not fit is not). Each is counted once: the next callback starts from
// zero.
func TestBrokerReplayPendingSkipsAreCounted(t *testing.T) {
	const skipped = 4
	for _, answer := range []BrokerPolicy{BrokerPolicyDrop, BrokerPolicyRemove} {
		name := map[BrokerPolicy]string{BrokerPolicyDrop: "drop", BrokerPolicyRemove: "remove"}[answer]
		t.Run(name, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			var calls atomic.Int64
			b := NewBroker(BrokerConfig{
				SubscriberBuffer: 1,
				ReplayStore:      NewRingBuffer(1024),
				OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy {
					if calls.Add(1) == 1 {
						entered <- struct{}{}
						<-release
					}
					return answer
				},
			})
			defer b.Close()
			defer subscribeGatedSlow(t, b, 1)()
			first := make(chan struct{})
			go func() {
				defer close(first)
				b.Publish(Event{Data: "did not fit"})
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the callback did not run")
			}
			for range skipped {
				b.Publish(Event{Data: "skipped"}) // the subscriber is pending: not offered, no callback
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("callback calls %d while the first was running, want 1 (the later events skip a pending subscriber)", n)
			}
			if n := b.DroppedEvents(); n != 0 {
				t.Fatalf("DroppedEvents %d before the callback answered, want 0", n)
			}
			close(release)
			<-first
			switch answer {
			case BrokerPolicyDrop:
				if n := b.DroppedEvents(); n != 1+skipped {
					t.Fatalf("DroppedEvents %d after Drop, want %d (the event that did not fit and the %d skipped)", n, 1+skipped, skipped)
				}
				b.Publish(Event{Data: "next"}) // the queue is still full: one more callback, one more drop
				if n, c := b.DroppedEvents(), calls.Load(); n != 2+skipped || c != 2 {
					t.Fatalf("DroppedEvents %d, calls %d after one more Publish, want %d and 2 (each skipped event counted once)", n, c, 2+skipped)
				}
			case BrokerPolicyRemove:
				if b.DroppedEvents() != 0 || b.RemovedSubscribers() != 1 || b.SubscriberCount() != 0 {
					t.Fatalf("dropped %d removed %d registered %d after Remove, want 0 1 0", b.DroppedEvents(), b.RemovedSubscribers(), b.SubscriberCount())
				}
			}
		})
	}
}
