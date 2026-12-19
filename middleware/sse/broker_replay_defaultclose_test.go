package sse

import (
	"strconv"
	"testing"
	"time"
)

// TestBrokerReplayDefaultClosesASlowSubscriber: a Broker with a ReplayStore and
// no OnSlowSubscriber closes a subscriber whose queue is full, and counts it in
// ClosedSubscribers, not in DroppedEvents. The client reconnects with the last
// id it received and is caught up from the store: the two streams together have
// every id once and in order. The client received an event before it was cut,
// so it has a Last-Event-ID (a client cut before its first event has none: see
// celeris#1733).
func TestBrokerReplayDefaultClosesASlowSubscriber(t *testing.T) {
	const burst = 8
	for _, tc := range []struct {
		name  string
		store func(*testing.T) ReplayStore
	}{
		{"ring", func(*testing.T) ReplayStore { return NewRingBuffer(100) }},
		{"kv", func(t *testing.T) ReplayStore { return newKVStoreT(t, 100) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBroker(BrokerConfig{ReplayStore: tc.store(t), SubscriberBuffer: 1})
			defer b.Close()
			j := join(t, b, "", &delayStreamer{delay: 30 * time.Millisecond})
			clientCtx := j.ctx // the client goes back to its pool when the handler returns
			b.Publish(Event{Data: "first"})
			j.waitData(t, 1) // it has received an event, so it has a Last-Event-ID
			for range burst - 1 {
				b.Publish(Event{Data: "x"}) // faster than its 30 ms writes
			}
			deadline := time.Now().Add(5 * time.Second)
			for clientCtx.Err() == nil {
				if time.Now().After(deadline) {
					t.Fatal("the default policy of a Broker with a store did not close the slow client")
				}
				time.Sleep(time.Millisecond)
			}
			first := wireEvents(j.finish())
			if b.ClosedSubscribers() != 1 || b.DroppedEvents() != 0 || b.RemovedSubscribers() != 0 || b.SubscriberCount() != 0 {
				t.Fatalf("closed %d dropped %d removed %d registered %d, want 1 0 0 0", b.ClosedSubscribers(), b.DroppedEvents(), b.RemovedSubscribers(), b.SubscriberCount())
			}
			if len(first) == 0 || len(first) >= burst {
				t.Fatalf("the first stream has %d events, want 1 to %d: ids %v", len(first), burst-1, ids(first))
			}
			last := first[len(first)-1].ID
			r := join(t, b, last)
			n, _ := strconv.Atoi(last)
			second := r.waitData(t, burst-n)
			all := append(first, second...)
			checkConsecutive(t, all, 1, burst)
			if len(all) != burst {
				t.Fatalf("the two streams have %d events, want %d: ids %v", len(all), burst, ids(all))
			}
		})
	}
}

// TestBrokerDefaultPolicyByStore: a Broker without a store keeps the default
// Drop, with the nil policy that the fan-out loops short-circuit on, and counts
// what it drops in DroppedEvents. A Broker with a store has an ordinary policy
// set at construction, which an explicit callback that returns Drop replaces:
// that subscriber is kept and the event is counted in DroppedEvents.
func TestBrokerDefaultPolicyByStore(t *testing.T) {
	const subs, extra = 2, 4
	t.Run("no-store-drops", func(t *testing.T) {
		b := NewBroker(BrokerConfig{SubscriberBuffer: 1})
		defer b.Close()
		if b.cfg.OnSlowSubscriber != nil {
			t.Fatal("a Broker without a store has a policy callback: the nil fast path is gone")
		}
		defer subscribeGatedSlow(t, b, subs)()
		for range extra {
			b.Publish(Event{Data: "x"})
		}
		if b.DroppedEvents() != subs*extra || b.ClosedSubscribers() != 0 || b.RemovedSubscribers() != 0 || b.SubscriberCount() != subs {
			t.Fatalf("dropped %d closed %d removed %d registered %d, want %d 0 0 %d", b.DroppedEvents(), b.ClosedSubscribers(), b.RemovedSubscribers(), b.SubscriberCount(), subs*extra, subs)
		}
	})
	t.Run("store-default-is-set", func(t *testing.T) {
		b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(10)})
		defer b.Close()
		if b.cfg.OnSlowSubscriber == nil {
			t.Fatal("a Broker with a store has no default policy callback")
		}
		if got := b.cfg.OnSlowSubscriber(nil, nil); got != BrokerPolicyClose {
			t.Fatalf("the default of a Broker with a store answers %d, want Close (%d)", got, BrokerPolicyClose)
		}
	})
	t.Run("store-explicit-drop-drops", func(t *testing.T) {
		b := NewBroker(BrokerConfig{
			SubscriberBuffer: 1,
			ReplayStore:      NewRingBuffer(100),
			OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy { return BrokerPolicyDrop },
		})
		defer b.Close()
		defer subscribeGatedSlow(t, b, subs)()
		for range extra {
			b.Publish(Event{Data: "x"})
		}
		if b.DroppedEvents() != subs*extra || b.ClosedSubscribers() != 0 || b.RemovedSubscribers() != 0 || b.SubscriberCount() != subs {
			t.Fatalf("dropped %d closed %d removed %d registered %d, want %d 0 0 %d", b.DroppedEvents(), b.ClosedSubscribers(), b.RemovedSubscribers(), b.SubscriberCount(), subs*extra, subs)
		}
	})
}
