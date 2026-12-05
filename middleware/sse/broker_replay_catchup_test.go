package sse

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The catch-up form of the replay: a subscriber that reconnects with a
// Last-Event-ID is read up to the head of the store by its own drain, outside
// every lock, while the publishers skip it; only the switch to live is under
// the publish lock. Nothing is lost with the default config (buffer 64, Drop)
// however long the replay takes, and nothing is delivered twice.

// Publishers publish many more events than the buffer holds during a replay
// that a slow client takes its time over; every event arrives exactly once, in
// order. Unscripted; run with -race -count 100.
func TestBrokerReplayCatchUpLosesNothingWithTheDefaultConfig(t *testing.T) {
	const backlog, publishers, each = 300, 4, 300
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100000)}) // buffer 64, policy Drop
	defer b.Close()
	for range backlog {
		b.Publish(Event{Data: "old"})
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range publishers {
		wg.Go(func() {
			<-start
			for range each {
				b.Publish(Event{Data: "live"})
			}
		})
	}
	close(start)
	j := join(t, b, "10", &delayStreamer{delay: 200 * time.Microsecond}) // far slower than the publishers
	wg.Wait()
	total := backlog + publishers*each
	checkConsecutive(t, j.waitData(t, total-10), 11, total)
	time.Sleep(5 * time.Millisecond) // a duplicate would arrive by now
	checkConsecutive(t, wireData(j.finish()), 11, total)
	if n := b.ReplayErrors(); n != 0 {
		t.Fatalf("ReplayErrors %d", n)
	}
}

func wireData(wire string) []Event {
	var out []Event
	for _, e := range wireEvents(wire) {
		if e.Data != "" {
			out = append(out, e)
		}
	}
	return out
}

// The switch to live races publishes: subscribers that reconnect at a cursor
// close to the head, while a publisher runs flat out, each see every event after
// their cursor once and in order, whichever side of the switch it fell on.
func TestBrokerReplayCatchUpSwitchToLiveRacesPublishers(t *testing.T) {
	// A large live buffer: what the test checks is the switch, and a Drop after
	// the subscriber is live stays lossy by contract.
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100000), SubscriberBuffer: 100000})
	defer b.Close()
	for range 50 {
		b.Publish(Event{Data: "old"})
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					b.Publish(Event{Data: "x"})
				}
			}
		})
	}
	type jn struct {
		j      *joiner
		cursor int
	}
	var js []jn
	for range 40 {
		cur := int(b.recorded.Load()) - 3
		js = append(js, jn{join(t, b, strconv.Itoa(cur)), cur})
		runtime.Gosched()
	}
	close(stop)
	wg.Wait()
	total := int(b.recorded.Load())
	for _, x := range js {
		checkConsecutive(t, x.j.waitData(t, total-x.cursor), x.cursor+1, total)
	}
	time.Sleep(5 * time.Millisecond)
	for _, x := range js {
		checkConsecutive(t, wireData(x.j.finish()), x.cursor+1, total)
	}
}

// Close, and a client that goes away, while the drain is catching up with
// publishers still running: no deadlock, no goroutine left.
func TestBrokerReplayCatchUpShutdownDuringTheCatchUp(t *testing.T) {
	for _, how := range []string{"close", "cancel", "unsubscribe"} {
		t.Run(how, func(t *testing.T) {
			before := runtime.NumGoroutine()
			b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100000)})
			for range 200 {
				b.Publish(Event{Data: "old"})
			}
			cg := newChunkGate(t, 1) // the second chunk of the first read blocks
			j := join(t, b, "0", cg)
			c := <-j.client
			<-cg.hit
			stop := make(chan struct{})
			var wg sync.WaitGroup
			for range 3 {
				wg.Go(func() {
					for {
						select {
						case <-stop:
							return
						default:
							b.Publish(Event{Data: "p"})
						}
					}
				})
			}
			time.Sleep(10 * time.Millisecond) // more events recorded than the drain has read
			switch how {
			case "close":
				b.Close()
			case "cancel":
				c.cancel()
			case "unsubscribe":
				go j.finish()
			}
			close(stop)
			wg.Wait()
			cg.release()
			j.finish()
			b.Close()
			goroutinesSettleTo(t, before)
		})
	}
}

// A store call that is in flight when the subscriber is removed is cancelled
// (a store honours its context), so the unsubscribe does not wait for it.
func TestBrokerReplayCatchUpCancelsAStoreCallInFlight(t *testing.T) {
	before := runtime.NumGoroutine()
	entered := make(chan struct{})
	var b *Broker
	st := &scriptStore{ReplayStore: NewRingBuffer(100)}
	st.first = func() { b.Publish(Event{Data: "e2"}) } // recorded after Subscribe began reading: the drain must read again
	st.later = func(ctx context.Context, _ string) ([]Event, error) {
		close(entered)
		<-ctx.Done() // hangs until its context ends
		return nil, ctx.Err()
	}
	b = NewBroker(BrokerConfig{ReplayStore: st})
	b.Publish(Event{Data: "e1"})
	j := join(t, b, "0")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not read the store a second time")
	}
	done := make(chan struct{})
	go func() { j.finish(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("unsubscribe waits for a store call that is in flight")
	}
	b.Close()
	goroutinesSettleTo(t, before)
}

// scriptStore runs first (if set) and then the real Since on its first call
// (Subscribe's), and later instead of Since on every later one (the drain's).
type scriptStore struct {
	ReplayStore
	n     atomic.Int32
	first func()
	later func(context.Context, string) ([]Event, error)
}

func (s *scriptStore) Since(ctx context.Context, id string) ([]Event, error) {
	if s.n.Add(1) == 1 {
		if s.first != nil {
			s.first()
		}
		return s.ReplayStore.Since(ctx, id)
	}
	return s.later(ctx, id)
}

// A store that fails during the catch-up is a failed Since: the subscriber goes
// live from there, the failure is counted, a partial result that came with the
// error is not delivered, and the events recorded while the catch-up was
// reading are not delivered either (documented: a fresh start).
func TestBrokerReplayCatchUpStoreErrorGoesLive(t *testing.T) {
	var b *Broker
	hold := make(chan struct{})
	st := &scriptStore{ReplayStore: NewRingBuffer(100)}
	st.first = func() { b.Publish(Event{Data: "during"}) } // the drain has to read again
	st.later = func(context.Context, string) ([]Event, error) {
		<-hold
		return []Event{{ID: "99", Data: "half"}}, errors.New("store down")
	}
	b = NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	for range 3 {
		b.Publish(Event{Data: "old"})
	}
	j := join(t, b, "0")
	j.waitData(t, 4) // 3 old and the one published during Subscribe's read, all from the first read
	close(hold)
	deadline := time.Now().Add(5 * time.Second)
	for b.ReplayErrors() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the failed read during the catch-up was not counted")
		}
		time.Sleep(time.Millisecond)
	}
	// The subscriber is live now: the next event arrives (id 5), the partial result does not.
	for {
		b.Publish(Event{Data: "after"})
		if len(wireData(j.wire())) >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no live event after the failed catch-up: %q", j.wire())
		}
		time.Sleep(time.Millisecond)
	}
	for _, e := range wireData(j.finish()) {
		if e.Data == "half" {
			t.Fatal("a partial result that came with the error was delivered")
		}
	}
}
