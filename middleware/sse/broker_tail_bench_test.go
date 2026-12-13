package sse

import (
	"strconv"
	"testing"
)

// roomStoreBroker is a Broker with a ring store and n live subscribers whose
// queues always have room (the benchmark empties them), with no drain
// goroutine: what is measured is the publish and the fan-out alone.
func roomStoreBroker(n int) (*Broker, []*brokerSubscriber) {
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(1 << 16), SubscriberBuffer: 64})
	subs := make([]*brokerSubscriber, n)
	for i := range subs {
		s := &brokerSubscriber{queue: make(chan *PreparedEvent, 64), done: make(chan struct{}), rs: &replayState{}}
		b.subscribers[new(Client)] = s
		subs[i] = s
	}
	return b, subs
}

func emptyQueues(subs []*brokerSubscriber) {
	for _, s := range subs {
		for len(s.queue) > 0 {
			<-s.queue
		}
	}
}

// BenchmarkBrokerLiveRoom is a recorded Publish, and the fan-out of a prepared
// event alone, to live subscribers whose queues have room: the path that the
// catch-up's tail must not add to.
func BenchmarkBrokerLiveRoom(b *testing.B) {
	ev := Event{Data: "x"}
	for _, n := range []int{1, 100} {
		b.Run("Publish/subs="+strconv.Itoa(n), func(b *testing.B) {
			br, subs := roomStoreBroker(n)
			i := 0
			for b.Loop() {
				br.Publish(ev)
				if i++; i == 32 {
					i = 0
					emptyQueues(subs)
				}
			}
		})
		b.Run("fanOut/subs="+strconv.Itoa(n), func(b *testing.B) {
			br, subs := roomStoreBroker(n)
			pe := NewPreparedEvent(Event{ID: "1", Data: "x"})
			i := 0
			for b.Loop() {
				br.fanOut(pe)
				if i++; i == 32 {
					i = 0
					emptyQueues(subs)
				}
			}
		})
	}
}
