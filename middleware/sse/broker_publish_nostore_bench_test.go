package sse

import (
	"context"
	"strconv"
	"testing"
)

// This file uses only API that exists before BrokerConfig.ReplayStore, so the
// same file runs on both trees for a before/after benchstat of the Broker
// without a store:
//
//	go test ./middleware/sse -run '^$' -bench 'BenchmarkBrokerPublishNoStore' -count 20
//
// The subscribers are registered directly with full queues, so every send takes
// the drop branch and no drain goroutine adds noise: the numbers are the cost of
// Publish and PublishPrepared themselves, at 0, 100 and 1000 subscribers.
func fullQueueBroker(cfg BrokerConfig, n int) *Broker {
	cfg.SubscriberBuffer = 1
	b := NewBroker(cfg)
	for range n {
		s := &brokerSubscriber{queue: make(chan *PreparedEvent, 1), done: make(chan struct{})}
		s.queue <- nil
		b.subscribers[&Client{}] = s
	}
	return b
}

func BenchmarkBrokerPublishNoStore(b *testing.B) {
	ev := Event{Data: "x"}
	pe := NewPreparedEvent(ev)
	for _, n := range []int{0, 100, 1000} {
		b.Run("Publish/subs="+strconv.Itoa(n), func(b *testing.B) {
			br := fullQueueBroker(BrokerConfig{}, n)
			b.ReportAllocs()
			for b.Loop() {
				br.Publish(ev)
			}
		})
		b.Run("PublishPrepared/subs="+strconv.Itoa(n), func(b *testing.B) {
			br := fullQueueBroker(BrokerConfig{}, n)
			b.ReportAllocs()
			for b.Loop() {
				br.PublishPrepared(pe)
			}
		})
	}
}

// BenchmarkBrokerSubscribeNoStore is the cost of Subscribe and its unsubscribe
// on a Broker without a store (allocations are the figure to compare): the same
// file runs on both trees.
//
//	go test ./middleware/sse -run '^$' -bench 'BenchmarkBrokerSubscribeNoStore' -benchmem
func BenchmarkBrokerSubscribeNoStore(b *testing.B) {
	br := NewBroker(BrokerConfig{})
	defer br.Close()
	c := &Client{ctx: context.Background()}
	b.ReportAllocs()
	for b.Loop() {
		unsub := br.Subscribe(c)
		unsub()
	}
}
