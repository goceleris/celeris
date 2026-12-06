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

// Publishers publish many more events than the buffer holds while a client is
// being caught up; every event arrives exactly once, in order, with the default
// config (buffer 64, Drop). The client's writes are held, so every one of the
// events is published while it is catching up (the publishers skip it; the events
// are in the store), then released.
func TestBrokerReplayCatchUpLosesNothingWithTheDefaultConfig(t *testing.T) {
	const backlog, publishers, each = 300, 4, 300
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100000)}) // buffer 64, policy Drop
	defer b.Close()
	for range backlog {
		b.Publish(Event{Data: "old"})
	}
	cg := newChunkGate(t, 0)
	j := join(t, b, "10", cg)
	<-cg.hit // the catch-up is writing its first chunk
	var wg sync.WaitGroup
	for range publishers {
		wg.Go(func() {
			for range each {
				b.Publish(Event{Data: "live"})
			}
		})
	}
	wg.Wait()
	cg.release()
	total := backlog + publishers*each
	checkConsecutive(t, j.waitData(t, total-10), 11, total)
	time.Sleep(5 * time.Millisecond) // a duplicate would arrive by now
	checkConsecutive(t, wireData(j.finish()), 11, total)
	if n := b.ReplayErrors(); n != 0 {
		t.Fatalf("ReplayErrors %d", n)
	}
}

// The same with the publishers running while the client catches up (a large
// live buffer: what is checked is the catch-up and the switch, and a Drop after
// the client is live stays lossy by contract).
func TestBrokerReplayCatchUpExactlyOnceWithPublishersRunning(t *testing.T) {
	const backlog, publishers, each = 300, 4, 300
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100000), SubscriberBuffer: 100000})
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
	j := join(t, b, "10", &delayStreamer{delay: 200 * time.Microsecond})
	wg.Wait()
	total := backlog + publishers*each
	checkConsecutive(t, j.waitData(t, total-10), 11, total)
	time.Sleep(5 * time.Millisecond)
	checkConsecutive(t, wireData(j.finish()), 11, total)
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
	st := &scriptStore{ReplayStore: NewRingBuffer(1000)}
	st.first = func() { b.Publish(Event{Data: "e2"}) } // recorded after Subscribe began reading: the drain must read again
	st.later = func(ctx context.Context, _ string) ([]Event, error) {
		close(entered)
		<-ctx.Done() // hangs until its context ends
		return nil, ctx.Err()
	}
	b = NewBroker(BrokerConfig{ReplayStore: st})
	for range 100 { // a first read of more than a short one: the drain reads again
		b.Publish(Event{Data: "e"})
	}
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
	n          atomic.Int32
	first      func()
	firstAfter func() // runs after the real read of the first call
	later      func(context.Context, string) ([]Event, error)
}

func (s *scriptStore) Since(ctx context.Context, id string) ([]Event, error) {
	if s.n.Add(1) == 1 {
		if s.first != nil {
			s.first()
		}
		evs, err := s.ReplayStore.Since(ctx, id)
		if s.firstAfter != nil {
			s.firstAfter()
		}
		return evs, err
	}
	return s.later(ctx, id)
}

// A store that fails during the catch-up ends the stream (the client reconnects
// from the last id it received and is caught up without a hole): the failure is
// counted, a partial result that came with the error is not delivered, and the
// events recorded while the catch-up was reading are not lost: the reconnect
// gets them from the store. A failed first read is a fresh start instead (see
// TestBrokerReplaySinceErrorIsAFreshStart).
func TestBrokerReplayCatchUpStoreErrorEndsTheStream(t *testing.T) {
	var b *Broker
	st := &scriptStore{ReplayStore: NewRingBuffer(1000)}
	st.firstAfter = func() { b.Publish(Event{Data: "during"}) } // recorded after the first read: the drain has to read again
	var failed atomic.Bool
	st.later = func(ctx context.Context, id string) ([]Event, error) {
		if failed.CompareAndSwap(false, true) { // the one read of the drain fails; the reconnect's work
			return []Event{{ID: "99", Data: "half"}}, errors.New("store down")
		}
		return st.ReplayStore.Since(ctx, id)
	}
	b = NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	for range 100 {
		b.Publish(Event{Data: "old"})
	}
	j := join(t, b, "0")
	<-j.client
	cctx := j.ctx
	select {
	case <-j.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream was not ended by a failed read during the catch-up")
	}
	if cctx.Err() == nil {
		t.Fatal("the client's context was not cancelled")
	}
	if n := b.ReplayErrors(); n != 1 {
		t.Fatalf("ReplayErrors %d, want 1", n)
	}
	got := rvIDs(j.wire())
	for i, id := range got {
		if id != i+1 {
			t.Fatalf("wire ids %v: a hole or a partial result", got)
		}
	}
	last := got[len(got)-1]
	// The reconnect (a real one: a fresh Client with the last id) gets the rest.
	r := join(t, b, strconv.Itoa(last))
	checkConsecutive(t, r.waitData(t, 101-last), last+1, 101)
}

// The fence. A pass that read the rest of the store and was short goes live under
// the publish lock, noting the id of the last recorded event; the store is then
// read, outside the lock, up to that id, and the queue has what follows it.

// fenceBroker is a Broker whose store is scripted, with 10 events recorded and a
// client that reconnects at 0: the first read returns the 10 (a short pass), and
// firstAfter records one more, so the subscriber goes live with a fence and reads
// the store a second time. The second read is later's.
func fenceBroker(t *testing.T, later func(*Broker, context.Context, string) ([]Event, error)) (*Broker, *scriptStore) {
	t.Helper()
	var b *Broker
	st := &scriptStore{ReplayStore: NewRingBuffer(1000)}
	st.firstAfter = func() { b.Publish(Event{Data: "fence"}) } // id 11, the fence
	st.later = func(ctx context.Context, id string) ([]Event, error) { return later(b, ctx, id) }
	b = NewBroker(BrokerConfig{ReplayStore: st})
	for range 10 {
		b.Publish(Event{Data: "old"})
	}
	return b, st
}

// Events recorded while the fence read is in flight are queued for the
// subscriber (it is live) and also returned by that read: the read is cut at the
// fence, so each arrives once, in order.
func TestBrokerReplayFenceReadCutsAtTheFence(t *testing.T) {
	b, st := fenceBroker(t, nil)
	st.later = func(ctx context.Context, id string) ([]Event, error) {
		for range 5 {
			b.Publish(Event{Data: "live"}) // ids 12..16: queued, and in what the read returns
		}
		return st.ReplayStore.Since(ctx, id)
	}
	defer b.Close()
	j := join(t, b, "0")
	checkConsecutive(t, j.waitData(t, 16), 1, 16)
	time.Sleep(5 * time.Millisecond)
	checkConsecutive(t, wireData(j.finish()), 1, 16)
}

// Close, a client that goes away and an unsubscribe during the fence read: the
// read is cancelled, nothing deadlocks, no goroutine is left.
func TestBrokerReplayFenceReadShutdown(t *testing.T) {
	for _, how := range []string{"close", "cancel", "unsubscribe"} {
		t.Run(how, func(t *testing.T) {
			before := runtime.NumGoroutine()
			entered := make(chan struct{})
			b, _ := fenceBroker(t, func(_ *Broker, ctx context.Context, _ string) ([]Event, error) {
				close(entered)
				<-ctx.Done() // the fence read hangs until its context ends
				return nil, ctx.Err()
			})
			j := join(t, b, "0")
			<-j.client
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the fence read did not start")
			}
			switch how {
			case "close":
				b.Close()
			case "cancel":
				j.cancelClient()
			case "unsubscribe":
				go j.finish()
			}
			done := make(chan struct{})
			go func() { j.finish(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler does not return while a fence read is in flight")
			}
			b.Close()
			goroutinesSettleTo(t, before)
		})
	}
}

// A store that fails during the fence read ends the stream, as a failed read
// before it does (the client reconnects and is caught up); a cursor that aged out
// during it is not a failure: the subscriber goes on with its queue.
func TestBrokerReplayFenceReadErrors(t *testing.T) {
	t.Run("error", func(t *testing.T) {
		b, _ := fenceBroker(t, func(*Broker, context.Context, string) ([]Event, error) {
			return nil, errors.New("store down")
		})
		defer b.Close()
		j := join(t, b, "0")
		select {
		case <-j.done:
		case <-time.After(5 * time.Second):
			t.Fatal("the stream was not ended")
		}
		if n := b.ReplayErrors(); n != 1 {
			t.Fatalf("ReplayErrors %d, want 1", n)
		}
		checkConsecutive(t, wireData(j.wire()), 1, 10) // no hole, nothing past it: the reconnect gets 11
	})
	t.Run("aged-out", func(t *testing.T) {
		b, _ := fenceBroker(t, func(*Broker, context.Context, string) ([]Event, error) {
			return nil, ErrLastIDUnknown
		})
		defer b.Close()
		j := join(t, b, "0")
		j.waitData(t, 10)
		waitLive(t, b, j)
		b.Publish(Event{Data: "after the fence"}) // id 12, from the queue
		got := j.waitData(t, 11)
		if got[10].ID != "12" || b.ReplayErrors() != 0 {
			t.Fatalf("got %v, ReplayErrors %d", ids(got), b.ReplayErrors())
		}
		j.finish()
	})
}

// pageCounter is a store that can limit a read, as the in-tree ones can, and
// records the largest read it was asked for and how many it served.
type pageCounter struct {
	ReplayStore
	inner   pagedStore
	reads   atomic.Int64
	maxRead atomic.Int64
}

func (p *pageCounter) sinceLimit(ctx context.Context, id string, limit int) (replayPage, error) {
	p.reads.Add(1)
	pg, err := p.inner.sinceLimit(ctx, id, limit)
	if n := int64(len(pg.events)); n > p.maxRead.Load() {
		p.maxRead.Store(n)
	}
	return pg, err
}

// A catch-up reads the store in pieces of at most replayPageSize events, however
// much it retains, and delivers every event once and in order.
func TestBrokerReplayCatchUpReadsInPieces(t *testing.T) {
	const backlog = 5000
	for name, mk := range map[string]func(*testing.T) ReplayStore{
		"ring": func(*testing.T) ReplayStore { return NewRingBuffer(backlog + 100) },
		"kv":   func(t *testing.T) ReplayStore { return newKVStoreT(t, backlog+100) },
	} {
		t.Run(name, func(t *testing.T) {
			inner := mk(t)
			st := &pageCounter{ReplayStore: inner, inner: inner.(pagedStore)}
			b := NewBroker(BrokerConfig{ReplayStore: st})
			defer b.Close()
			for range backlog {
				b.Publish(Event{Data: "old"})
			}
			j := join(t, b, "0")
			checkConsecutive(t, j.waitData(t, backlog), 1, backlog)
			if m := st.maxRead.Load(); m > replayPageSize {
				t.Fatalf("a read returned %d events, want at most %d", m, replayPageSize)
			}
			if r := st.reads.Load(); r < backlog/replayPageSize {
				t.Fatalf("%d reads for %d events: not in pieces", r, backlog)
			}
			time.Sleep(5 * time.Millisecond)
			checkConsecutive(t, wireData(j.finish()), 1, backlog)
		})
	}
}

// waitLive waits until the joiner's subscriber has gone live (is not catching up).
func waitLive(t *testing.T, b *Broker, j *joiner) {
	t.Helper()
	c := <-j.clientPeek()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.RLock()
		s := b.subscribers[c]
		b.mu.RUnlock()
		if s != nil && !s.rs.catchingUp.Load() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the subscriber did not go live")
		}
		time.Sleep(200 * time.Microsecond)
	}
}

// A client whose live writes are slow (1 ms each) behind publishers that record
// an event every 20 us, the default config (buffer 64): it keeps up during the
// catch-up (64 events a write), but live the Broker writes one event at a time,
// so under Drop it loses events once it is live, for good, as a Drop after the
// client is live does by contract. With BrokerPolicyClose the client is closed
// when its queue overflows, reconnects from the last id it received, is caught up
// from the store again, and in the end has every event once: the policy a store
// wants for such a client (or a SubscriberBuffer sized for the burst).
func TestBrokerReplaySlowLiveClientNeedsTheClosePolicy(t *testing.T) {
	run := func(t *testing.T, policy func(*Client, *PreparedEvent) BrokerPolicy) (all []int, total, reconnects int) {
		const backlog = 2000
		b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(1 << 20), OnSlowSubscriber: policy})
		defer b.Close()
		for range backlog {
			b.Publish(Event{Data: "old"})
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					b.Publish(Event{Data: "live"})
					time.Sleep(20 * time.Microsecond)
				}
			}
		})
		time.AfterFunc(300*time.Millisecond, func() { close(stop) })
		cursor := "1"
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			reconnects++
			j := join(t, b, cursor, &delayStreamer{delay: time.Millisecond})
			published := false
			var publishedAt time.Time
			for j.ctx.Err() == nil { // until the policy closes the client
				select {
				case <-stop:
					if !published {
						publishedAt = time.Now()
					}
					published = true
				default:
				}
				if published && time.Since(publishedAt) > 2*time.Second {
					break // under Drop the last events may have been lost for good
				}
				if g := rvIDs(j.wire()); published && len(g) > 0 && g[len(g)-1] == int(b.recorded.Load()) {
					break
				}
				time.Sleep(time.Millisecond)
			}
			got := rvIDs(j.finish())
			all = append(all, got...)
			if len(got) > 0 {
				cursor = strconv.Itoa(got[len(got)-1])
			}
			if published && (len(all) > 0 && all[len(all)-1] == int(b.recorded.Load()) || time.Since(publishedAt) > 2*time.Second) {
				break
			}
		}
		wg.Wait()
		return all, int(b.recorded.Load()), reconnects
	}
	holes := func(ids []int) (n int) {
		for i := 1; i < len(ids); i++ {
			if ids[i] != ids[i-1]+1 {
				n++
			}
		}
		return n
	}
	t.Run("close", func(t *testing.T) {
		all, total, reconnects := run(t, func(*Client, *PreparedEvent) BrokerPolicy { return BrokerPolicyClose })
		t.Logf("close: %d reconnects, %d events, %d holes, total %d", reconnects, len(all), holes(all), total)
		checkConsecutiveInts(t, all, 2, total)
	})
	t.Run("drop", func(t *testing.T) {
		all, total, reconnects := run(t, nil)
		// Not asserted: under Drop the loss after the switch to live depends on the timing.
		t.Logf("drop: %d reconnects, %d events of %d, %d holes (a Drop after the client is live stays lossy)", reconnects, len(all), total-1, holes(all))
	})
}
