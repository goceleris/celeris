package sse

import (
	"strconv"
	"testing"
)

// roomBroker is a Broker whose subscribers' queues have room: the cost of
// Publish and PublishPrepared when no subscriber is slow, with no store and with
// the in-process ring and the in-memory KV. The default policy of a Broker with
// a store (Close) is consulted only for a full queue, so these rows must not
// move with it. The subscribers are registered directly, as in
// BenchmarkBrokerPublishNoStore, and the queues are emptied with the timer
// stopped, so that they never fill and no drain goroutine adds noise.
//
//	go test ./middleware/sse -run '^$' -bench 'BenchmarkBrokerPublishRoom' -count 10
const roomQueue = 512

func roomBroker(st ReplayStore, n int) *Broker {
	br := NewBroker(BrokerConfig{SubscriberBuffer: roomQueue, ReplayStore: st})
	for range n {
		s := &brokerSubscriber{queue: make(chan *PreparedEvent, roomQueue), done: make(chan struct{})}
		if st != nil {
			s.rs = &replayState{}
		}
		br.subscribers[&Client{}] = s
	}
	return br
}

// emptyRoom empties every queue; the caller has stopped the timer.
func emptyRoom(br *Broker) {
	for _, s := range br.subscribers {
		for len(s.queue) > 0 {
			<-s.queue
		}
	}
}

func BenchmarkBrokerPublishRoom(b *testing.B) {
	ev := Event{Data: "x"}
	pe := NewPreparedEvent(ev)
	stores := map[string]func() ReplayStore{
		"nostore": func() ReplayStore { return nil },
		"ring":    func() ReplayStore { return NewRingBuffer(1000) },
	}
	stores["kv"] = benchStores(b)["kv"]
	for name, mk := range stores {
		for _, n := range []int{0, 100, 1000} {
			b.Run(name+"/Publish/subs="+strconv.Itoa(n), func(b *testing.B) {
				br := roomBroker(mk(), n)
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					br.Publish(ev)
					if i++; i == roomQueue/2 {
						i = 0
						b.StopTimer()
						emptyRoom(br)
						b.StartTimer()
					}
				}
			})
			if name == "kv" {
				continue
			}
			b.Run(name+"/PublishPrepared/subs="+strconv.Itoa(n), func(b *testing.B) {
				br := roomBroker(mk(), n)
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					br.PublishPrepared(pe)
					if i++; i == roomQueue/2 {
						i = 0
						b.StopTimer()
						emptyRoom(br)
						b.StartTimer()
					}
				}
			})
		}
	}
}
