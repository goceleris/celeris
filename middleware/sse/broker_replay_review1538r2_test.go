package sse

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A2: a store whose Since returns at most `page` events per call (nil error).
type pagingStore struct {
	ReplayStore
	page   int
	sinces atomic.Int64
}

func (p *pagingStore) Since(ctx context.Context, id string) ([]Event, error) {
	p.sinces.Add(1)
	evs, err := p.ReplayStore.Since(ctx, id)
	if len(evs) > p.page {
		evs = evs[:p.page]
	}
	return evs, err
}

// A store that pages its Since: with nothing published during the catch-up,
// the catch-up goes live after the first page (recorded == seen), a gap.
func TestR2PagedSinceGoesLiveAfterOnePage(t *testing.T) {
	st := &pagingStore{ReplayStore: NewRingBuffer(1000), page: 10}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	for range 100 {
		b.Publish(Event{Data: "e"})
	}
	j := join(t, b, "0")
	time.Sleep(30 * time.Millisecond)
	b.Publish(Event{Data: "live"})
	got := rvIDs2(j.finish())
	t.Logf("paged store (10 per Since): wire ids %v (Since called %d times)", got, st.sinces.Load())
	for i, id := range got {
		if id != i+1 {
			t.Fatalf("paged Since: hole after id %d (next %d): the catch-up went live after one page", i, id)
		}
	}
	// Completeness, not only no hole: all 100 recorded events and the live one,
	// once each, with no failure counted.
	if len(got) != 101 || b.ReplayErrors() != 0 {
		t.Fatalf("paged Since: %d events (want 101), ReplayErrors %d", len(got), b.ReplayErrors())
	}
}

// A1: sustained publishing and a client whose writes cost something: does the
// catch-up ever switch to live, and how many store reads does it make?
func TestR2CatchUpConvergesUnderSustainedPublishing(t *testing.T) {
	for _, rate := range []time.Duration{100 * time.Microsecond, 20 * time.Microsecond, 0} {
		t.Run(rate.String(), func(t *testing.T) { catchUpConverges(t, rate) })
	}
}

// catchUpStall1803 is how long the last id on the wire may stand still, with
// the subscriber still registered, before the catch-up counts as stalled;
// catchUpPoll1803 how often it is read; catchUpBound1803 the most the whole
// wait may take.
const (
	catchUpStall1803 = 5 * time.Second
	catchUpPoll1803  = 100 * time.Millisecond
	catchUpBound1803 = 3 * time.Minute
)

// tailID is the last event id on the wire, read from its newest chunks without
// copying it.
func (m *mockStreamer) tailID() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.chunks) - 1; i >= 0; i-- {
		if bytes.Contains(m.chunks[i], []byte("id: ")) {
			return lastWireID(string(m.chunks[i]))
		}
	}
	return 0
}

func catchUpConverges(t *testing.T, rate time.Duration) {
	const ring = 1 << 22
	st := &spyStore{ReplayStore: NewRingBuffer(ring)}
	b := NewBroker(BrokerConfig{ReplayStore: st, SubscriberBuffer: 1 << 16})
	for range 1000 {
		b.Publish(Event{Data: "old"})
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					// Never past half the ring: a cursor the ring has
					// overwritten goes live and loses what was overwritten, as
					// BrokerConfig.ReplayStore says, and this test is about a
					// catch-up whose store still holds everything.
					if b.recorded.Load() >= ring/2 {
						return
					}
					b.Publish(Event{Data: "x"})
					time.Sleep(rate)
				}
			}
		})
	}
	j := join(t, b, "500", &delayStreamer{delay: 50 * time.Microsecond})
	c := <-j.client
	start := time.Now()
	var live time.Duration
	for time.Since(start) < time.Second {
		b.mu.RLock()
		s := b.subscribers[c]
		b.mu.RUnlock()
		if s != nil && !s.rs.catchingUp.Load() {
			live = time.Since(start)
			break
		}
		time.Sleep(time.Millisecond)
	}
	sinces := st.sinces.Load()
	close(stop)
	wg.Wait()
	total := int(b.recorded.Load())
	// Wait until the wire carries the last recorded id, or until the broker has
	// removed the subscriber: a catch-up that cannot go live is closed by the
	// slow-subscriber policy and its wire ends short of total. Progress is
	// judged, not a total time: flat out the publishers record millions of
	// events, and how long their delivery takes says nothing about a stall. The
	// last id is read from the tail of the wire, without copying it: a copy of
	// the whole wire under the streamer's lock slows the stream being waited
	// for, more the longer it grows (celeris#1803).
	removed, stalled := false, false
	tail := j.ms.(interface{ tailID() int })
	began := time.Now()
	firstID := tail.tailID()
	lastID, lastMove := firstID, began
	for time.Since(began) < catchUpBound1803 {
		b.mu.RLock()
		removed = b.subscribers[c] == nil
		b.mu.RUnlock()
		if removed {
			break
		}
		id := tail.tailID()
		if id >= total {
			break
		}
		if id != lastID {
			lastID, lastMove = id, time.Now()
		} else if time.Since(lastMove) >= catchUpStall1803 {
			stalled = true
			break
		}
		time.Sleep(catchUpPoll1803)
	}
	waited := time.Since(began)
	if waited > 0 {
		t.Logf("rate %v: the wire moved from id %d to %d in %v (%.0f events/s)", rate, firstID, tail.tailID(), waited.Round(time.Millisecond), float64(tail.tailID()-firstID)/waited.Seconds())
	}
	if removed {
		// The policy removes the subscriber first, then counts it and cancels the
		// client's context: wait for both (up to 1 s) before reading them, and
		// read them before finish(), whose teardown cancels the context too.
		for wait := time.Now().Add(time.Second); (b.ClosedSubscribers() != 1 || c.Context().Err() == nil) && time.Now().Before(wait); {
			time.Sleep(time.Millisecond)
		}
	}
	closedSubscribers := b.ClosedSubscribers()
	clientDone := c.Context().Err() != nil
	got := rvIDs2(j.finish())
	b.Close()
	if len(got) == 0 || got[len(got)-1] != total {
		// The wire ends short of the last recorded id: that is only right if the
		// slow-subscriber policy closed this subscriber. A subscriber that is
		// still registered is a stall, not a policy close.
		if !removed && stalled {
			t.Fatalf("rate %v: the wire ends at id %d of %d, the subscriber is still registered and the id has not moved for %v: a stall, not a policy close", rate, lastIDOf(got), total, catchUpStall1803)
		}
		if !removed {
			t.Fatalf("rate %v: the wire ends at id %d of %d and the subscriber is still registered after %v: the catch-up did not finish in time", rate, lastIDOf(got), total, catchUpBound1803)
		}
		if closedSubscribers != 1 || !clientDone {
			t.Fatalf("rate %v: the wire ends at id %d of %d: ClosedSubscribers %d (want 1), client context done %v (want true)", rate, lastIDOf(got), total, closedSubscribers, clientDone)
		}
	}
	// The client had id 500: the first event it gets is 501, or the backlog
	// was skipped. The publishers stay inside the ring, so all of it is there.
	if len(got) > 0 && got[0] != 501 {
		t.Fatalf("rate %v: the first event on the wire is id %d, want 501", rate, got[0])
	}
	for i := 1; i < len(got); i++ {
		if got[i] != got[i-1]+1 {
			t.Fatalf("hole or duplicate at %d -> %d", got[i-1], got[i])
		}
	}
	t.Logf("rate %v: published %d; switched to live after %v (0 = never in 1 s); Since calls %d; received %d", rate, total, live, sinces, len(got))
	// A client that takes events faster than they are published switches after a
	// few reads. Flat out (rate 0) the publishers record more than this client
	// takes (a catch-up chunk of 64 per 50 us), so it stays in the catch-up and
	// reads the store: no switch is promised, and nothing may be lost.
	if rate > 0 && live == 0 {
		t.Errorf("the catch-up never switched to live in 1 s of sustained publishing (it read the store %d times)", sinces)
	}
	if rate > 0 && sinces > 200 {
		t.Errorf("the catch-up read the store %d times", sinces)
	}
}

// A3 (R2): a Since that fails in the middle of a catch-up ends the stream, so
// that the client's reconnect, from the last id it received, is caught up without
// a hole.
func TestR2SinceErrorMidCatchUpEndsTheStream(t *testing.T) {
	var calls atomic.Int64
	boom := errors.New("transient")
	st := &spyStore{ReplayStore: NewRingBuffer(1000)}
	st.sinceHook = func(string) ([]Event, error, bool) {
		if calls.Add(1) == 2 {
			return nil, boom, true
		}
		return nil, nil, false
	}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	for range 100 {
		b.Publish(Event{Data: "old"})
	}
	cg := newChunkGate(t, 0)
	j := join(t, b, "0", cg) // first read: 1..100 (Subscribe)
	<-j.client
	cctx := j.ctx
	<-cg.hit                         // writing 1..100
	b.Publish(Event{Data: "during"}) // id 101: skipped (catching up), in the store
	cg.release()                     // the second read fails: the stream ends
	select {
	case <-j.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream was not ended")
	}
	if cctx.Err() == nil {
		t.Fatal("the client's context was not cancelled")
	}
	got := rvIDs2(j.wire())
	for i, id := range got {
		if id != i+1 {
			t.Fatalf("wire %v has a hole", got)
		}
	}
	b.Publish(Event{Data: "after"}) // id 102
	r := join(t, b, strconv.Itoa(got[len(got)-1]))
	r.waitData(t, 102-got[len(got)-1])
	if rr := rvIDs2(r.finish()); rr[0] != got[len(got)-1]+1 || rr[len(rr)-1] != 102 {
		t.Fatalf("the reconnect got %v", rr)
	}
	t.Logf("wire ids 1..%d, ReplayErrors %d", got[len(got)-1], b.ReplayErrors())
}

// A5: PublishPrepared during a long catch-up goes into the queue, and with
// BrokerPolicyClose a full queue closes the catching-up client.
func TestR2PublishPreparedClosesACatchingUpClient(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(1000), SubscriberBuffer: 2,
		OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy { return BrokerPolicyClose }})
	defer b.Close()
	for range 200 {
		b.Publish(Event{Data: "old"})
	}
	cg := newChunkGate(t, 0)
	j := join(t, b, "0", cg)
	<-j.client
	cctx := j.ctx
	<-cg.hit
	pe := NewPreparedEvent(Event{Data: "notice"})
	for range 4 {
		b.PublishPrepared(pe)
	}
	cg.release()
	time.Sleep(50 * time.Millisecond)
	if cctx.Err() != nil {
		t.Errorf("4 PublishPrepared calls during a catch-up closed the catching-up client (the godoc: no policy applies to the catch-up)")
	}
	j.finish()
}

// Many catching-up subscribers at once (a restart's reconnect wave).
func TestR2ThunderingHerd(t *testing.T) {
	st := &spyStore{ReplayStore: NewRingBuffer(10000)}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	for range 10000 {
		b.Publish(Event{Data: "0123456789012345678901234567890123456789"})
	}
	var ms0, ms1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	const n = 300
	var js []*joiner
	t0 := time.Now()
	for i := range n {
		js = append(js, join(t, b, strconv.Itoa(1+i%50)))
	}
	runtime.ReadMemStats(&ms1)
	for _, j := range js {
		j.waitData(t, 9900)
	}
	el := time.Since(t0)
	for _, j := range js {
		j.finish()
	}
	b.Close()
	t.Logf("%d reconnects of ~9950 events each: %v; Since calls %d; TotalAlloc during subscribe %d MB", n, el, st.sinces.Load(), (ms1.TotalAlloc-ms0.TotalAlloc)>>20)
}

func rvIDs2(wire string) (out []int) {
	for _, e := range wireEvents(wire) {
		if e.Data == "" {
			continue
		}
		n, _ := strconv.Atoi(e.ID)
		out = append(out, n)
	}
	return out
}

// A client that stops reading during its catch-up holds no publisher.
func TestR2StuckCatchUpDoesNotBlockPublishers(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100000)})
	defer b.Close()
	for range 500 {
		b.Publish(Event{Data: "old"})
	}
	cg := newChunkGate(t, 0) // the first chunk of the catch-up blocks for good
	j := join(t, b, "0", cg)
	<-cg.hit
	t0 := time.Now()
	for range 20000 {
		b.Publish(Event{Data: "x"})
	}
	el := time.Since(t0)
	t.Logf("20000 publishes with a stuck catching-up client: %v", el)
	if el > 2*time.Second {
		t.Fatalf("publishers held by a stuck catch-up: %v", el)
	}
	cg.release()
	j.finish()
}

// Paced publishing at a fixed total rate; the client takes `wd` per write.
func TestR2CatchUpConvergencePaced(t *testing.T) {
	for _, rate := range []int{5000, 20000, 50000, 100000} {
		for _, wd := range []time.Duration{0, 50 * time.Microsecond} {
			t.Run(strconv.Itoa(rate)+"/"+wd.String(), func(t *testing.T) {
				st := &spyStore{ReplayStore: NewRingBuffer(1 << 21)}
				b := NewBroker(BrokerConfig{ReplayStore: st, SubscriberBuffer: 1 << 16})
				for range 1000 {
					b.Publish(Event{Data: "old"})
				}
				stop := make(chan struct{})
				var wg sync.WaitGroup
				gap := time.Second / time.Duration(rate)
				wg.Go(func() {
					next := time.Now()
					for {
						select {
						case <-stop:
							return
						default:
						}
						for time.Now().Before(next) {
						}
						b.Publish(Event{Data: "x"})
						next = next.Add(gap)
					}
				})
				var j *joiner
				if wd > 0 {
					j = join(t, b, "500", &delayStreamer{delay: wd})
				} else {
					j = join(t, b, "500")
				}
				c := <-j.client
				start := time.Now()
				var live time.Duration
				for time.Since(start) < time.Second {
					b.mu.RLock()
					s := b.subscribers[c]
					b.mu.RUnlock()
					if s != nil && !s.rs.catchingUp.Load() {
						live = time.Since(start)
						break
					}
					time.Sleep(200 * time.Microsecond)
				}
				pub := b.recorded.Load()
				sinces := st.sinces.Load()
				close(stop)
				wg.Wait()
				j.finish()
				b.Close()
				t.Logf("CONVERGE rate %d/s write %v: live after %v (0 = not in 1 s), Since calls %d, published %d", rate, wd, live.Round(time.Microsecond), sinces, pub)
				if rate <= 20000 && live == 0 {
					t.Errorf("a client taking 20k events a second live did not switch to live in 1 s at %d events a second (Since calls %d)", rate, sinces)
				}
			})
		}
	}
}

// lastWireID is the id of the last "id: " line on the wire, read from the tail
// (0 when there is none), so that a wait loop need not parse the whole stream.
func lastWireID(wire string) int {
	i := strings.LastIndex(wire, "id: ")
	if i < 0 {
		return 0
	}
	n := 0
	for _, ch := range wire[i+len("id: "):] {
		if ch < '0' || ch > '9' {
			break
		}
		n = n*10 + int(ch-'0')
	}
	return n
}

// lastIDOf is the last id of a parsed wire (0 when empty).
func lastIDOf(ids []int) int {
	if len(ids) == 0 {
		return 0
	}
	return ids[len(ids)-1]
}
