package sse

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/middleware/store"
)

func rvIDs(wire string) (out []int) {
	for _, e := range wireEvents(wire) {
		if e.Data == "" {
			continue
		}
		n, _ := strconv.Atoi(e.ID)
		out = append(out, n)
	}
	return out
}

// R1: BrokerPolicyClose with concurrent publishers. The godoc, SECURITY.md and
// decision 4 say Close loses nothing within retention: the client's last id is
// before the hole. Deterministic interleaving: publisher A's event 3 finds the
// queue full and its Close callback is parked (after pubMu is released);
// meanwhile the drain frees the queue and publisher B's event 4 is enqueued and
// written. The client's last id is then 4, past the hole at 3.
func TestReview1538ClosePolicyHoleUnderConcurrentPublishers(t *testing.T) {
	ring := NewRingBuffer(100)
	inCallback := make(chan struct{}, 1)
	release := make(chan struct{})
	var first atomic.Bool
	b := NewBroker(BrokerConfig{
		ReplayStore:      ring,
		SubscriberBuffer: 1,
		OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy {
			if first.CompareAndSwap(false, true) {
				inCallback <- struct{}{}
				<-release
			}
			return BrokerPolicyClose
		},
	})
	defer b.Close()
	cg := newChunkGate(t, 0) // the first Write blocks
	j := join(t, b, "", cg)
	b.Publish(Event{Data: "1"})
	<-cg.hit                    // drain holds event 1 at the gate
	b.Publish(Event{Data: "2"}) // fills the queue (buffer 1)
	pubA := make(chan struct{})
	go func() { b.Publish(Event{Data: "3"}); close(pubA) }() // queue full: callback parks
	<-inCallback
	cg.release() // the client reads again: writes 1, 2
	deadline := time.Now().Add(5 * time.Second)
	for len(rvIDs(cg.allData())) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("events 1,2 not written")
		}
		time.Sleep(time.Millisecond)
	}
	b.Publish(Event{Data: "4"}) // publisher B: must not overtake event 3, which is waiting for its policy
	time.Sleep(50 * time.Millisecond)
	close(release)
	<-pubA
	got := rvIDs(j.finish())
	t.Logf("wire ids %v", got)
	for i, id := range got {
		if id != i+1 {
			last := got[len(got)-1]
			missed, _ := ring.Since(context.Background(), strconv.Itoa(last))
			t.Fatalf("BrokerPolicyClose: wire ids %v have a hole; the reconnect from %d replays %d events, event %d is lost for good", got, last, len(missed), i+1)
		}
	}
}

// R1b: the same, unscripted: delay streamer, slow callback, 4 publishers.
func TestReview1538ClosePolicyHoleStress(t *testing.T) {
	ring := NewRingBuffer(10000)
	b := NewBroker(BrokerConfig{
		ReplayStore:      ring,
		SubscriberBuffer: 1,
		OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy {
			time.Sleep(20 * time.Millisecond)
			return BrokerPolicyClose
		},
	})
	defer b.Close()
	j := join(t, b, "", &delayStreamer{delay: 2 * time.Millisecond})
	c := <-j.client
	ctx := c.Context()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := 0; i < 200 && ctx.Err() == nil; i++ {
				b.Publish(Event{Data: "x"})
				time.Sleep(time.Duration(rand.IntN(1500)) * time.Microsecond)
			}
		})
	}
	wg.Wait()
	got := rvIDs(j.finish())
	for i, id := range got {
		if id != i+1 {
			t.Fatalf("BrokerPolicyClose left a hole at %d: wire ids %v", i+1, got)
		}
	}
}

// R2 (review D2), as settled: a reconnecting client is caught up from the store
// while the live publishes that arrive meanwhile are not queued for it (they
// are in the store), so with the DEFAULT config (buffer 64, Drop) a replay much
// longer than the buffer, with publishers running, loses nothing and repeats
// nothing. The replay takes no slot of the live queue and no policy applies to it.
func TestReview1538DefaultConfigReplayThenLiveHasNoGap(t *testing.T) {
	const backlog = 20000
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100000)})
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
				time.Sleep(100 * time.Microsecond) // far fewer per second than the client takes live
			}
		}
	})
	j := join(t, b, "1", &delayStreamer{delay: 100 * time.Microsecond}) // 320 chunks of 64, then live
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
	total := int(b.recorded.Load())
	c := <-j.client
	// Wait until the wire carries the last recorded id, or until the broker has
	// removed the subscriber: a catch-up that cannot go live (a slow runner, a slow
	// store read) is closed by the slow-subscriber policy and its wire ends short
	// of total. The wire is read by its tail, and parsed in full only when the
	// tail says it is complete; the wait is bounded by a deadline.
	removed := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		b.mu.RLock()
		removed = b.subscribers[c] == nil
		b.mu.RUnlock()
		if removed {
			break
		}
		if w := j.wire(); lastWireID(w) == total {
			if g := rvIDs(w); len(g) > 0 && g[len(g)-1] == total {
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	if removed {
		// The policy removes the subscriber first, then counts it and cancels the
		// client's context: wait for both (up to 1 s), and read them before
		// finish(), whose teardown cancels the context too.
		for wait := time.Now().Add(time.Second); (b.ClosedSubscribers() != 1 || c.Context().Err() == nil) && time.Now().Before(wait); {
			time.Sleep(time.Millisecond)
		}
	}
	closedSubscribers := b.ClosedSubscribers()
	clientDone := c.Context().Err() != nil
	got := rvIDs(j.finish())
	if len(got) == 0 || got[len(got)-1] != total {
		// The wire ends short of the last recorded id: that is only right if the
		// slow-subscriber policy closed this subscriber (#1749: a catch-up that
		// cannot go live goes to the policy, Close by default with a store). A
		// subscriber that is still registered is a stall, not a policy close.
		if !removed {
			t.Fatalf("the wire ends at id %d of %d and the subscriber is still registered after 10 s: a stall, not a policy close", lastIDOf(got), total)
		}
		if closedSubscribers != 1 || !clientDone {
			t.Fatalf("the wire ends at id %d of %d: ClosedSubscribers %d (want 1), client context done %v (want true)", lastIDOf(got), total, closedSubscribers, clientDone)
		}
		if len(got) == 0 {
			t.Fatalf("the subscriber was closed by the policy before it received any event (the replay from id 1 starts at id 2)")
		}
		// What arrived before the close is the replay from id 1 without a hole or
		// a duplicate: it starts at id 2 and counts up to the last id it reached.
		checkConsecutiveInts(t, got, 2, got[len(got)-1])
		return
	}
	checkConsecutiveInts(t, got, 2, total)
}

func checkConsecutiveInts(t *testing.T, got []int, first, last int) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("no events, want ids %d..%d", first, last)
	}
	for i, id := range got {
		if id != first+i {
			t.Fatalf("hole or duplicate at position %d: id %d, want %d (got %d events)", i, id, first+i, len(got))
		}
	}
	if got[len(got)-1] != last {
		t.Fatalf("last id %d, want %d", got[len(got)-1], last)
	}
}

// R3a (review D3), as documented in the ReplayStore godoc: the KV store skips an
// event whose blob is gone (expired by its TTL, or evicted) and returns the rest,
// with no error, so a replay can have a hole in the middle. The pin is on what
// the godoc says; an event that expired in the middle is not replayed.
func TestReview1538KVSinceSkipsAnExpiredEventAsDocumented(t *testing.T) {
	kv := store.NewMemoryKV()
	t.Cleanup(kv.Close)
	st, err := NewKVReplayStore(KVReplayStoreConfig{KV: kv, Prefix: "t:"})
	if err != nil {
		t.Fatal(err)
	}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	for range 5 {
		b.Publish(Event{Data: "e"})
	}
	_ = kv.Delete(context.Background(), "t:events/3") // aged out (TTL) or evicted
	j := join(t, b, "1")
	j.waitData(t, 3)
	got := rvIDs(j.finish())
	if fmt.Sprint(got) != "[2 4 5]" {
		t.Fatalf("replay from 1 is %v, want [2 4 5] (the expired event 3 is skipped)", got)
	}
}

// R3b (review D4): the KV store with a store.Counter KV and a TTL: the counter
// key must not get the TTL, or after an idle period longer than the TTL the ids
// restart at 1.
func TestReview1538KVCounterTTLRestartsIDs(t *testing.T) {
	kv := store.NewMemoryKV()
	t.Cleanup(kv.Close)
	st, err := NewKVReplayStore(KVReplayStoreConfig{KV: kv, Prefix: "t:", TTL: 30 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	j := join(t, b, "")
	for range 3 {
		b.Publish(Event{Data: "a"})
	}
	time.Sleep(60 * time.Millisecond)
	for range 3 {
		b.Publish(Event{Data: "b"})
	}
	j.waitData(t, 6)
	got := rvIDs(j.finish())
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("ids not increasing on one subscriber's stream: %v", got)
		}
	}
}

// R4: a stuck Append: reconnecting subscribers block in Subscribe on pubMu
// whatever their context says.
func TestReview1538StuckAppendPilesUpReconnects(t *testing.T) {
	before := runtime.NumGoroutine()
	release := make(chan struct{})
	st := &spyStore{ReplayStore: NewRingBuffer(10)}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	b.Publish(Event{Data: "old"})
	st.appendHook = func(Event) error { <-release; return nil }
	go b.Publish(Event{Data: "stuck"})
	for st.appends.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	const n = 50
	var done sync.WaitGroup
	for range n {
		ctx, _ := newSSEContext(t, withLastID("1"))
		cctx, cancel := context.WithCancel(context.Background())
		done.Go(func() {
			_ = New(Config{HeartbeatInterval: -1, Handler: func(c *Client) {
				go func() { <-cctx.Done(); _ = c.Close() }()
				defer b.Subscribe(c)()
				<-c.Context().Done()
			}})(ctx)
		})
		cancel()
	}
	time.Sleep(200 * time.Millisecond)
	stuck := runtime.NumGoroutine() - before
	t.Logf("goroutines above baseline with a stuck Append and %d cancelled reconnects: %d", n, stuck)
	close(release)
	done.Wait()
	b.Close()
	goroutinesSettleTo(t, before)
	if stuck >= n {
		t.Logf("NOTE: %d handlers stayed parked on the publish lock after their client closed", n)
	}
}

// R5: one client subscribed to two resumable Brokers: one Last-Event-ID for
// two id spaces.
func TestReview1538TwoResumableBrokersOneClientIsDocumented(t *testing.T) {
	a := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100)})
	bb := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100)})
	defer a.Close()
	defer bb.Close()
	for range 5 {
		a.Publish(Event{Data: "a"})
	}
	bb.Publish(Event{Data: "b"}) // the client's last event: id 1 (of bb)
	// Reconnect with Last-Event-ID 1, subscribing to both.
	ctx, ms := newSSEContext(t, withLastID("1"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = New(Config{HeartbeatInterval: -1, Handler: func(c *Client) {
			ua := a.Subscribe(c)
			ub := bb.Subscribe(c)
			time.Sleep(30 * time.Millisecond)
			ua()
			ub()
		}})(ctx)
	}()
	<-done
	// Documented (Subscribe, BrokerConfig.ReplayStore): a stream resumes from at
	// most one Broker with a store. Subscribed to two, one Last-Event-ID is read in
	// two id spaces, and each Broker replays from it.
	if got := rvIDs(ms.allData()); fmt.Sprint(got) != "[2 3 4 5]" {
		t.Fatalf("a stream subscribed to two resumable Brokers: wire ids %v, want [2 3 4 5] (Broker A reading B's id as its own)", got)
	}
}

// R6: the same Client subscribes, unsubscribes and subscribes again: the second
// Subscribe replays from the header id again.
func TestReview1538ResubscribeReplaysAgainIsDocumented(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100)})
	defer b.Close()
	for range 3 {
		b.Publish(Event{Data: "e"})
	}
	ctx, ms := newSSEContext(t, withLastID("1"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = New(Config{HeartbeatInterval: -1, Handler: func(c *Client) {
			u := b.Subscribe(c)
			time.Sleep(20 * time.Millisecond)
			u()
			u = b.Subscribe(c)
			time.Sleep(20 * time.Millisecond)
			u()
		}})(ctx)
	}()
	<-done
	got := rvIDs(ms.allData())
	// Documented (Subscribe): the second Subscribe of a stream replays again from
	// the Last-Event-ID of the request, so subscribe once per connection.
	if fmt.Sprint(got) != "[2 3 2 3]" {
		t.Fatalf("subscribe twice on one stream: wire ids %v, want [2 3 2 3]", got)
	}
}

// Ordering stress: N publishers x M events, subscribers joining at random
// points with random cursors (including 0, the tail, past the tail), a small
// ring that wraps; every subscriber must see a consecutive run that ends at the
// last id, starting at cursor+1 (or a fresh start when the cursor aged out).
//
// A client that falls more than the ring behind the publishers gets a gap by
// design (Broker.Subscribe), so the events go out in bursts smaller than the
// ring and every subscriber catches up before the next burst (celeris#1832).
func TestReview1538OrderingStress(t *testing.T) {
	for _, kind := range []string{"ring", "kv"} {
		t.Run(kind, func(t *testing.T) {
			const pubs, each, joiners, bursts = 6, 400, 12, 4
			var st ReplayStore
			ringSize := 1500
			if kind == "ring" {
				st = NewRingBuffer(ringSize)
			} else {
				st = newKVStoreT(t, 100000)
			}
			// The first read of each joiner (Subscribe's, made with the client's own
			// context; a drain reads with a context of its own) notes the store's
			// head before it and after it, and its error: a fresh start is checked
			// against the head at that read, not against what had been published
			// when the cursor was drawn.
			h := newHookPager(st)
			type firstRead struct {
				before, after int
				err           error
			}
			var readsMu sync.Mutex
			reads := map[context.Context]*firstRead{}
			var heads sync.Map // context -> head before the read in flight
			hp := &ctxHeadPager{hookPager: h, heads: &heads}
			h.after = func(_ int64, ctx context.Context, _ string, err error) {
				before, _ := heads.Load(ctx)
				readsMu.Lock()
				if _, seen := reads[ctx]; !seen {
					reads[ctx] = &firstRead{before: before.(int), after: storeHead(st), err: err}
				}
				readsMu.Unlock()
			}
			b := NewBroker(BrokerConfig{ReplayStore: hp, SubscriberBuffer: 100000})
			defer b.Close()
			var published atomic.Int64
			type jn struct {
				j      *joiner
				cursor int
				p      int
			}
			var js []jn
			waitFor := func(x jn, last int) {
				deadline := time.Now().Add(10 * time.Second)
				for {
					g := rvIDs(x.j.wire())
					if len(g) > 0 && g[len(g)-1] == last {
						return
					}
					if time.Now().After(deadline) {
						buf := make([]byte, 1<<20)
						n := runtime.Stack(buf, true)
						t.Fatalf("cursor %d (p %d): never got id %d; got %d events; wire %d bytes %q; replayErrors %d subs %d\n%s", x.cursor, x.p, last, len(g), len(x.j.wire()), x.j.wire()[:min(200, len(x.j.wire()))], b.ReplayErrors(), b.SubscriberCount(), buf[:n])
					}
					time.Sleep(time.Millisecond)
				}
			}
			total := 0 // the last id published
			for range bursts {
				total += pubs*each/bursts + 1 // with the "end" of this burst
				start := make(chan struct{})
				var wg sync.WaitGroup
				for range pubs {
					wg.Go(func() {
						<-start
						for range each / bursts {
							b.Publish(Event{Data: "x"})
							published.Add(1)
						}
					})
				}
				close(start)
				for range joiners / bursts {
					time.Sleep(time.Duration(rand.IntN(300)) * time.Microsecond)
					p := int(published.Load())
					cur := rand.IntN(p + 20) // may be past the tail
					// A cursor that the ring may still keep now and will not keep
					// at the end of this burst can be overtaken in the middle of
					// its catch-up, which is the gap by design: move it to the
					// oldest cursor that stays.
					if stays := total - ringSize; kind == "ring" && cur < stays && cur >= p-ringSize {
						cur = stays
					}
					js = append(js, jn{join(t, b, strconv.Itoa(cur)), cur, p})
				}
				wg.Wait()
				b.Publish(Event{Data: "end"}) // every joiner, also a fresh start after the last publish, gets this one
				published.Add(1)
				for _, x := range js {
					waitFor(x, total)
				}
			}
			for _, x := range js {
				got := rvIDs(x.j.finish())
				for i := 1; i < len(got); i++ {
					if got[i] != got[i-1]+1 {
						t.Fatalf("cursor %d: hole or duplicate at %d->%d", x.cursor, got[i-1], got[i])
					}
				}
				readsMu.Lock()
				fr := reads[x.j.ctx]
				readsMu.Unlock()
				if fr == nil {
					t.Fatalf("%s cursor %d: no first read recorded", kind, x.cursor)
				}
				switch {
				case fr.err == nil && got[0] == x.cursor+1: // resumed
				case errors.Is(fr.err, ErrLastIDUnknown) && got[0] >= fr.before &&
					(x.cursor > fr.before || // past the newest id at the read (an empty store included): live only
						(x.cursor == 0 && fr.before == 0) || // the empty store
						(kind == "ring" && x.cursor+1 < fr.after-ringSize+1)): // older than the oldest kept: live only
				default:
					t.Fatalf("%s cursor %d (published>=%d at join; store head %d..%d at the first read, err %v): first id %d", kind, x.cursor, x.p, fr.before, fr.after, fr.err, got[0])
				}
			}
		})
	}
}

// Reconnect at every cut point of a finished log, on a wrapped ring.
func TestReview1538EveryCutPoint(t *testing.T) {
	const size, total = 50, 130
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(size)})
	defer b.Close()
	for range total {
		b.Publish(Event{Data: "e"})
	}
	oldest := total - size + 1
	for cur := 0; cur <= total+2; cur++ {
		j := join(t, b, strconv.Itoa(cur))
		want := 0
		if cur+1 >= oldest && cur < total {
			want = total - cur
		}
		if want > 0 {
			j.waitData(t, want)
		} else {
			time.Sleep(2 * time.Millisecond)
		}
		got := rvIDs(j.finish())
		if len(got) != want {
			t.Fatalf("cursor %d: %d events, want %d (%v)", cur, len(got), want, got)
		}
		if want > 0 && (got[0] != cur+1 || got[len(got)-1] != total) {
			t.Fatalf("cursor %d: %v", cur, got)
		}
	}
}

// Goroutine leak: 10,000 publish / subscribe cycles, with and without a cursor.
func TestReview1538NoLeak10k(t *testing.T) {
	before := runtime.NumGoroutine()
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(256)})
	for i := range 10000 {
		ctx, _ := newSSEContext(t, withLastIDOpt(i)...)
		_ = New(Config{HeartbeatInterval: -1, Handler: func(c *Client) {
			u := b.Subscribe(c)
			b.Publish(Event{Data: "x"})
			u()
		}})(ctx)
	}
	b.Close()
	goroutinesSettleTo(t, before)
}

func withLastID(id string) celeristest.Option { return celeristest.WithHeader("last-event-id", id) }

func withLastIDOpt(i int) []celeristest.Option {
	if i%2 == 0 {
		return nil
	}
	return []celeristest.Option{withLastID(strconv.Itoa(i % 300))}
}

// Context cancel (the client goes away) while its replay is being written: the
// AfterFunc path stops the replay at the next chunk, no live event follows, and
// the handler returns.
func TestReview1538CancelDuringReplay(t *testing.T) {
	const events = 5 * replayChunk
	before := runtime.NumGoroutine()
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(events + 10), SubscriberBuffer: 8})
	for range events {
		b.Publish(Event{Data: "old"})
	}
	cg := newChunkGate(t, 1)
	j := join(t, b, "0", cg)
	c := <-j.client
	<-cg.hit
	c.cancel() // the client went away: its context ends (Close would wait for c.mu, held by the gated write)
	b.Publish(Event{Data: "live"})
	cg.release()
	select {
	case <-j.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not return after its client was cancelled mid-replay")
	}
	wire := cg.allData()
	if n := len(wireEvents(wire)); n > 2*replayChunk {
		t.Fatalf("%d replayed events written after the cancel", n)
	}
	if strings.Contains(wire, "live") {
		t.Fatal("a live event was written after a cancelled replay")
	}
	b.Close()
	goroutinesSettleTo(t, before)
}

// ctxHeadPager notes the store's head before each read, by the read's context,
// for TestReview1538OrderingStress.
type ctxHeadPager struct {
	*hookPager
	heads *sync.Map
}

func (p *ctxHeadPager) sinceLimit(ctx context.Context, id string, limit int) (replayPage, error) {
	if _, ok := p.heads.Load(ctx); !ok {
		p.heads.Store(ctx, storeHead(p.ReplayStore))
	}
	return p.hookPager.sinceLimit(ctx, id, limit)
}
