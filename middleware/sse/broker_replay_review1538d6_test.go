package sse

import (
	"strconv"
	"sync"
	"testing"
	"time"
)

// A store that returns the same page of 100 events for any lastID, while
// a publisher keeps publishing: the pre-fence loop in catchUp re-reads while
// recorded moves and the page is >= one chunk. noProgress is ignored there.
func TestD6SamePageUnderSustainedPublishing(t *testing.T) {
	st := &d3Store{ReplayStore: NewRingBuffer(1 << 20), capCalls: 2000}
	st.fn = func(_ string, _ []Event) []Event {
		evs := make([]Event, 100)
		for i := range evs {
			evs[i] = Event{ID: strconv.Itoa(i + 1), Data: "e"}
		}
		return evs
	}
	b := NewBroker(BrokerConfig{ReplayStore: st, SubscriberBuffer: 1 << 16})
	defer b.Close()
	for range 200 {
		b.Publish(Event{Data: "e"})
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				b.Publish(Event{Data: "x"})
				time.Sleep(20 * time.Microsecond)
			}
		}
	})
	j := join(t, b, "0")
	time.Sleep(300 * time.Millisecond)
	calls := st.calls.Load()
	close(stop)
	wg.Wait()
	time.Sleep(50 * time.Millisecond)
	got := rvIDs(j.finish())
	// The repeated page is read once and written once; the second read makes no
	// progress, the subscriber goes live with a fence, and the read up to it fails:
	// counted, and the stream ends, however busy the feed is.
	if calls > 5 || count(got, 1) != 1 || b.ReplayErrors() != 1 {
		t.Errorf("a store that repeats a page, with publishing going on: %d Since calls in 300 ms, id 1 written %d times, ReplayErrors %d (want at most 5, 1, 1)", calls, count(got, 1), b.ReplayErrors())
	}
}

// First read of a same-page store whose page ends at the client's cursor,
// nothing recorded after: the page is written again (duplicates), with no error.
func TestD6FirstReadNoProgressWritesDuplicates(t *testing.T) {
	st := &d3Store{ReplayStore: NewRingBuffer(5000), capCalls: 2000}
	st.fn = func(_ string, all []Event) []Event {
		return []Event{{ID: "9", Data: "e"}, {ID: "10", Data: "e"}}
	}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	for range 10 {
		b.Publish(Event{Data: "e"})
	}
	j := join(t, b, "10")
	time.Sleep(30 * time.Millisecond)
	b.Publish(Event{Data: "live"})
	time.Sleep(30 * time.Millisecond)
	got := rvIDs(j.finish())
	if len(got) != 1 || got[0] != 11 || b.ReplayErrors() != 0 {
		t.Errorf("a first read that ends at the cursor wrote events the client already has: wire %v (want [11]), ReplayErrors %d (want 0)", got, b.ReplayErrors())
	}
}
