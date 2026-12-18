package sse

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// D1 attack: two subscribers, the callback closes A and drops for B, four
// publishers. A must see a hole-free prefix; B must keep receiving after its
// drops (the pending mark is cleared).
func TestR2D1TwoPolicies(t *testing.T) {
	ring := NewRingBuffer(100000)
	var aClient atomic.Pointer[Client]
	b := NewBroker(BrokerConfig{ReplayStore: ring, SubscriberBuffer: 1,
		OnSlowSubscriber: func(c *Client, _ *PreparedEvent) BrokerPolicy {
			time.Sleep(time.Duration(rand.IntN(5)) * time.Millisecond)
			if c == aClient.Load() {
				return BrokerPolicyClose
			}
			return BrokerPolicyDrop
		}})
	defer b.Close()
	ja := join(t, b, "", &delayStreamer{delay: 2 * time.Millisecond})
	ca := <-ja.client
	aClient.Store(ca)
	actx := ca.Context()
	jb := join(t, b, "", &delayStreamer{delay: 2 * time.Millisecond})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 150 {
				b.Publish(Event{Data: "x"})
				time.Sleep(time.Duration(rand.IntN(1000)) * time.Microsecond)
			}
		})
	}
	wg.Wait()
	time.Sleep(100 * time.Millisecond) // B's queue drains and its pending decisions are done
	b.Publish(Event{Data: "last"})
	total := int(b.recorded.Load())
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if g := rvIDs2(jb.wire()); len(g) > 0 && g[len(g)-1] == total {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ga := rvIDs2(ja.finish())
	gb := rvIDs2(jb.finish())
	for i, id := range ga {
		if id != i+1 {
			t.Fatalf("Close subscriber A: hole at %d: %v", i+1, ga)
		}
	}
	if actx.Err() == nil {
		t.Logf("A was never closed (no full queue): %d events", len(ga))
	}
	if len(gb) == 0 || gb[len(gb)-1] != total {
		t.Fatalf("Drop subscriber B stopped receiving: last %v of %d (%d events)", gb[len(gb)-1:], total, len(gb))
	}
	t.Logf("A got %d (closed=%v), B got %d of %d", len(ga), actx.Err() != nil, len(gb), total)
}

// D1 attack: the handler unsubscribes while a Close decision is pending; then
// the callback returns Close. No deadlock, no panic, the handler returns.
func TestR2D1UnsubscribeWhilePending(t *testing.T) {
	in := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100), SubscriberBuffer: 1,
		OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy {
			once.Do(func() { in <- struct{}{}; <-release })
			return BrokerPolicyClose
		}})
	defer b.Close()
	cg := newChunkGate(t, 0)
	j := join(t, b, "", cg)
	b.Publish(Event{Data: "1"})
	<-cg.hit
	b.Publish(Event{Data: "2"})
	go b.Publish(Event{Data: "3"})
	<-in
	b.Publish(Event{Data: "4"}) // skipped: pending
	cg.release()
	done := make(chan struct{})
	go func() { j.finish(); close(done) }()
	// The handler's teardown waits for the parked callback (brokerRefs, #926,
	// as on main); release it, then everything must finish.
	time.Sleep(50 * time.Millisecond)
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("unsubscribe while a policy is pending did not return after the callback returned")
	}
	time.Sleep(20 * time.Millisecond)
	if b.SubscriberCount() != 0 {
		t.Fatalf("subscribers %d", b.SubscriberCount())
	}
}

// D1 attack: a panicking callback clears the mark: the subscriber keeps
// receiving later events.
func TestR2D1PanicClearsPending(t *testing.T) {
	var n atomic.Int64
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100), SubscriberBuffer: 1,
		OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy {
			n.Add(1)
			panic("boom")
		}})
	defer b.Close()
	cg := newChunkGate(t, 0)
	j := join(t, b, "", cg)
	b.Publish(Event{Data: "1"})
	<-cg.hit
	b.Publish(Event{Data: "2"})
	b.Publish(Event{Data: "3"}) // full: callback panics
	cg.release()
	time.Sleep(20 * time.Millisecond)
	b.Publish(Event{Data: "4"})
	got := j.waitData(t, 3)
	j.finish()
	if got[len(got)-1].ID != "4" || n.Load() == 0 {
		t.Fatalf("after a panicking callback the subscriber got %v (callbacks %d)", ids(got), n.Load())
	}
}
