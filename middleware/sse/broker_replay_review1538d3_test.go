package sse

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/middleware/store"
)

// d3Store is a store of your own (no sinceLimit): its Since is fn over the
// inner store's full Since. After capCalls Since calls it returns an error, so
// that a spinning catch-up ends instead of filling memory.
type d3Store struct {
	ReplayStore
	fn       func(lastID string, all []Event) []Event
	hook     func(call int64)
	calls    atomic.Int64
	capCalls int64
}

var errD3Cap = errors.New("d3: Since call cap reached (the catch-up was spinning)")

func (d *d3Store) Since(ctx context.Context, lastID string) ([]Event, error) {
	n := d.calls.Add(1)
	if d.capCalls > 0 && n > d.capCalls {
		return nil, errD3Cap
	}
	if d.hook != nil {
		d.hook(n)
	}
	all, err := d.ReplayStore.Since(ctx, lastID)
	if err != nil {
		return nil, err
	}
	if d.fn == nil {
		return all, nil
	}
	return d.fn(lastID, all), nil
}

func firstN(p int) func(string, []Event) []Event {
	return func(_ string, all []Event) []Event {
		if len(all) > p {
			return all[:p]
		}
		return all
	}
}

func d3Run(t *testing.T, st *d3Store, n int, settle time.Duration) (got []int, closed bool) {
	t.Helper()
	b := NewBroker(BrokerConfig{ReplayStore: st, SubscriberBuffer: 4096})
	defer b.Close()
	for range n {
		b.Publish(Event{Data: "e"})
	}
	j := join(t, b, "0")
	time.Sleep(settle)
	b.Publish(Event{Data: "live"})
	time.Sleep(30 * time.Millisecond)
	select {
	case <-j.done:
		closed = true
	default:
	}
	got = rvIDs(j.finish())
	t.Logf("n=%d: %d events on the wire, closed %v, ReplayErrors %d, Since calls %d", n, len(got), closed, b.ReplayErrors(), st.calls.Load())
	return got, closed
}

func d3Want(n int) []int {
	w := make([]int, n)
	for i := range w {
		w[i] = i + 1
	}
	return w
}

// (1a) Correct paging stores at every shape of the last page.
func TestD3PagedShapes(t *testing.T) {
	for _, c := range []struct{ n, p int }{{100, 10}, {105, 10}, {100, 1}, {100, 99}, {100, 100}, {300, 64}, {300, 65}, {300, 63}, {1000, 256}, {1000, 257}} {
		t.Run(strconv.Itoa(c.n)+"/"+strconv.Itoa(c.p), func(t *testing.T) {
			st := &d3Store{ReplayStore: NewRingBuffer(5000), fn: firstN(c.p), capCalls: 10000}
			got, closed := d3Run(t, st, c.n, 50*time.Millisecond)
			if closed || !slices.Equal(got, d3Want(c.n+1)) {
				t.Fatalf("want 1..%d once each and the stream open; got %d events (closed %v), first diff at %d", c.n+1, len(got), closed, firstDiff(got, d3Want(c.n+1)))
			}
		})
	}
}

func firstDiff(a, b []int) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// (1b) The fence falls in the middle of a page: on the second Since call (in
// readToFence, live already) 20 more events are published, so a later page
// runs past the fence and has to be cut at it.
func TestD3FenceInsideAPage(t *testing.T) {
	var b *Broker
	var once sync.Once
	st := &d3Store{ReplayStore: NewRingBuffer(5000), fn: firstN(7), capCalls: 10000}
	st.hook = func(call int64) {
		if call == 2 {
			once.Do(func() {
				for range 20 {
					b.Publish(Event{Data: "during"})
				}
			})
		}
	}
	b = NewBroker(BrokerConfig{ReplayStore: st, SubscriberBuffer: 4096})
	defer b.Close()
	for range 100 {
		b.Publish(Event{Data: "e"})
	}
	j := join(t, b, "0")
	time.Sleep(50 * time.Millisecond)
	got := rvIDs(j.finish())
	t.Logf("%d events, ReplayErrors %d, Since calls %d", len(got), b.ReplayErrors(), st.calls.Load())
	if !slices.Equal(got, d3Want(120)) {
		t.Fatalf("want 1..120 once each, got %d events, first diff at index %d", len(got), firstDiff(got, d3Want(120)))
	}
}

// (1c) An empty page before the fence: the store has nothing after 50 (it lost
// 51..100). The stream ends and is counted, so that no hole is written.
func TestD3EmptyPageBeforeFence(t *testing.T) {
	st := &d3Store{ReplayStore: NewRingBuffer(5000), capCalls: 10000}
	st.fn = func(lastID string, all []Event) []Event {
		var out []Event
		for _, e := range all {
			if n, _ := strconv.Atoi(e.ID); n <= 50 {
				out = append(out, e)
			}
		}
		return firstN(10)("", out)
	}
	got, closed := d3Run(t, st, 100, 50*time.Millisecond)
	// Documented (ReplayStore): an empty read before the fence, after the
	// catch-up has written events, is a store that does not hold what it
	// recorded: the stream ends (counted), and the client reconnects from 50.
	// Going on with the queue would skip 51..100 for good.
	if !closed || !slices.Equal(got, d3Want(50)) {
		t.Fatalf("an empty read before the fence: wire %v ... (closed %v), want 1..50 and the stream ended", got[max(0, len(got)-3):], closed)
	}
}

// (1d) A store that returns the same page whatever lastID (no progress): does
// the catch-up end the stream, or spin, writing the page again and again?
func TestD3SamePageRepeatedly(t *testing.T) {
	st := &d3Store{ReplayStore: NewRingBuffer(5000), capCalls: 2000}
	st.fn = func(_ string, _ []Event) []Event {
		evs := make([]Event, 10)
		for i := range evs {
			evs[i] = Event{ID: strconv.Itoa(i + 1), Data: "e"}
		}
		return evs
	}
	got, closed := d3Run(t, st, 100, 200*time.Millisecond)
	// A read that does not move past the cursor is a failed read: the stream ends
	// after the first page, once, instead of writing the page for ever.
	if !closed || st.calls.Load() > 3 || len(got) != 10 {
		t.Errorf("no-progress store: %d Since calls, %d events written (event 1 written %d times), closed %v: want the stream ended after 10 events", st.calls.Load(), len(got), count(got, 1), closed)
	}
}

func count(s []int, v int) (n int) {
	for _, x := range s {
		if x == v {
			n++
		}
	}
	return n
}

// (1e) An inclusive store (Since returns the event at lastID too), page 1:
// the page's last id is the cursor itself: no progress.
func TestD3InclusivePageOfOne(t *testing.T) {
	inner := NewRingBuffer(5000)
	st := &d3Store{ReplayStore: inner, capCalls: 2000}
	st.fn = func(lastID string, all []Event) []Event {
		if lastID == "" || lastID == "0" {
			return firstN(1)("", all)
		}
		n, _ := strconv.Atoi(lastID)
		return []Event{{ID: lastID, Data: "e" + strconv.Itoa(n)}}
	}
	got, closed := d3Run(t, st, 100, 200*time.Millisecond)
	if !closed || st.calls.Load() > 3 || len(got) != 1 {
		t.Errorf("inclusive store with page 1: %d Since calls, %d events written (id 1 x%d), closed %v: want the stream ended after the one event", st.calls.Load(), len(got), count(got, 1), closed)
	}
}

// A store whose Since includes lastID, with a page of 10: the client already has
// that event, so it is not written again, and every event arrives once.
func TestD3InclusivePageOfTen(t *testing.T) {
	st := &d3Store{ReplayStore: NewRingBuffer(5000), capCalls: 10000}
	st.fn = func(lastID string, all []Event) []Event {
		n, _ := strconv.Atoi(lastID)
		if n < 1 {
			return firstN(10)("", all)
		}
		inclusive := append([]Event{{ID: lastID, Data: "e"}}, all...) // all is strictly after lastID
		return firstN(10)("", inclusive)
	}
	got, closed := d3Run(t, st, 100, 100*time.Millisecond)
	if closed || !slices.Equal(got, d3Want(101)) {
		t.Fatalf("inclusive store: %d events (closed %v), first diff at %d: want 1..101 once each", len(got), closed, firstDiff(got, d3Want(101)))
	}
}

// (1g) A paging store of your own under concurrent publishers (the fence race),
// page 10 and page 100 (>= one chunk, so the pre-fence loop also reads again).
func TestD3UserPagerFenceRace(t *testing.T) {
	for _, p := range []int{10, 100} {
		t.Run(strconv.Itoa(p), func(t *testing.T) {
			st := &d3Store{ReplayStore: NewRingBuffer(1 << 20), fn: firstN(p)}
			b := NewBroker(BrokerConfig{ReplayStore: st, SubscriberBuffer: 1 << 18})
			defer b.Close()
			for range 1500 {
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
							if rand.IntN(32) == 0 {
								time.Sleep(time.Duration(rand.IntN(200)) * time.Microsecond)
							}
						}
					}
				})
			}
			type jn struct {
				j   *joiner
				cur int
			}
			var js []jn
			for range 8 {
				cur := max(0, int(b.recorded.Load())-rand.IntN(600))
				js = append(js, jn{join(t, b, strconv.Itoa(cur)), cur})
				time.Sleep(time.Duration(rand.IntN(500)) * time.Microsecond)
			}
			time.Sleep(20 * time.Millisecond)
			close(stop)
			wg.Wait()
			b.Publish(Event{Data: "end"})
			total := int(b.recorded.Load())
			for _, x := range js {
				deadline := time.Now().Add(30 * time.Second)
				for {
					if g := rvIDs(x.j.wire()); len(g) > 0 && g[len(g)-1] == total {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("cursor %d never reached %d (ReplayErrors %d)", x.cur, total, b.ReplayErrors())
					}
					time.Sleep(time.Millisecond)
				}
				got := rvIDs(x.j.finish())
				checkConsecutiveInts(t, got, x.cur+1, total)
			}
		})
	}
}

// A KV reader in flight whose page straddles the eviction boundary: the index
// drops ids 1..25 while a reader that took 21..100 from it is reading. The records
// are deleted one eviction late, so it gets all 80.
type d3BlockKV struct {
	store.KV
	gate     chan struct{}
	entered  chan struct{}
	armed    atomic.Bool
	deletes  atomic.Int64
	blockKey string
}

func (k *d3BlockKV) Get(ctx context.Context, key string) ([]byte, error) {
	if key == k.blockKey && k.armed.CompareAndSwap(true, false) {
		close(k.entered)
		<-k.gate
	}
	return k.KV.Get(ctx, key)
}

func (k *d3BlockKV) Delete(ctx context.Context, key string) error {
	k.deletes.Add(1)
	return k.KV.Delete(ctx, key)
}

func TestD3KVEvictionUnderAReaderInFlight(t *testing.T) {
	mem := store.NewMemoryKV()
	t.Cleanup(mem.Close)
	kv := &d3BlockKV{KV: mem, gate: make(chan struct{}), entered: make(chan struct{}), blockKey: "t:events/21"}
	st, err := NewKVReplayStore(KVReplayStoreConfig{KV: kv, Prefix: "t:", MaxIndex: 100})
	if err != nil {
		t.Fatal(err)
	}
	ks := st.(*kvStore)
	for range 100 {
		if _, err := st.Append(context.Background(), Event{Data: "e"}); err != nil {
			t.Fatal(err)
		}
	}
	kv.armed.Store(true)
	type res struct {
		pg  replayPage
		err error
	}
	done := make(chan res, 1)
	go func() {
		pg, err := ks.sinceLimit(context.Background(), "20", 256) // snapshot 21..100
		done <- res{pg, err}
	}()
	<-kv.entered
	// Append 101: the index drops 1..25 and the store deletes their records.
	if _, err := st.Append(context.Background(), Event{Data: "e"}); err != nil {
		t.Fatal(err)
	}
	// The dropped records are deleted one eviction late: nothing is deleted yet.
	time.Sleep(20 * time.Millisecond)
	if n := kv.deletes.Load(); n != 0 {
		t.Fatalf("%d records deleted at the eviction that dropped them, want 0 (deleted at the next one)", n)
	}
	close(kv.gate)
	r := <-done
	var got []int
	for _, e := range r.pg.events {
		n, _ := strconv.Atoi(e.ID)
		got = append(got, n)
	}
	next, nerr := ks.sinceLimit(context.Background(), r.pg.last, 256)
	t.Logf("in-flight page from 20: %d events, first %v, last id %s, err %v; next page from %s: %d events, err %v; deletes %d",
		len(got), got[:min(3, len(got))], r.pg.last, r.err, r.pg.last, len(next.events), nerr, kv.deletes.Load())
	if len(got) != 80 || got[0] != 21 {
		t.Errorf("a reader that took 21..100 from the index before the drop got %d events (first %v): the records it was reading were deleted under it", len(got), got[:min(1, len(got))])
	}
}
