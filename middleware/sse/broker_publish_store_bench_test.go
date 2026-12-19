package sse

import (
	"context"
	"strconv"
	"testing"

	"github.com/goceleris/celeris/middleware/store"
)

// The cost of a Broker with a ReplayStore, at 0, 100 and 1000 subscribers whose
// queues are full, for the ring and the KV store (in-memory KV: a KV over a
// network adds its round trip to every Publish, and nothing else can publish
// meanwhile). A Broker with a store has a slow-subscriber policy, so each full
// queue takes the slow path: a goroutine per subscriber on every Publish, with an
// explicit Drop that keeps the subscriber (BenchmarkBrokerPublishRoom has the
// cost with room in the queues). The Parallel variant has GOMAXPROCS publishers:
// they serialise on the publish lock, so it shows what the lock costs when it is
// contended.
//
//	go test ./middleware/sse -run '^$' -bench 'BenchmarkBrokerPublishStore' -count 10
func benchStores(b *testing.B) map[string]func() ReplayStore {
	return map[string]func() ReplayStore{
		"ring": func() ReplayStore { return NewRingBuffer(1000) },
		"kv": func() ReplayStore {
			kv := store.NewMemoryKV()
			b.Cleanup(kv.Close)
			s, err := NewKVReplayStore(KVReplayStoreConfig{KV: kv, Prefix: "bench:", MaxIndex: 4000})
			if err != nil {
				b.Fatal(err)
			}
			return s
		},
	}
}

// fullQueueStoreBroker is fullQueueBroker for a Broker with a store: its
// subscribers carry the replay state every subscriber of such a Broker has.
func fullQueueStoreBroker(st ReplayStore, n int) *Broker {
	// A Broker with a store closes a slow subscriber by default, which the
	// zero Clients of this benchmark cannot take, and a nil callback is no longer
	// possible: an explicit Drop keeps the benchmark on a full queue. The queue
	// is full, so every send takes the slow path (a goroutine per subscriber).
	br := fullQueueBroker(BrokerConfig{ReplayStore: st, OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy { return BrokerPolicyDrop }}, n)
	for _, s := range br.subscribers {
		s.rs = &replayState{}
	}
	return br
}

func BenchmarkBrokerPublishStore(b *testing.B) {
	ev := Event{Data: "x"}
	for name, mk := range benchStores(b) {
		for _, n := range []int{0, 100, 1000} {
			b.Run(name+"/Publish/subs="+strconv.Itoa(n), func(b *testing.B) {
				br := fullQueueStoreBroker(mk(), n)
				b.ReportAllocs()
				for b.Loop() {
					br.Publish(ev)
				}
			})
			b.Run(name+"/Parallel/subs="+strconv.Itoa(n), func(b *testing.B) {
				br := fullQueueStoreBroker(mk(), n)
				b.ReportAllocs()
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						br.Publish(ev)
					}
				})
			})
		}
	}
}

// BenchmarkBrokerReplayStoreSince is the cost of the Since a reconnecting
// subscriber makes, which holds every publisher for its duration, at the number
// of missed events given.
func BenchmarkBrokerReplayStoreSince(b *testing.B) {
	for name, mk := range benchStores(b) {
		for _, missed := range []int{10, 1000} {
			b.Run(name+"/missed="+strconv.Itoa(missed), func(b *testing.B) {
				st := mk()
				for range missed + 1 {
					if _, err := st.Append(context.Background(), Event{Data: "x"}); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := st.Since(context.Background(), "1"); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
