package sse

import (
	"strconv"
	"testing"
	"time"
)

// inclusiveFn is a Since that includes lastID's own event (when lastID is a
// recorded id), with every event after it.
func inclusiveFn(lastID string, all []Event) []Event {
	n, _ := strconv.Atoi(lastID)
	if n < 1 {
		return all
	}
	return append([]Event{{ID: lastID, Data: "e"}}, all...)
}

// An inclusive store and a client that reconnects at the head (missed
// nothing): its Since returns [lastID] only. Control: an exclusive store.
func TestD5InclusiveStoreClientAtHead(t *testing.T) {
	for _, incl := range []bool{false, true} {
		t.Run(map[bool]string{false: "exclusive", true: "inclusive"}[incl], func(t *testing.T) {
			var b *Broker
			st := &d3Store{ReplayStore: NewRingBuffer(5000), capCalls: 10000}
			if incl {
				st.fn = inclusiveFn
			}
			// An event published while the first Since runs (outside every lock):
			// the catch-up has to deliver it; a fresh start registered after the
			// Since does not.
			st.hook = func(call int64) {
				if call == 1 {
					b.Publish(Event{Data: "during-first-read"})
				}
			}
			b = NewBroker(BrokerConfig{ReplayStore: st})
			defer b.Close()
			for range 100 {
				b.Publish(Event{Data: "e"})
			}
			j := join(t, b, "100")
			time.Sleep(30 * time.Millisecond)
			b.Publish(Event{Data: "live"})
			time.Sleep(30 * time.Millisecond)
			got := rvIDs(j.finish())
			if len(got) != 2 || got[0] != 101 || got[1] != 102 || b.ReplayErrors() != 0 {
				t.Errorf("client at the head of the store: wire %v (want [101 102]), ReplayErrors %d (want 0)", got, b.ReplayErrors())
			}
		})
	}
}

// Pure at-head reconnect on an inclusive store: Since returns [lastID]
// only. Optionally an event is published after the store computed its answer
// and before Subscribe registers the subscriber (the window a fresh start has
// and a catch-up does not).
func TestD5InclusiveAtHeadPure(t *testing.T) {
	for _, racing := range []bool{false, true} {
		t.Run(map[bool]string{false: "quiet", true: "publish-after-read"}[racing], func(t *testing.T) {
			var b *Broker
			st := &d3Store{ReplayStore: NewRingBuffer(5000), capCalls: 10000}
			st.fn = func(lastID string, all []Event) []Event {
				out := inclusiveFn(lastID, all)
				if racing && st.calls.Load() == 1 {
					b.Publish(Event{Data: "after-read"})
				}
				return out
			}
			b = NewBroker(BrokerConfig{ReplayStore: st})
			defer b.Close()
			for range 100 {
				b.Publish(Event{Data: "e"})
			}
			j := join(t, b, "100")
			time.Sleep(30 * time.Millisecond)
			b.Publish(Event{Data: "live"})
			time.Sleep(30 * time.Millisecond)
			got := rvIDs(j.finish())
			want := 1
			if racing {
				want = 2
			}
			if len(got) != want || b.ReplayErrors() != 0 {
				t.Errorf("inclusive store, client at the head: wire %v (want %d events, the last of them live), ReplayErrors %d (want 0)", got, want, b.ReplayErrors())
			}
		})
	}
}
