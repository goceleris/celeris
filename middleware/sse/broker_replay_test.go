package sse

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/testhooks"
	"github.com/goceleris/celeris/middleware/store"
)

// --- helpers ---

// wireEvents parses the events on a stream's wire: the id and the data of each
// block that has either.
func wireEvents(wire string) []Event {
	var out []Event
	for block := range strings.SplitSeq(wire, "\n\n") {
		var e Event
		for line := range strings.SplitSeq(block, "\n") {
			if v, ok := strings.CutPrefix(line, "id: "); ok {
				e.ID = v
			}
			if v, ok := strings.CutPrefix(line, "data: "); ok {
				e.Data = v
			}
		}
		if e.ID != "" || e.Data != "" {
			out = append(out, e)
		}
	}
	return out
}

// joiner is a client whose handler subscribes to a Broker and waits.
type joiner struct {
	ms      interface{ allData() string }
	client  chan *Client
	started chan struct{}
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
	ctx     context.Context // the client's context (valid after the client is received)
	cancel  context.CancelFunc
}

// clientPeek returns the client without consuming it from j.client.
func (j *joiner) clientPeek() <-chan *Client {
	ch := make(chan *Client, 1)
	go func() { c := <-j.client; j.client <- c; ch <- c }()
	return ch
}

// cancelClient ends the client's context, as a peer that goes away does.
func (j *joiner) cancelClient() { j.cancel() }

func (j *joiner) wire() string { return j.ms.allData() }

// finish ends the handler (the unsubscribe joins the drain) and returns the wire.
func (j *joiner) finish() string {
	j.once.Do(func() { close(j.stop) })
	<-j.done
	return j.ms.allData()
}

// waitData waits until the wire has n events with data, and returns them.
func (j *joiner) waitData(t *testing.T, n int) []Event {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var got []Event
		for _, e := range wireEvents(j.wire()) {
			if e.Data != "" {
				got = append(got, e)
			}
		}
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("after 10 s the wire has %d events, want %d (last ids %v)", len(got), n, ids(got[max(0, len(got)-8):]))
		}
		time.Sleep(time.Millisecond)
	}
}

// join starts a handler that subscribes to b with the given Last-Event-ID
// (none when empty), on a stream of the given streamer (a mock when nil).
func join(t *testing.T, b *Broker, lastID string, rw ...stream.ResponseWriter) *joiner {
	t.Helper()
	var opts []celeristest.Option
	if lastID != "" {
		opts = append(opts, celeristest.WithHeader("last-event-id", lastID))
	}
	ctx, ms := newSSEContext(t, opts...)
	var wire interface{ allData() string } = ms
	if len(rw) > 0 {
		testhooks.Stream(ctx).ResponseWriter = rw[0]
		wire = rw[0].(interface{ allData() string })
	}
	j := &joiner{ms: wire, client: make(chan *Client, 1), started: make(chan struct{}), stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(j.done)
		_ = New(Config{HeartbeatInterval: -1, Handler: func(c *Client) {
			j.ctx, j.cancel = c.Context(), c.cancel
			j.client <- c
			unsub := b.Subscribe(c)
			close(j.started)
			select {
			case <-j.stop:
			case <-c.Context().Done():
			}
			unsub()
		}})(ctx)
	}()
	<-j.started
	t.Cleanup(func() { j.finish() })
	return j
}

// spyStore wraps a store and counts or changes its calls.
type spyStore struct {
	ReplayStore
	appends atomic.Int64
	sinces  atomic.Int64

	appendHook func(Event) error // runs first in Append; its error is returned
	sinceHook  func(string) ([]Event, error, bool)
}

func (s *spyStore) Append(ctx context.Context, e Event) (string, error) {
	s.appends.Add(1)
	if s.appendHook != nil {
		if err := s.appendHook(e); err != nil {
			return "", err
		}
	}
	return s.ReplayStore.Append(ctx, e)
}

func (s *spyStore) Since(ctx context.Context, id string) ([]Event, error) {
	s.sinces.Add(1)
	if s.sinceHook != nil {
		if evs, err, handled := s.sinceHook(id); handled {
			return evs, err
		}
	}
	return s.ReplayStore.Since(ctx, id)
}

func checkConsecutive(t *testing.T, got []Event, first, last int) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("no events, want ids %d..%d", first, last)
	}
	for i, e := range got {
		n, err := strconv.Atoi(e.ID)
		if err != nil || n != first+i {
			t.Fatalf("event %d has id %q, want %d (gap, duplicate or reorder); ids so far: %v", i, e.ID, first+i, ids(got[:i+1]))
		}
	}
	if n, _ := strconv.Atoi(got[len(got)-1].ID); n != last {
		t.Fatalf("last id %s, want %d", got[len(got)-1].ID, last)
	}
}

func ids(evs []Event) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.ID
	}
	return out
}

// --- ids and resume ---

// A Broker with a store assigns the ids, and a subscriber that reconnects with
// the last id it saw gets what it missed, then the live events.
func TestBrokerReplayResumes(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100)})
	defer b.Close()
	first := join(t, b, "")
	for i := 1; i <= 5; i++ {
		b.Publish(Event{ID: "caller-" + strconv.Itoa(i), Data: "m" + strconv.Itoa(i)})
	}
	got := first.waitData(t, 5)
	checkConsecutive(t, got, 1, 5) // the store's ids replaced the caller's
	if got[0].Data != "m1" {
		t.Fatalf("first event %+v", got[0])
	}
	first.finish()

	again := join(t, b, "2")
	b.Publish(Event{Data: "m6"})
	got = again.waitData(t, 4)
	checkConsecutive(t, got, 3, 6)
	if got[0].Data != "m3" || got[3].Data != "m6" {
		t.Fatalf("replay then live: %+v", got)
	}
	again.finish()
}

// Ids are assigned in delivery order, under the publish lock: several publishers
// and subscribers that join mid-stream see consecutive ids, no gap and none
// twice. Run with -race -count 30.
func TestBrokerReplayNoGapNoDuplicateUnderConcurrentPublish(t *testing.T) {
	const publishers, each, base = 4, 300, 20
	for range 3 {
		b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(100000), SubscriberBuffer: 100000})
		for range base {
			b.Publish(Event{Data: "old"})
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range publishers {
			wg.Go(func() {
				<-start
				for i := range each {
					b.Publish(Event{Data: strconv.Itoa(i)})
				}
			})
		}
		close(start)
		// Subscribers join while the publishers run, at different cursors.
		var joined []*joiner
		cursors := []int{10, 0, base, 10}
		for _, cur := range cursors {
			joined = append(joined, join(t, b, strconv.Itoa(cur)))
			runtime.Gosched()
		}
		wg.Wait()
		total := base + publishers*each
		for k, j := range joined {
			got := j.waitData(t, total-cursors[k])
			checkConsecutive(t, got, cursors[k]+1, total)
			j.finish()
		}
		b.Close()
	}
}

// A subscriber that joins with no Last-Event-ID gets live events only, and a
// recorded event is in the log once however many subscribers there are.
func TestBrokerReplayFreshSubscriberGetsLiveOnly(t *testing.T) {
	st := &spyStore{ReplayStore: NewRingBuffer(10)}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	b.Publish(Event{Data: "before"})
	a, c := join(t, b, ""), join(t, b, "")
	b.Publish(Event{Data: "after"})
	for _, j := range []*joiner{a, c} {
		got := j.waitData(t, 1)
		if len(got) != 1 || got[0].Data != "after" || got[0].ID != "2" {
			t.Fatalf("got %+v, want only the live event with id 2", got)
		}
	}
	if st.sinces.Load() != 0 {
		t.Fatalf("Since called %d times for subscribers without a Last-Event-ID", st.sinces.Load())
	}
	if st.appends.Load() != 2 {
		t.Fatalf("Append called %d times for 2 events and 2 subscribers, want 2", st.appends.Load())
	}
	a.finish()
	c.finish()
}

// N clients relay one feed through the Broker: the log holds each event once,
// and a reconnect replays each once (the handler-level store of v1.5.x held N
// copies, with N ids, and replayed each N times).
func TestBrokerReplayNClientsOneFeedLogsEachEventOnce(t *testing.T) {
	const clients, events = 5, 4
	ring := NewRingBuffer(100)
	st := &spyStore{ReplayStore: ring}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	var js []*joiner
	for range clients {
		js = append(js, join(t, b, ""))
	}
	for i := range events {
		b.Publish(Event{Data: "feed-" + strconv.Itoa(i)})
	}
	for _, j := range js {
		checkConsecutive(t, j.waitData(t, events), 1, events)
		j.finish()
	}
	if n := st.appends.Load(); n != events {
		t.Fatalf("the store was appended to %d times for %d events and %d clients", n, events, clients)
	}
	logged, err := ring.Since(context.Background(), "0")
	if err != nil || len(logged) != events {
		t.Fatalf("the log holds %d events (%v), want %d", len(logged), err, events)
	}
	again := join(t, b, "0")
	got := again.waitData(t, events)
	time.Sleep(20 * time.Millisecond) // a duplicate would arrive by now
	if all := again.finish(); len(wireEvents(all)) != events {
		t.Fatalf("a reconnect from 0 got %d events, want %d once each: %q", len(wireEvents(all)), events, all)
	}
	checkConsecutive(t, got, 1, events)
}

// A client's own Send is on its own stream only: it is in no log, a client that
// reconnects with a Last-Event-ID (even 0) never receives another client's Send,
// and a Send without an id carries none, so the stream's ids are the Broker's.
// This is the privacy and id-space case of the handler-level store of v1.5.x
// (one log for the route: another client's events came back on a replay).
func TestBrokerReplayPerClientSendIsNeverRecorded(t *testing.T) {
	ring := NewRingBuffer(10)
	st := &spyStore{ReplayStore: ring}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()

	one := join(t, b, "")
	c1 := <-one.client
	b.Publish(Event{Data: "public"})
	one.waitData(t, 1) // the drain wrote it: the Send below comes after it on the wire
	if err := c1.Send(Event{Data: "private-for-1"}); err != nil {
		t.Fatal(err)
	}
	one.waitData(t, 2)
	b.Publish(Event{Data: "public-2"})
	got := one.waitData(t, 3)
	if got[0].ID != "1" || got[1].Data != "private-for-1" || got[1].ID != "" || got[2].ID != "2" {
		t.Fatalf("client 1 got %+v: want ids 1, none for its own Send, 2", got)
	}
	if st.appends.Load() != 2 {
		t.Fatalf("Append called %d times, want 2 (the two Publish calls, not the Send)", st.appends.Load())
	}

	two := join(t, b, "0")
	got = two.waitData(t, 2)
	time.Sleep(20 * time.Millisecond)
	wire := two.finish()
	if strings.Contains(wire, "private") {
		t.Fatalf("client 2 received client 1's per-client event on a replay from 0: %q", wire)
	}
	if len(wireEvents(wire)) != 2 || got[0].Data != "public" || got[1].Data != "public-2" {
		t.Fatalf("client 2 got %q, want the two broker events", wire)
	}
	one.finish()
}

// A mixed handler has one id space, the Broker's. A per-client Send with no id
// leaves the browser's Last-Event-ID on the last broker event, so a reconnect
// resumes from there; the per-client event is not replayed. A Send that sets an
// id puts it on the wire as given (this is documented, not rewritten).
func TestBrokerReplayMixedHandlerIDSpace(t *testing.T) {
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(10)})
	defer b.Close()
	j := join(t, b, "")
	c := <-j.client
	b.Publish(Event{Data: "b1"})
	j.waitData(t, 1) // the drain wrote it: the Sends below come after it on the wire
	_ = c.Send(Event{Data: "own"})
	_ = c.Send(Event{ID: "mine", Data: "own-with-id"})
	b.Publish(Event{Data: "b2"})
	got := j.waitData(t, 4)
	want := []Event{{ID: "1", Data: "b1"}, {Data: "own"}, {ID: "mine", Data: "own-with-id"}, {ID: "2", Data: "b2"}}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d is %+v, want %+v", i, got[i], want[i])
		}
	}
	// A client whose last id was "mine" resumes from an id the store does not know: a fresh start.
	r := join(t, b, "mine")
	b.Publish(Event{Data: "b3"})
	got = r.waitData(t, 1)
	if len(got) != 1 || got[0].Data != "b3" {
		t.Fatalf("a foreign Last-Event-ID is a fresh start, got %+v", got)
	}
	r.finish()
	j.finish()
}

// Without a store a Last-Event-ID is ignored by the Broker, and Publish adds no id.
func TestBrokerWithoutStoreIgnoresLastEventID(t *testing.T) {
	b := NewBroker(BrokerConfig{})
	defer b.Close()
	j := join(t, b, "5")
	b.Publish(Event{Data: "x"})
	b.Publish(Event{ID: "mine", Data: "y"})
	got := j.waitData(t, 2)
	if got[0] != (Event{Data: "x"}) || got[1] != (Event{ID: "mine", Data: "y"}) {
		t.Fatalf("got %+v", got)
	}
	j.finish()
	if b.ReplayErrors() != 0 {
		t.Fatalf("ReplayErrors %d without a store", b.ReplayErrors())
	}
}

// --- unknown ids, on both stores ---

func newKVStoreT(t *testing.T, maxIndex int) ReplayStore {
	t.Helper()
	kv := store.NewMemoryKV()
	t.Cleanup(kv.Close)
	s, err := NewKVReplayStore(KVReplayStoreConfig{KV: kv, Prefix: "t:", MaxIndex: maxIndex})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// An id the store cannot place (aged out, never recorded, non-numeric, a
// number past the log) is a fresh start: live events only, no error counted. An
// empty id is no Last-Event-ID at all.
func TestBrokerReplayUnknownIDIsAFreshStart(t *testing.T) {
	stores := map[string]func(*testing.T) ReplayStore{
		"ring": func(*testing.T) ReplayStore { return NewRingBuffer(4) },
		"kv":   func(t *testing.T) ReplayStore { return newKVStoreT(t, 4) },
	}
	for name, mk := range stores {
		for _, id := range []string{"1", "abc", "-1", "1.5", "99999999999999999999", "b7", ""} {
			t.Run(name+"/"+fmt.Sprintf("%q", id), func(t *testing.T) {
				b := NewBroker(BrokerConfig{ReplayStore: mk(t)})
				defer b.Close()
				for range 10 { // 10 events through a log that keeps 4 (ring) or indexes 4 (kv)
					b.Publish(Event{Data: "old"})
				}
				j := join(t, b, id)
				b.Publish(Event{Data: "live"})
				got := j.waitData(t, 1)
				time.Sleep(10 * time.Millisecond)
				if all := wireEvents(j.finish()); len(all) != 1 || all[0].Data != "live" || all[0].ID != "11" {
					t.Fatalf("got %+v, want only the live event, id 11", all)
				}
				_ = got
				if n := b.ReplayErrors(); n != 0 {
					t.Fatalf("ReplayErrors %d for an unknown id", n)
				}
			})
		}
	}
}

// A cursor at the tail, and one past it (a number the store has not reached),
// replay nothing and are not errors; a cursor still inside retention replays.
func TestBrokerReplayCursorEdges(t *testing.T) {
	for name, mk := range map[string]func(*testing.T) ReplayStore{
		"ring": func(*testing.T) ReplayStore { return NewRingBuffer(8) },
		"kv":   func(t *testing.T) ReplayStore { return newKVStoreT(t, 8) },
	} {
		t.Run(name, func(t *testing.T) {
			b := NewBroker(BrokerConfig{ReplayStore: mk(t)})
			defer b.Close()
			for range 5 {
				b.Publish(Event{Data: "e"})
			}
			for cursor, want := range map[string]int{"0": 5, "3": 2, "5": 0, "6": 0, "50": 0} {
				j := join(t, b, cursor)
				time.Sleep(10 * time.Millisecond)
				if got := len(wireEvents(j.finish())); got != want {
					t.Errorf("cursor %s replayed %d events, want %d", cursor, got, want)
				}
			}
		})
	}
}

// --- a store that fails ---

// An Append that fails does not drop the event: it goes out live, with no id (so
// the client's cursor stays on the last recorded event), the failure is
// counted, and the next successful Append carries on from the store's last id.
func TestBrokerReplayAppendErrorDeliversLiveUnrecorded(t *testing.T) {
	boom := errors.New("store down")
	var down atomic.Bool
	st := &spyStore{ReplayStore: NewRingBuffer(10), appendHook: func(Event) error {
		if down.Load() {
			return boom
		}
		return nil
	}}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	j := join(t, b, "")
	b.Publish(Event{Data: "a"})
	down.Store(true)
	pe := b.Publish(Event{ID: "caller", Data: "b"})
	if strings.Contains(string(pe.bytes), "id:") {
		t.Fatalf("an unrecorded event carries an id: %q", pe.bytes)
	}
	down.Store(false)
	b.Publish(Event{Data: "c"})
	got := j.waitData(t, 3)
	if got[0].ID != "1" || got[1].ID != "" || got[1].Data != "b" || got[2].ID != "2" {
		t.Fatalf("got %+v, want ids 1, none, 2", got)
	}
	if n := b.ReplayErrors(); n != 1 {
		t.Fatalf("ReplayErrors %d, want 1", n)
	}
	// The failed event is not in the log: a reconnect from 0 replays a and c only.
	r := join(t, b, "0")
	r.waitData(t, 2)
	time.Sleep(10 * time.Millisecond)
	if all := wireEvents(r.finish()); len(all) != 2 || all[0].Data != "a" || all[1].Data != "c" {
		t.Fatalf("replay %+v, want a and c", all)
	}
	j.finish()
}

// A Since that fails with an error other than ErrLastIDUnknown ends the stream
// (celeris#1595's rule for a store that cannot say what the client missed): the
// client's context ends, nothing is subscribed, a partial result that came with
// the error is not written, a live event published after it does not reach the
// client, and the failure is counted. ErrLastIDUnknown from a custom store, plain
// or wrapped, is a fresh start (live events only) and is not counted.
func TestBrokerReplaySinceErrorEndsTheStream(t *testing.T) {
	boom := errors.New("store down")
	st := &spyStore{ReplayStore: NewRingBuffer(10)}
	st.sinceHook = func(id string) ([]Event, error, bool) {
		switch id {
		case "partial":
			return []Event{{ID: "1", Data: "half"}}, boom, true
		case "unknown":
			return nil, ErrLastIDUnknown, true
		case "wrapped":
			return nil, fmt.Errorf("lookup: %w", ErrLastIDUnknown), true
		}
		return nil, nil, false
	}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	b.Publish(Event{Data: "old"})

	j := join(t, b, "partial")
	select {
	case <-j.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("partial: the stream did not end after the store failed")
	}
	if n := b.SubscriberCount(); n != 0 {
		t.Fatalf("partial: %d subscribers after a failed read, want 0", n)
	}
	b.Publish(Event{Data: "live-partial"})
	if all := wireEvents(j.finish()); len(all) != 0 {
		t.Fatalf("partial: got %+v, want nothing after the failed read", all)
	}

	for _, id := range []string{"unknown", "wrapped"} {
		j := join(t, b, id)
		b.Publish(Event{Data: "live-" + id})
		j.waitData(t, 1)
		if all := wireEvents(j.finish()); len(all) != 1 || all[0].Data != "live-"+id {
			t.Fatalf("%s: got %+v, want the live event only", id, all)
		}
	}
	if n := b.ReplayErrors(); n != 1 {
		t.Fatalf("ReplayErrors %d, want 1 (only the failure that is not ErrLastIDUnknown)", n)
	}
}

// A client that is gone before Since returns is not a store failure.
func TestBrokerReplaySinceCancelledClientIsNotCounted(t *testing.T) {
	st := &spyStore{ReplayStore: NewRingBuffer(10)}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	b.Publish(Event{Data: "old"})
	ctx, _ := newSSEContext(t, celeristest.WithHeader("last-event-id", "0"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = New(Config{HeartbeatInterval: -1, Handler: func(c *Client) {
			c.cancel() // the client goes away
			st.sinceHook = func(string) ([]Event, error, bool) { return nil, c.Context().Err(), true }
			b.Subscribe(c)()
		}})(ctx)
	}()
	<-done
	if n := b.ReplayErrors(); n != 0 {
		t.Fatalf("ReplayErrors %d for a cancelled client", n)
	}
}

// A store that panics in Append does not leave the publish lock held.
func TestBrokerReplayAppendPanicReleasesTheLock(t *testing.T) {
	var panicNext atomic.Bool
	st := &spyStore{ReplayStore: NewRingBuffer(10), appendHook: func(Event) error {
		if panicNext.CompareAndSwap(true, false) {
			panic("store bug")
		}
		return nil
	}}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	panicNext.Store(true)
	func() {
		defer func() { _ = recover() }()
		b.Publish(Event{Data: "x"})
	}()
	done := make(chan struct{})
	go func() { b.Publish(Event{Data: "y"}); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Publish blocks after a store panic: the publish lock was not released")
	}
}

// --- PublishPrepared ---

// PublishPrepared is delivered live and never recorded: its bytes, id included,
// are shared by every broadcast.
func TestBrokerReplayPublishPreparedIsNotRecorded(t *testing.T) {
	st := &spyStore{ReplayStore: NewRingBuffer(10)}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	j := join(t, b, "")
	b.Publish(Event{Data: "recorded"})
	b.PublishPrepared(NewPreparedEvent(Event{Data: "prepared"}))
	b.Publish(Event{Data: "recorded-2"})
	got := j.waitData(t, 3)
	if got[0].ID != "1" || got[1] != (Event{Data: "prepared"}) || got[2].ID != "2" {
		t.Fatalf("got %+v", got)
	}
	if st.appends.Load() != 2 {
		t.Fatalf("Append called %d times, want 2", st.appends.Load())
	}
	r := join(t, b, "0")
	r.waitData(t, 2)
	time.Sleep(10 * time.Millisecond)
	if all := wireEvents(r.finish()); len(all) != 2 || strings.Contains(fmt.Sprint(all), "prepared") {
		t.Fatalf("a replay holds %+v: the prepared event must not be in it", all)
	}
	j.finish()
}

// --- shutdown ---

func goroutinesSettleTo(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > want {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines %d, want at most %d:\n%s", runtime.NumGoroutine(), want, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// chunkGate is a streamer whose Write blocks on gate from its (after+1)th call.
type chunkGate struct {
	mockStreamer
	after  int
	gate   chan struct{}
	writes atomic.Int64
	hit    chan struct{}
	once   sync.Once
	open   sync.Once
}

// release lets every blocked and later Write through.
func (g *chunkGate) release() { g.open.Do(func() { close(g.gate) }) }

func (g *chunkGate) Write(s *stream.Stream, data []byte) error {
	n := int(g.writes.Add(1))
	if n > g.after {
		g.once.Do(func() { close(g.hit) })
		<-g.gate
	}
	return g.mockStreamer.Write(s, data)
}

func newChunkGate(t *testing.T, after int) *chunkGate {
	g := &chunkGate{after: after, gate: make(chan struct{}), hit: make(chan struct{})}
	t.Cleanup(g.release) // runs before the joiner's cleanup, which waits for the handler
	return g
}

// The handler of a subscriber that returns while its replay is still being
// written does not wait for the whole replay: the drain stops at the next
// chunk, and what follows the gap, the live events, is not written.
func TestBrokerReplayUnsubscribeMidReplayStopsTheReplay(t *testing.T) {
	const events = 5 * replayChunk
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(events + 10), SubscriberBuffer: 8})
	defer b.Close()
	for range events {
		b.Publish(Event{Data: "old"})
	}
	// Writes: 1 = the stream headers' flush is not a Write; the first chunk goes
	// through, the second blocks.
	cg := newChunkGate(t, 1)
	j := join(t, b, "0", cg)
	<-cg.hit
	b.Publish(Event{Data: "live"}) // queued behind the replay
	unsubbed := make(chan struct{})
	go func() { j.finish(); close(unsubbed) }()
	select {
	case <-unsubbed:
		t.Fatal("the handler returned before the blocked write was released")
	case <-time.After(30 * time.Millisecond):
	}
	cg.release()
	select {
	case <-unsubbed:
	case <-time.After(5 * time.Second):
		t.Fatal("the unsubscribe waits for the whole replay")
	}
	wire := cg.allData()
	if n := len(wireEvents(wire)); n > 2*replayChunk {
		t.Fatalf("%d replayed events were written after the unsubscribe, want at most 2 chunks (%d)", n, 2*replayChunk)
	}
	if strings.Contains(wire, "live") {
		t.Fatalf("a live event was written behind an abandoned replay")
	}
}

// Closing the Broker while a subscriber is still being sent its replay, and
// while publishers run, does not deadlock and leaves no goroutine.
func TestBrokerReplayCloseWhileReplayingAndPublishing(t *testing.T) {
	before := runtime.NumGoroutine()
	b := NewBroker(BrokerConfig{ReplayStore: NewRingBuffer(1000), SubscriberBuffer: 8})
	for range 500 {
		b.Publish(Event{Data: "old"})
	}
	cg := newChunkGate(t, 0)
	j := join(t, b, "0", cg)
	<-cg.hit // the drain is writing the first chunk of the replay
	var wg sync.WaitGroup
	stop := make(chan struct{})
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
	time.Sleep(10 * time.Millisecond)
	closed := make(chan struct{})
	go func() { b.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocks while a subscriber is replaying and publishers run")
	}
	close(stop)
	wg.Wait()
	cg.release()
	done := make(chan struct{})
	go func() { j.finish(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the subscriber's handler does not return after Close")
	}
	goroutinesSettleTo(t, before)
	// Publish and Subscribe after Close are no-ops and record nothing.
	st := &spyStore{ReplayStore: NewRingBuffer(4)}
	b2 := NewBroker(BrokerConfig{ReplayStore: st})
	b2.Close()
	b2.Publish(Event{Data: "late"})
	if st.appends.Load() != 0 {
		t.Fatalf("a closed Broker recorded an event")
	}
	late := join(t, b2, "0")
	late.finish()
	if st.sinces.Load() != 0 {
		t.Fatalf("a closed Broker read the log for a new subscriber")
	}
}

// Subscribing the same client twice does not read the log a second time.
func TestBrokerReplaySubscribeTwiceReadsTheLogOnce(t *testing.T) {
	st := &spyStore{ReplayStore: NewRingBuffer(10)}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	b.Publish(Event{Data: "old"})
	j := join(t, b, "0")
	c := <-j.client
	if st.sinces.Load() != 1 {
		t.Fatalf("Since %d times after the first Subscribe", st.sinces.Load())
	}
	b.Subscribe(c)()
	if st.sinces.Load() != 1 || b.SubscriberCount() != 1 {
		t.Fatalf("a second Subscribe read the log (Since %d) or changed the subscribers (%d)", st.sinces.Load(), b.SubscriberCount())
	}
	j.finish()
}

// --- a slow store, and the slow-subscriber policy ---

// Publishers serialise on the publish lock and the store: with an Append that
// takes d, the Broker publishes at most 1/d events a second, however many
// publishers there are. Close, Subscribe without a Last-Event-ID and the
// subscriber count do not wait for it.
func TestBrokerReplaySlowAppendSerialisesPublishers(t *testing.T) {
	const delay = 5 * time.Millisecond
	const publishers, each = 8, 6
	inAppend := make(chan struct{}, 1)
	st := &spyStore{ReplayStore: NewRingBuffer(1000), appendHook: func(Event) error {
		select {
		case inAppend <- struct{}{}:
		default:
		}
		time.Sleep(delay)
		return nil
	}}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	start := time.Now()
	var wg sync.WaitGroup
	for range publishers {
		wg.Go(func() {
			for range each {
				b.Publish(Event{Data: "x"})
			}
		})
	}
	<-inAppend
	// While publishers queue on the lock: these do not take it.
	t0 := time.Now()
	fresh := join(t, b, "")
	_ = b.SubscriberCount()
	if d := time.Since(t0); d > 2*delay*time.Duration(publishers) {
		t.Errorf("Subscribe without a Last-Event-ID took %v behind a slow Append", d)
	}
	fresh.finish()
	wg.Wait()
	elapsed := time.Since(start)
	n := publishers * each
	t.Logf("SLOWSTORE %d publishers x %d events, Append %v: %v total, %.0f events/s (ceiling %.0f/s)", publishers, each, delay, elapsed.Round(time.Millisecond), float64(n)/elapsed.Seconds(), 1/delay.Seconds())
	if need := time.Duration(n) * delay; elapsed < need {
		t.Fatalf("%d publishes of a %v Append took %v, less than the %v that serialising them needs", n, delay, elapsed, need)
	}

	// Close is not held by an Append in flight.
	release := make(chan struct{})
	st.appendHook = func(Event) error { <-release; return nil }
	go b.Publish(Event{Data: "stuck"})
	deadline := time.Now().Add(5 * time.Second)
	for st.appends.Load() < int64(n)+1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	closed := make(chan struct{})
	go func() { b.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for a store that has not returned")
	}
	close(release)
}

// A subscriber's reads of the store are made outside the publish lock: with a
// Since that takes 60 ms (the first one, in Subscribe, and one more in the
// catch-up), 8 publishers publish as fast as without it. A publisher waits for a
// store call only if it is an Append (see the slow Append test).
func TestBrokerReplaySlowSinceDoesNotHoldPublishers(t *testing.T) {
	const delay = 60 * time.Millisecond
	const publishers = 8
	st := &spyStore{ReplayStore: NewRingBuffer(100000)}
	b := NewBroker(BrokerConfig{ReplayStore: st})
	defer b.Close()
	b.Publish(Event{Data: "old"})

	// publishFor runs the publishers for d and returns how many events they published.
	publishFor := func(d time.Duration) int64 {
		var n atomic.Int64
		stop := time.Now().Add(d)
		var wg sync.WaitGroup
		for range publishers {
			wg.Go(func() {
				for time.Now().Before(stop) {
					b.Publish(Event{Data: "x"})
					n.Add(1)
				}
			})
		}
		wg.Wait()
		return n.Load()
	}
	inSince := make(chan struct{})
	var inSinceOnce sync.Once
	st.sinceHook = func(string) ([]Event, error, bool) {
		inSinceOnce.Do(func() { close(inSince) })
		time.Sleep(delay)
		return nil, nil, false
	}
	joined := make(chan *joiner, 1)
	// The publishers run for 3 windows of the same length: one in the middle
	// of the Since, the others around it as the control (the machine is shared,
	// so the control is taken on both sides).
	before := publishFor(delay)
	go func() { joined <- join(t, b, "0") }()
	<-inSince
	during := publishFor(delay)
	after := publishFor(delay)
	t.Logf("SLOWSINCE %d publishers, windows of %v: %d events before, %d during a Since of %v, %d after", publishers, delay, before, during, delay, after)
	if during < min(before, after)/2 {
		t.Fatalf("publishers did less than half as much during a slow Since: %d against %d and %d", during, before, after)
	}
	(<-joined).finish()
}

// The slow-subscriber callback runs after the publish lock is released, so a
// slow callback does not hold the other publishers: a second publisher records
// its event and enqueues it while the first publisher's callback is parked.
func TestBrokerReplaySlowSubscriberCallbackDoesNotHoldThePublishLock(t *testing.T) {
	inCallback := make(chan struct{}, 1)
	release := make(chan struct{})
	st := &spyStore{ReplayStore: NewRingBuffer(100)}
	b := NewBroker(BrokerConfig{
		ReplayStore:      st,
		SubscriberBuffer: 1,
		OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy {
			select {
			case inCallback <- struct{}{}:
			default:
			}
			<-release
			return BrokerPolicyDrop
		},
	})
	defer b.Close()
	slow, releaseSlow, cleanup, gate := startSlowClient(t)
	defer cleanup()
	unsub := b.Subscribe(slow)
	b.Publish(Event{Data: "1"})
	<-gate.writeReachedOnce     // the drain holds event 1 at the gate
	b.Publish(Event{Data: "2"}) // fills the queue
	pub3 := make(chan struct{})
	go func() { b.Publish(Event{Data: "3"}); close(pub3) }() // the queue is full: its callback parks
	<-inCallback
	go b.Publish(Event{Data: "4"})
	deadline := time.Now().Add(5 * time.Second)
	for st.appends.Load() < 4 {
		if time.Now().After(deadline) {
			t.Fatal("a publisher is held by a parked OnSlowSubscriber callback: its event was not recorded")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	<-pub3
	releaseSlow()
	unsub()
}

// With a store, BrokerPolicyDrop loses an event for a slow subscriber for good
// (the next event it receives moves its cursor past it), and
// BrokerPolicyClose is the recoverable one: the client reconnects with the last
// id it saw, which is before the event it missed, and the replay brings it.
func TestBrokerReplayPolicyDropLosesAndCloseRecovers(t *testing.T) {
	const burst = 6
	newBroker := func(policy BrokerPolicy) (*Broker, ReplayStore) {
		ring := NewRingBuffer(100)
		return NewBroker(BrokerConfig{
			ReplayStore:      ring,
			SubscriberBuffer: 1,
			OnSlowSubscriber: func(*Client, *PreparedEvent) BrokerPolicy { return policy },
		}), ring
	}
	idsOf := func(wire string) (out []int) {
		for _, e := range wireEvents(wire) {
			n, _ := strconv.Atoi(e.ID)
			out = append(out, n)
		}
		return out
	}

	t.Run("drop", func(t *testing.T) {
		b, ring := newBroker(BrokerPolicyDrop)
		defer b.Close()
		j := join(t, b, "", &delayStreamer{delay: 30 * time.Millisecond})
		for range burst { // faster than the client's 30 ms writes: some do not fit
			b.Publish(Event{Data: "x"})
		}
		time.Sleep(300 * time.Millisecond) // the client has taken what was queued
		b.Publish(Event{Data: "after"})
		j.waitData(t, 2)
		got := idsOf(j.finish())
		if got[len(got)-1] != burst+1 {
			t.Fatalf("ids %v: the last event is not id %d", got, burst+1)
		}
		if len(got) >= burst+1 {
			t.Skipf("nothing was dropped on this run: ids %v", got)
		}
		// Its cursor is past the hole, so a reconnect replays none of what it missed.
		missed, err := ring.Since(context.Background(), strconv.Itoa(burst+1))
		if err != nil || len(missed) != 0 {
			t.Fatalf("replay from the last id: %v, %v", missed, err)
		}
		t.Logf("drop: the client received ids %v of 1..%d; the others are lost to it", got, burst+1)
	})

	t.Run("close", func(t *testing.T) {
		b, ring := newBroker(BrokerPolicyClose)
		defer b.Close()
		j := join(t, b, "", &delayStreamer{delay: 30 * time.Millisecond})
		<-j.client
		clientCtx := j.ctx // the client goes back to its pool when the handler returns
		for range burst {
			b.Publish(Event{Data: "x"})
		}
		deadline := time.Now().Add(5 * time.Second)
		for clientCtx.Err() == nil {
			if time.Now().After(deadline) {
				t.Fatal("BrokerPolicyClose did not close the slow client")
			}
			time.Sleep(time.Millisecond)
		}
		got := idsOf(j.finish())
		for i, id := range got {
			if id != i+1 {
				t.Fatalf("received ids %v, want a prefix 1..n with no hole", got)
			}
		}
		last := len(got)
		missed, err := ring.Since(context.Background(), strconv.Itoa(last))
		if err != nil || len(missed) != burst-last {
			t.Fatalf("replay from id %d: %d events, %v; want the %d it missed", last, len(missed), err, burst-last)
		}
		r := join(t, b, strconv.Itoa(last))
		r.waitData(t, burst-last)
		checkConsecutive(t, r.waitData(t, burst-last), last+1, burst)
		r.finish()
	})
}
