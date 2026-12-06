package sse

import (
	"context"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type r3PagingStore struct {
	ReplayStore // an interface: the in-tree store's sinceLimit is hidden
	page        int
	sinces      atomic.Int64
}

func (p *r3PagingStore) Since(ctx context.Context, id string) ([]Event, error) {
	p.sinces.Add(1)
	evs, err := p.ReplayStore.Since(ctx, id)
	if len(evs) > p.page {
		evs = evs[:p.page]
	}
	return evs, err
}

// The ReplayStore godoc (this head): "A store may return fewer events than it
// holds (a page), if the events it returns are the first ones after lastID, in
// order: the Broker reads on from the last of them." A store of your own that
// pages: the client must get every event and stay connected.
func TestR3UserPagedStoreIsReadOn(t *testing.T) {
	st := &r3PagingStore{ReplayStore: NewRingBuffer(1000), page: 10}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	for range 100 {
		b.Publish(Event{Data: "e"})
	}
	j := join(t, b, "0")
	time.Sleep(50 * time.Millisecond)
	b.Publish(Event{Data: "live"})
	time.Sleep(20 * time.Millisecond)
	closed := false
	select {
	case <-j.done: // the handler returned on its own: the stream was ended
		closed = true
	default:
	}
	got := rvIDs3(j.finish())
	t.Logf("wire %d events (last %v), client closed %v, ReplayErrors %d, Since calls %d", len(got), got[len(got)-1:], closed, b.ReplayErrors(), st.sinces.Load())
	if closed || len(got) != 101 || b.ReplayErrors() != 0 {
		t.Fatalf("a store that pages (allowed by the ReplayStore godoc) got the stream ended after %d events (closed %v, ReplayErrors %d)", len(got), closed, b.ReplayErrors())
	}
}

// The fence at and around page boundaries (256) and chunk boundaries (64), with
// a live event after: exactly 1..n+1.
func TestR3FenceAtPageBoundaries(t *testing.T) {
	for _, n := range []int{1, 63, 64, 65, 255, 256, 257, 511, 512, 513, 1000} {
		for _, kind := range []string{"ring", "kv"} {
			t.Run(kind+"/"+strconv.Itoa(n), func(t *testing.T) {
				st := NewRingBuffer(5000)
				if kind == "kv" {
					st = newKVStoreT(t, 100000)
				}
				b := NewBroker(BrokerConfig{ReplayStore: st})
				defer b.Close()
				for range n {
					b.Publish(Event{Data: "e"})
				}
				j := join(t, b, "0")
				waitLive(t, b, j)
				b.Publish(Event{Data: "live"})
				got := j.waitData(t, n+1)
				time.Sleep(5 * time.Millisecond)
				checkConsecutive(t, got, 1, n+1)
				if all := rvIDs3(j.finish()); len(all) != n+1 {
					t.Fatalf("%d events, want %d", len(all), n+1)
				}
			})
		}
	}
}

// The fence race: joiners whose catch-up flips while 4 publishers run flat out,
// at cursors spread over several pages, on a ring and a KV store. Each must
// receive cursor+1..last exactly once, in order.
func TestR3FenceRace(t *testing.T) {
	for _, kind := range []string{"ring", "kv"} {
		t.Run(kind, func(t *testing.T) {
			st := NewRingBuffer(1 << 20)
			if kind == "kv" {
				st = newKVStoreT(t, 1<<20)
			}
			b := NewBroker(BrokerConfig{ReplayStore: st, SubscriberBuffer: 1 << 18})
			defer b.Close()
			for range 2000 {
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
							b.Publish(Event{Data: "x"})
							if rand.IntN(64) == 0 {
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
			for range 16 {
				head := int(b.recorded.Load())
				cur := max(0, head-rand.IntN(900))
				js = append(js, jn{join(t, b, strconv.Itoa(cur)), cur})
				time.Sleep(time.Duration(rand.IntN(500)) * time.Microsecond)
			}
			time.Sleep(20 * time.Millisecond)
			close(stop)
			wg.Wait()
			b.Publish(Event{Data: "end"})
			total := int(b.recorded.Load())
			for _, x := range js {
				deadline := time.Now().Add(20 * time.Second)
				for {
					if g := rvIDs3(x.j.wire()); len(g) > 0 && g[len(g)-1] == total {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("cursor %d never reached %d", x.cur, total)
					}
					time.Sleep(time.Millisecond)
				}
				got := rvIDs3(x.j.finish())
				if got[0] != x.cur+1 {
					t.Fatalf("cursor %d: first %d", x.cur, got[0])
				}
				for i := 1; i < len(got); i++ {
					if got[i] != got[i-1]+1 {
						t.Fatalf("cursor %d: %d -> %d (hole, duplicate or reorder at the fence)", x.cur, got[i-1], got[i])
					}
				}
			}
		})
	}
}

// A ring that wraps over the cursor between two pages: documented as "goes live
// from where it is" (not counted, stream not ended).
func TestR3RingWrapsBetweenPages(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(600), SubscriberBuffer: 4096})
	defer b.Close()
	for range 600 {
		b.Publish(Event{Data: "old"})
	}
	cg := newChunkGate(t, 1) // the second chunk (of the first page) blocks
	j := join(t, b, "0")
	_ = j
	j2 := join(t, b, "0", cg)
	<-cg.hit
	for range 700 { // the ring moves past the cursor (<= 256) while the drain is held
		b.Publish(Event{Data: "new"})
	}
	cg.release()
	time.Sleep(30 * time.Millisecond)
	b.Publish(Event{Data: "after"})
	time.Sleep(30 * time.Millisecond)
	got := rvIDs3(j2.finish())
	t.Logf("wrapped between pages: %d events, first %v last %v, ReplayErrors %d", len(got), got[:1], got[len(got)-1:], b.ReplayErrors())
	if got[len(got)-1] != 1301 {
		t.Fatalf("did not go live after the cursor aged out: last %d", got[len(got)-1])
	}
}

func rvIDs3(wire string) (out []int) {
	for _, e := range wireEvents(wire) {
		if e.Data == "" {
			continue
		}
		n, _ := strconv.Atoi(e.ID)
		out = append(out, n)
	}
	return out
}
