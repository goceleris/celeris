package sse

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/middleware/store"
)

// With no TTL (the default) the KV store must not keep the records of the events
// its index no longer lists: after three times the cap of appends the number of
// event records is the number the index lists, not every event ever recorded.
func TestKVReplayStoreEvictionKeepsTheRecordCountBounded(t *testing.T) {
	const maxIndex = 100
	kv := store.NewMemoryKV()
	t.Cleanup(kv.Close)
	st, err := NewKVReplayStore(KVReplayStoreConfig{KV: kv, Prefix: "t:", MaxIndex: maxIndex}) // TTL 0
	if err != nil {
		t.Fatal(err)
	}
	for range 3 * maxIndex {
		if _, err := st.Append(context.Background(), Event{Data: "e"}); err != nil {
			t.Fatal(err)
		}
	}
	ks := st.(*kvStore)
	// The records of an eviction are deleted at the next one, so the KV holds
	// what the index lists and the last quarter it dropped, no more.
	deadline := time.Now().Add(5 * time.Second)
	for {
		ks.indexMu.Lock()
		listed, lagged := len(ks.index), len(ks.lagged)
		ks.indexMu.Unlock()
		keys, err := kv.Scan(context.Background(), "t:events/")
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) == listed+lagged && listed <= maxIndex && lagged <= maxIndex/4 {
			t.Logf("after %d appends: %d records, %d listed in the index, %d from the last eviction", 3*maxIndex, len(keys), listed, lagged)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %d appends the KV holds %d event records, the index lists %d and the last eviction %d (cap %d)", 3*maxIndex, len(keys), listed, lagged, maxIndex)
		}
		time.Sleep(time.Millisecond)
	}
}

// Replays while the store is evicting (the cap is small, the publishers many):
// no panic, no event twice, ids increasing; an event that was evicted while a
// reader had its id is skipped (a hole only for ids that left the index, as for an
// expired record), so every subscriber that keeps up gets the last event.
func TestKVReplayStoreReplayWhileEvicting(t *testing.T) {
	kv := store.NewMemoryKV()
	t.Cleanup(kv.Close)
	st, err := NewKVReplayStore(KVReplayStoreConfig{KV: kv, Prefix: "t:", MaxIndex: 200})
	if err != nil {
		t.Fatal(err)
	}
	b := NewBroker(BrokerConfig{ReplayStore: st, SubscriberBuffer: 1 << 16})
	defer b.Close()
	for range 100 {
		b.Publish(Event{Data: "old"})
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 500 {
				b.Publish(Event{Data: "x"})
			}
		})
	}
	var js []*joiner
	for i := range 12 {
		cur := int(b.recorded.Load()) - 150 + i*10
		js = append(js, join(t, b, strconv.Itoa(max(cur, 1))))
		time.Sleep(200 * time.Microsecond)
	}
	wg.Wait()
	b.Publish(Event{Data: "end"})
	total := int(b.recorded.Load())
	for _, j := range js {
		deadline := time.Now().Add(10 * time.Second)
		for {
			if g := rvIDs(j.wire()); len(g) > 0 && g[len(g)-1] == total {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("a subscriber never got the last event (%d)", total)
			}
			time.Sleep(time.Millisecond)
		}
		got := rvIDs(j.finish())
		for i := 1; i < len(got); i++ {
			if got[i] <= got[i-1] {
				t.Fatalf("ids not increasing (a duplicate or a reorder): %d after %d", got[i], got[i-1])
			}
		}
	}
}
