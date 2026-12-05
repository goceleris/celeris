package sse

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
)

// BrokerPolicy controls what happens to a slow subscriber whose
// per-subscriber queue is full at [Broker.Publish] time. Values mirror
// websocket.HubPolicy and [ClientPolicy] — same verbs, same semantics.
type BrokerPolicy uint8

const (
	// BrokerPolicyDrop silently discards the PreparedEvent for the slow
	// subscriber. Other subscribers are unaffected.
	BrokerPolicyDrop BrokerPolicy = iota

	// BrokerPolicyRemove unregisters the subscriber from the Broker
	// without closing the underlying [Client]. Use when the caller owns
	// the connection lifecycle and only wants the broker to stop
	// fanning events to that subscriber.
	BrokerPolicyRemove

	// BrokerPolicyClose unregisters the subscriber AND closes the
	// underlying [Client]. Use when prolonged backpressure indicates
	// a stuck client that should be evicted entirely.
	BrokerPolicyClose
)

// BrokerConfig tunes a [Broker]. All fields are optional; zero values
// produce reasonable defaults.
type BrokerConfig struct {
	// SubscriberBuffer bounds each subscriber's outbound queue inside the
	// broker. Fast subscribers never see backpressure; slow ones get the
	// OnSlowSubscriber policy applied. Default 64.
	SubscriberBuffer int

	// OnSlowSubscriber is consulted when a subscriber's queue is full at
	// Publish time. When nil, [BrokerPolicyDrop] is used. The Drop
	// default is deliberate for SSE: dropping one event from one slow
	// subscriber leaves the stream coherent, since every event is whole.
	// Drop does not make the loss recoverable, though: with a
	// [BrokerConfig.ReplayStore] the next event the subscriber does
	// receive moves its Last-Event-ID past the one it missed, so a
	// reconnect replays from after the hole. [BrokerPolicyClose] is the
	// policy that loses nothing within the store's retention: the client's
	// last id is the one before the hole, and its reconnect replays the
	// rest. websocket.HubConfig.OnSlowConn defaults to Close instead — a
	// dropped WS frame would corrupt the message-boundary contract,
	// so the safer default is to evict the bad peer.
	OnSlowSubscriber func(c *Client, pe *PreparedEvent) BrokerPolicy

	// SlowSubscriberConcurrency caps the number of in-flight per-
	// subscriber slow-path goroutines spawned by Publish/PublishPrepared
	// when one or more subscribers' queues are full. Zero means
	// [DefaultBrokerSlowConcurrency] — runtime.GOMAXPROCS(0)*4. Negative
	// opts out (true unbounded) — useful for benchmarks; production
	// callers should keep the cap on so a misbehaving OnSlowSubscriber
	// callback cannot fan out into thousands of goroutines.
	SlowSubscriberConcurrency int

	// ReplayStore makes the Broker resumable: it records what [Broker.Publish]
	// publishes, and [Broker.Subscribe] replays to a client that reconnects
	// with a Last-Event-ID what it missed. Nil (the default) records nothing and
	// ignores the Last-Event-ID, as a Broker always did. Use [NewRingBuffer]
	// (in memory, bounded) or [NewKVReplayStore]; one store belongs to one
	// Broker, which is one topic.
	//
	// What it changes, exactly:
	//
	//   - Publish records the event first. The id the store returns replaces
	//     Event.ID on the wire, and ids are assigned in delivery order: Publish
	//     records and enqueues to every subscriber in one critical section, so
	//     every subscriber sees the ids in increasing order.
	//   - Subscribe, for a client with a non-empty [Client.LastEventID], catches
	//     the client up from the store, and then the client is live. The
	//     subscriber's own goroutine reads the store up to its head, outside every
	//     lock, and writes what it reads 64 events at a time; while it does, the
	//     publishers skip the subscriber (what they publish is in the store, which
	//     the catch-up reads next), so the catch-up takes nothing from the
	//     subscriber's queue, the slow-subscriber policy does not apply to it, and
	//     however many events are published meanwhile, however long the client
	//     takes, each recorded event after its id reaches it once and in order: none
	//     missing, none twice. Only the last step, the switch to live, is under the
	//     publish lock: when a read found the store unchanged since it began, the
	//     subscriber starts to receive what is published. A client that cannot keep
	//     up with the publishers stays in the catch-up, reading from the store, and
	//     is ended by the transport's write timeout if it stops reading. A handler
	//     that returns, a client that goes away and a Close stop the catch-up at the
	//     next chunk (and cancel a store read in flight); the live events are then
	//     not written either, since they would follow a gap, and the client resumes
	//     from the last id it received.
	//   - An id the store does not know (aged out, never recorded, not a
	//     number) is a fresh start: live events only. So is a Since that fails,
	//     when Subscribe makes the first read, and a Since that fails, or finds
	//     that the cursor has aged out of the store, later in the catch-up: the
	//     subscriber goes live from there, whatever it was sent so far stays sent,
	//     a partial result that came with the error is discarded, and the events
	//     recorded since the last read are not delivered to it. [Broker.Subscribe]
	//     has no error to return; see [Broker.ReplayErrors].
	//   - [Broker.PublishPrepared] is not recorded: a PreparedEvent is bytes
	//     shared by every broadcast, with its id (if any) baked in, and
	//     recording it would mean encoding it again under the store's id, which is
	//     what PublishPrepared exists to avoid. It reaches the subscribers
	//     that are connected, a catching-up subscriber included (it is queued
	//     behind the catch-up), and is not in a replay. Give a prepared event no id,
	//     so the client's Last-Event-ID stays on the last recorded event.
	//   - A Publish whose Append fails is not dropped: it is delivered, live,
	//     without an id, and not recorded, so a store outage does not take the
	//     live stream down; it is counted in [Broker.ReplayErrors]. A subscriber
	//     that is catching up does not receive it.
	//
	// Only the Broker is recorded. [Client.Send] to one client is never in the
	// log, and a client's Last-Event-ID is never answered with another client's
	// Send: a per-client Send is on its own stream only. A handler that Subscribes
	// and also Sends has one id space, the store's; Send events to it with no
	// Event.ID, so the browser's Last-Event-ID stays on the last Broker event.
	// An id you set on a Send reaches the wire as given, and if the client later
	// resumes from it, the store reads it as its own: a number is taken for a
	// position in the log (the wrong replay), anything else is unknown (a fresh
	// start). Resume for a private per-client stream is not offered: it needs a
	// key per client, planned for v1.6.1.
	//
	// A stream resumes from at most one Broker with a store, and Subscribes once
	// per connection. A stream that subscribes to two Brokers with stores has one
	// Last-Event-ID for two id spaces (both start at 1), and each Broker replays
	// from it as if it were its own, so a reconnect repeats events the client
	// already had. A second Subscribe of the same stream, after an unsubscribe,
	// replays again from the Last-Event-ID of the request.
	//
	// Slow subscribers. The catch-up is not charged to
	// [BrokerConfig.SubscriberBuffer], and no policy applies to it: the Drop of
	// the default policy cannot lose an event that arrives during a catch-up,
	// because the subscriber is not offered it. Once the subscriber is live it is
	// an ordinary subscriber: Drop after the client is live stays lossy by
	// contract (the event is lost to that client for good: the next one it
	// receives moves its Last-Event-ID past the hole, so no reconnect recovers
	// it, although it is in the store). A lossless stream needs
	// [BrokerPolicyClose] (the client reconnects from the last id it received and
	// is caught up from the store) or a SubscriberBuffer that covers the bursts.
	// With a store, while a policy callback for a subscriber is pending, the
	// later events are not offered to that subscriber either, so that none can
	// overtake the one that did not fit; with Close the client then never
	// receives an event past the hole, and its reconnect replays it.
	//
	// Cost. Publishers serialise on the publish lock and on the store: an Append
	// that takes d bounds the whole Broker at 1/d events a second, however many
	// publishers there are. A store read is never made under the publish lock,
	// so a Since, however slow, and however many clients reconnect, does not hold
	// a publisher (measured with a Since of 60 ms and 8 publishers: 23,600 events
	// in a window before it, 26,900 during it, 23,300 after it). The slow-subscriber
	// callback runs after the lock is released. The Broker calls Append with
	// context.Background() and Since with a context that ends with the client or
	// the subscription, and sets no timeout of its own, so a store has to bound
	// its calls: a stuck Append holds every publisher and, behind them, the
	// switch to live of every catching-up subscriber. Measured (darwin/arm64
	// laptop, indicative; benchmarks BenchmarkBrokerPublishStore and
	// BenchmarkBrokerReplayStoreSince): an Append of 5 ms with 8 publishers gave
	// 182 events a second (the bound is 200). With no subscriber, Publish takes
	// about 0.13 us with the ring store and 0.9 us with the in-memory KV store
	// (about 0.05 us with no store), and a Since of 1000 missed events takes
	// 26 us with the ring and 360 us with the in-memory KV (one Get each; over a
	// network that is 1000 round trips, outside the lock, but replay from a KV is
	// for a short gap). A Broker without a store, PublishPrepared and a Subscribe
	// without a Last-Event-ID do not take the lock.
	ReplayStore ReplayStore
}

// DefaultBrokerSubscriberBuffer is the queue capacity used when
// [BrokerConfig.SubscriberBuffer] is zero.
const DefaultBrokerSubscriberBuffer = 64

// DefaultBrokerSlowConcurrency is used when
// [BrokerConfig.SlowSubscriberConcurrency] is zero. Sized at
// GOMAXPROCS*4 — same heuristic as
// [middleware/websocket.DefaultHubConcurrency] — so a many-slow-
// subscriber publish parallelises up to a small multiple of CPU cores
// without spawning unbounded goroutines.
func DefaultBrokerSlowConcurrency() int { return runtime.GOMAXPROCS(0) * 4 }

// Broker fans out a single SSE event source to N subscribers without
// re-formatting. Each subscriber gets its own bounded outbound queue plus
// a dedicated drain goroutine; [Broker.Publish] does a single
// [FormatEvent] call and then non-blocking sends to every queue.
//
// Safe for concurrent use from any number of publishers and from any
// number of Subscribe / unsubscribe call sites.
//
// A Broker is resumable when [BrokerConfig.ReplayStore] is set: a client that
// reconnects with a Last-Event-ID gets what it missed, once, however many
// clients are connected; see there for the exact rules and their cost.
type Broker struct {
	cfg BrokerConfig

	// pubMu makes "record, then enqueue to every subscriber" one step for a
	// publisher, and "read the replay, then register" one step for a
	// subscriber. Publishers take it exclusively, replaying subscribers
	// shared. It is used only when cfg.ReplayStore is set. Lock order:
	// pubMu, then mu.
	pubMu sync.RWMutex

	// replayErrors counts failures of the replay store (see ReplayErrors).
	replayErrors atomic.Uint64

	// recorded counts the events recorded so far. It is incremented under
	// pubMu (exclusive) after a successful Append, so while a catching-up
	// subscriber holds pubMu shared it cannot change: it is how the subscriber
	// knows that what it has read is everything the store holds.
	recorded atomic.Uint64

	mu          sync.RWMutex
	subscribers map[*Client]*brokerSubscriber
	closed      bool

	// slowSema is the bounded semaphore for slow-path policy goroutines.
	// Cached on the Broker rather than allocated per Publish — under
	// sustained slow-subscriber load (queues briefly full during head-
	// of-line bursts) every Publish would otherwise allocate a fresh
	// chan + slice. nil means SlowSubscriberConcurrency was negative
	// (opt-out for benchmarks); a positive cap is materialised once at
	// construction time.
	slowSema chan struct{}

	// callbackPanics counts user OnSlowSubscriber callback panics
	// recovered by the slow-path goroutine. Surfaced via
	// [Broker.CallbackPanics] so operators can alert on a misbehaving
	// callback instead of having panics swallowed silently.
	callbackPanics atomic.Uint64
}

type brokerSubscriber struct {
	queue chan *PreparedEvent
	done  chan struct{}
	// closeOnce guards close(queue). Multiple paths may try to close
	// it: removeSubscriber called from a slow-disconnect goroutine,
	// the unsubscribe closure returned by Subscribe, and Broker.Close
	// during shutdown. sync.Once collapses them into a single safe
	// close — close-of-closed-channel is a runtime panic.
	closeOnce sync.Once

	// replay is set when the client reconnected with a Last-Event-ID and the
	// Broker has a store: the drain first catches the client up from the store
	// (catchUp), then reads the queue. Immutable after the subscriber is made.
	replay bool

	// first and seen are the first read of the store, made by Subscribe: the
	// events after the client's Last-Event-ID and the value of Broker.recorded
	// before the read. Read only by the drain, which drops them when it has
	// written them.
	first []Event
	seen  uint64

	// catchingUp is true from the registration of a replay subscriber until its
	// drain has written everything the store holds and goes live. While it is
	// set, recorded publishes skip the subscriber (their events are in the
	// store, which the drain reads), so the replay never takes a slot of the
	// live queue and the slow-subscriber policy does not apply to it. It is
	// set before the subscriber is registered and cleared only under
	// pubMu.RLock, which excludes the publishers that read it.
	catchingUp atomic.Bool

	// stopped is set, and stopCh closed, when the subscriber is removed or the
	// Broker closes. A drain that is catching up stops at the next chunk and
	// cancels the store call it is in.
	stopped atomic.Bool
	stopCh  chan struct{}

	// pending is set, under pubMu, by a recorded publish that found the queue
	// full and handed the subscriber to the slow-subscriber callback, and is
	// cleared when the callback has run and its decision is carried out. While
	// it is set, later recorded publishes skip the subscriber: if the decision
	// is to close it, an event that overtook the one that did not fit would move
	// the client's Last-Event-ID past a hole that its reconnect never replays.
	pending atomic.Bool
}

// closeQueue closes s.queue exactly once, regardless of how many
// callers reach this method.
func (s *brokerSubscriber) closeQueue() {
	s.closeOnce.Do(func() {
		s.stopped.Store(true)
		close(s.stopCh)
		close(s.queue)
	})
}

// NewBroker constructs a Broker with the provided config.
func NewBroker(cfg BrokerConfig) *Broker {
	if cfg.SubscriberBuffer <= 0 {
		cfg.SubscriberBuffer = DefaultBrokerSubscriberBuffer
	}
	maxConc := cfg.SlowSubscriberConcurrency
	if maxConc == 0 {
		maxConc = DefaultBrokerSlowConcurrency()
	}
	var sema chan struct{}
	if maxConc > 0 {
		sema = make(chan struct{}, maxConc)
	}
	return &Broker{
		cfg:         cfg,
		subscribers: make(map[*Client]*brokerSubscriber),
		slowSema:    sema,
	}
}

// Subscribe registers c to receive every subsequent Publish. Spawns a
// drain goroutine that calls [Client.WritePreparedEvent] for each event.
// Returns an unsubscribe function the handler MUST defer; calling it
// twice is safe.
//
// When [BrokerConfig.ReplayStore] is set and c carries a Last-Event-ID
// ([Client.LastEventID]), c is caught up from the store: the events recorded
// after that id are written to it, in order and once each, and when it has
// caught up it receives the live ones. The replay has no gap and no
// duplicate however many events are published while it is written, and the
// live events that arrive meanwhile are not queued for c (they are in the
// store, which the catch-up reads), so the slow-subscriber policy does not
// apply to the catch-up. What holds after c is live is the policy as for any
// subscriber: Drop after the client is live stays lossy by contract. An id the
// store does not know is a fresh start: live events only. Without a store the
// Last-Event-ID is ignored. Subscribe a stream once per connection, and to at
// most one Broker with a store: with two, or after an unsubscribe, the
// Last-Event-ID of the request is read again (see [BrokerConfig.ReplayStore]).
//
// Subscribe itself does one read of the store, in the caller's goroutine and
// outside every lock, when there is a Last-Event-ID; the rest of the catch-up
// is the subscriber's own goroutine.
//
// Subscribing a Client to a Broker that has already been Close()'d is a
// no-op — the returned unsubscribe is also a no-op.
func (b *Broker) Subscribe(c *Client) (unsubscribe func()) {
	if b.cfg.ReplayStore == nil || c.lastEventID == "" {
		return b.subscribe(c, false, nil, 0)
	}
	b.mu.RLock()
	skip := b.closed
	if !skip {
		_, skip = b.subscribers[c]
	}
	b.mu.RUnlock()
	if skip {
		return func() {}
	}
	// The first read of the store is made here, outside every lock; the drain
	// writes it and then keeps reading until it has caught up (catchUp). An id
	// the store does not know, or a store that fails, is a fresh start: the
	// subscriber is registered live at once, with no replay.
	seen := b.recorded.Load()
	missed, err := b.cfg.ReplayStore.Since(c.Context(), c.lastEventID)
	if err == nil && len(missed) > 0 && missed[len(missed)-1].ID == "" {
		err = errReplayNoID
	}
	if err != nil {
		if !errors.Is(err, ErrLastIDUnknown) && c.Context().Err() == nil {
			b.replayErrors.Add(1)
		}
		return b.subscribe(c, false, nil, 0)
	}
	return b.subscribe(c, true, missed, seen)
}

// subscribe registers c. A replay subscriber is registered as catching up: its
// drain goroutine writes first (the events Subscribe read, missed, which Since
// returned when the Broker had recorded seen events) and then keeps reading the
// store until it has caught up; the publishers skip it until then.
func (b *Broker) subscribe(c *Client, replay bool, first []Event, seen uint64) (unsubscribe func()) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return func() {}
	}
	if _, exists := b.subscribers[c]; exists {
		b.mu.Unlock()
		return func() {}
	}
	s := &brokerSubscriber{
		queue:  make(chan *PreparedEvent, b.cfg.SubscriberBuffer),
		done:   make(chan struct{}),
		stopCh: make(chan struct{}),
		replay: replay,
		first:  first,
		seen:   seen,
	}
	s.catchingUp.Store(replay)
	b.subscribers[c] = s
	// The drain goroutine uses c until it exits; releaseClient waits for
	// it, so c is not pooled while the drain still holds it (celeris#926).
	c.brokerRefs.Add(1)
	b.mu.Unlock()

	go b.drain(c, s)

	var once sync.Once
	return func() {
		once.Do(func() {
			b.removeSubscriber(c, s)
			<-s.done
		})
	}
}

// drain consumes the per-subscriber queue and writes each PreparedEvent
// to the Client. Exits when the queue is closed (graceful) or a wire write
// fails (unhealthy — client is gone).
//
// When the Client's context ends, the subscriber is unsubscribed, which
// closes the queue and so ends the drain: its writes would fail anyway,
// and the handler's teardown, which cancels that context, waits for the
// drain before the Client goes back to its pool (brokerRefs), also when a
// policy removed the subscriber and the handler does not unsubscribe
// (celeris#926). context.AfterFunc costs nothing per event; a select on
// the context in this loop measured +36% on the fan-out benchmark.
//
// However the drain exits (a failed write included), it unsubscribes before
// it is done (deferred calls run last to first): the AfterFunc may still be
// on its way, and a Client must not reach its pool, once brokerRefs drops,
// while it is still in the subscriber map.
func (b *Broker) drain(c *Client, s *brokerSubscriber) {
	defer c.brokerRefs.Done()
	defer close(s.done)
	defer b.removeSubscriber(c, s)
	stop := context.AfterFunc(c.Context(), func() { b.removeSubscriber(c, s) })
	defer stop()
	if s.replay && !b.catchUp(c, s) {
		return
	}
	for pe := range s.queue {
		if err := c.WritePreparedEvent(pe); err != nil {
			return
		}
	}
}

// replayChunk is the number of replayed events the drain writes, and flushes,
// at once.
const replayChunk = 64

// errReplayNoID is what catchUp makes of a store whose Since returns an event
// with no id: the next cursor would be empty, which means "no checkpoint".
var errReplayNoID = errors.New("sse: replay store returned an event with no id")

// catchUp brings a reconnected client up to date from the store, then lets the
// drain go on with the live queue. It loops: write the events read (the first
// read was Subscribe's, the later ones are made here, outside every lock),
// replayChunk at a time, move the cursor to the last one, read again; when a
// pass found the store unchanged since its read began (nothing was recorded
// meanwhile: Broker.recorded is the same under pubMu, shared),
// everything the store holds has been written and the subscriber goes live. The
// publishers skip the subscriber until then and enqueue to it from then on, so
// each recorded event reaches it once, from the store or from the queue, never
// both and never neither, and no publisher waits for a store read or a wire
// write: only for the compare and the flag under pubMu, which no store call
// holds.
//
// It reports false when the subscriber was stopped (unsubscribed, Close, the
// client's context ended) or a write failed: the live queue is then not
// written either, since it would follow a gap in the ids, and the client
// resumes from the last id it received. A Since that fails (ErrLastIDUnknown,
// which is a cursor that aged out of the store, included) ends the catch-up
// where it is, with no replay of its own: the subscriber goes live from the
// next event, as a fresh start does.
func (b *Broker) catchUp(c *Client, s *brokerSubscriber) bool {
	ctx, cancel := context.WithCancel(c.Context())
	defer cancel()
	go func() {
		select {
		case <-s.stopCh:
			cancel() // a store call in flight is not waited for
		case <-ctx.Done():
		}
	}()
	cursor := c.lastEventID
	var buf []byte
	missed, seen := s.first, s.seen
	s.first = nil
	for first := true; ; first = false {
		if s.stopped.Load() {
			return false
		}
		if !first {
			seen = b.recorded.Load()
			var err error
			missed, err = b.cfg.ReplayStore.Since(ctx, cursor)
			if err == nil && len(missed) > 0 && missed[len(missed)-1].ID == "" {
				err = errReplayNoID
			}
			if err != nil {
				if !errors.Is(err, ErrLastIDUnknown) && ctx.Err() == nil {
					b.replayErrors.Add(1)
				}
				return b.goLive(s)
			}
		}
		for len(missed) > 0 {
			if s.stopped.Load() {
				return false
			}
			n := min(len(missed), replayChunk)
			buf = buf[:0]
			for i := range missed[:n] {
				buf = append(buf, formatEvent(nil, &missed[i])...)
			}
			if err := c.WritePreparedEvent(&PreparedEvent{bytes: buf}); err != nil {
				return false
			}
			cursor = missed[n-1].ID
			missed = missed[n:]
		}
		b.pubMu.RLock()
		if b.recorded.Load() == seen {
			s.catchingUp.Store(false)
			b.pubMu.RUnlock()
			return !s.stopped.Load()
		}
		b.pubMu.RUnlock()
	}
}

// goLive ends a catch-up with nothing more to replay.
func (b *Broker) goLive(s *brokerSubscriber) bool {
	b.pubMu.RLock()
	s.catchingUp.Store(false)
	b.pubMu.RUnlock()
	return !s.stopped.Load()
}

// Publish formats e once into a [PreparedEvent], dispatches it to every
// current subscriber, and returns the PreparedEvent.
//
// With a [BrokerConfig.ReplayStore], Publish records e first, and the id the
// store assigns replaces e.ID on the wire (see [BrokerConfig.ReplayStore]); the
// returned PreparedEvent carries that id, so do not hand it to another
// Broker's [Broker.PublishPrepared]: that would put this Broker's id on the
// other's stream.
//
// Ordering: per subscriber, events are delivered in publish order
// (the per-subscriber drain goroutine pulls from a FIFO channel).
// Across subscribers there is no global ordering guarantee — fan-out
// is concurrent and a fast subscriber may observe event N before a
// slow subscriber observes event N-1.
func (b *Broker) Publish(e Event) *PreparedEvent {
	if b.cfg.ReplayStore != nil {
		return b.publishRecorded(e)
	}
	pe := NewPreparedEvent(e)
	b.PublishPrepared(pe)
	return pe
}

// publishRecorded records e and enqueues it to every subscriber in one
// critical section under pubMu, so the order of the ids is the order of
// delivery for every subscriber, and a replaying Subscribe sees each recorded
// event either in its replay or behind its registration. The slow-subscriber
// policy runs after the lock is released, so a slow callback does not hold the
// other publishers.
func (b *Broker) publishRecorded(e Event) *PreparedEvent {
	pe, slowClients, slowStates := b.recordAndFanOut(e)
	if len(slowClients) > 0 {
		b.settleSlow(pe, slowClients, slowStates, true)
	}
	return pe
}

func (b *Broker) recordAndFanOut(e Event) (*PreparedEvent, []*Client, []*brokerSubscriber) {
	b.pubMu.Lock()
	defer b.pubMu.Unlock()
	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	if closed {
		// Nobody is subscribed and nobody can be: record nothing.
		return NewPreparedEvent(e), nil, nil
	}
	if id, err := b.cfg.ReplayStore.Append(context.Background(), e); err != nil {
		// The store failed: the event still goes out, live, as it would
		// without a store, but not recorded and with no id, so the id the
		// client resumes from stays that of the last event that was recorded.
		b.replayErrors.Add(1)
		e.ID = ""
	} else {
		e.ID = id
		b.recorded.Add(1)
	}
	pe := NewPreparedEvent(e)
	slowClients, slowStates := b.fanOut(pe)
	return pe, slowClients, slowStates
}

// ReplayErrors returns the cumulative number of times the
// [BrokerConfig.ReplayStore] failed: an Append that returned an error (the
// event was delivered live, unrecorded and without an id) and a Since that
// returned an error other than [ErrLastIDUnknown] (the subscriber got a fresh
// start). A subscriber whose client had gone away before its Since returned is
// not counted. Always zero without a store.
func (b *Broker) ReplayErrors() uint64 { return b.replayErrors.Load() }

// PublishPrepared dispatches an already-prepared event to every current
// subscriber. Each subscriber has its own bounded queue + drain
// goroutine, so wire I/O for a fast subscriber never gates a slow
// one. Slow subscribers — those whose queue is full at the non-
// blocking send attempt — have the configured [BrokerPolicy] applied.
//
// Slow-path concurrency: when N subscribers are slow, the per-
// subscriber policy callback runs in parallel across goroutines bounded
// by [BrokerConfig.SlowSubscriberConcurrency] (default GOMAXPROCS*4).
// Total slow-path latency is therefore approximately max(callback)
// rather than the sum across subscribers. PublishPrepared waits for
// every callback and its policy's unregistration before returning, so
// when it returns a subscriber the policy removed or closed is no longer
// registered, and under [BrokerPolicyClose] its context is cancelled.
//
// It does not wait for the slow subscriber's client (celeris#926). That
// client is slow because its writes block: under [BrokerPolicyRemove]
// its drain goroutine finishes the writes already queued on its own,
// and under [BrokerPolicyClose] the [Client.Close] that needs the
// client's lock, held by the blocked write, runs in its own goroutine.
// A Client stays out of its sync.Pool until such a goroutine is done
// with it, so a fresh connection never gets a Client that one of them
// can still close.
//
// Panic isolation: a panic inside a user OnSlowSubscriber callback
// is recovered inside the slow-path goroutine — other slow-path
// goroutines continue, and the publisher returns normally. The
// failing subscriber stays registered (the policy could not be
// honoured); the panic is otherwise swallowed because the publisher
// has no error channel to surface it on.
//
// Default OnSlowSubscriber == nil short-circuits without spawning
// any slow-path goroutines: events were already dropped at the
// non-blocking-send branch and no cleanup is required.
func (b *Broker) PublishPrepared(pe *PreparedEvent) {
	if pe == nil {
		return
	}
	policy := b.cfg.OnSlowSubscriber
	var slowClients []*Client
	var slowStates []*brokerSubscriber

	b.mu.RLock()
	for c, s := range b.subscribers {
		select {
		case s.queue <- pe:
		default:
			if policy == nil {
				// Default is BrokerPolicyDrop — nothing to clean up: the
				// event was dropped by this non-blocking send.
				continue
			}
			// The slow path uses c after the lock is released. Count it
			// on c now, while c is subscribed: the handler's unsubscribe
			// takes b.mu, so it cannot have completed, and releaseClient
			// waits for the count before c goes back to its pool.
			c.brokerRefs.Add(1)
			slowClients = append(slowClients, c)
			slowStates = append(slowStates, s)
		}
	}
	b.mu.RUnlock()

	if len(slowClients) == 0 {
		return
	}
	b.settleSlow(pe, slowClients, slowStates, false)
}

// fanOut does PublishPrepared's non-blocking sends for a recorded publish; it
// is the same loop as there plus the pending mark (see brokerSubscriber), kept
// apart so that the loop of a Broker without a store is not changed.
func (b *Broker) fanOut(pe *PreparedEvent) (slowClients []*Client, slowStates []*brokerSubscriber) {
	policy := b.cfg.OnSlowSubscriber
	b.mu.RLock()
	for c, s := range b.subscribers {
		if s.catchingUp.Load() {
			// The drain reads this one from the store (catchUp).
			continue
		}
		if s.pending.Load() {
			// An earlier event of this subscriber is waiting for its
			// policy: this one is dropped for it, as the earlier one was, and
			// is in the log for a reconnect.
			continue
		}
		select {
		case s.queue <- pe:
		default:
			if policy == nil {
				continue
			}
			s.pending.Store(true)
			c.brokerRefs.Add(1)
			slowClients = append(slowClients, c)
			slowStates = append(slowStates, s)
		}
	}
	b.mu.RUnlock()
	return slowClients, slowStates
}

// settleSlow applies the slow-subscriber policy to the subscribers whose queue
// was full; see PublishPrepared. recorded is true for a publish that marked
// them pending (fanOut): the mark is cleared when the decision is carried out.
func (b *Broker) settleSlow(pe *PreparedEvent, slowClients []*Client, slowStates []*brokerSubscriber, recorded bool) {
	policy := b.cfg.OnSlowSubscriber
	// Concurrency cap is materialised once on the Broker (see NewBroker).
	// Re-aliased here so the loop body reads sema, not b.slowSema.
	sema := b.slowSema

	var wg sync.WaitGroup
	wg.Add(len(slowClients))
	for i, c := range slowClients {
		state := slowStates[i]
		if sema != nil {
			sema <- struct{}{}
		}
		go func(c *Client, state *brokerSubscriber) {
			closeClient := false
			defer func() {
				if closeClient {
					// Client.Close takes c.mu, which the stuck write
					// holds: close it in a goroutine of its own, which
					// neither the publisher nor a semaphore slot waits
					// for. c's context is already cancelled.
					go func() {
						defer c.brokerRefs.Done()
						_ = c.Close()
					}()
					return
				}
				c.brokerRefs.Done()
			}()
			defer wg.Done()
			if sema != nil {
				defer func() { <-sema }()
			}
			if recorded {
				// After the decision (and after a panic in the callback, which
				// leaves the subscriber registered and receiving).
				defer state.pending.Store(false)
			}
			// Recover from panics in the user policy callback. Without
			// this, one bad callback brings down every other in-flight
			// slow-path goroutine and the publisher itself. The
			// subscriber stays registered on panic — we could not run
			// the policy to decide otherwise. callbackPanics is
			// incremented for observability via [Broker.CallbackPanics].
			defer func() {
				if r := recover(); r != nil {
					b.callbackPanics.Add(1)
				}
			}()
			switch policy(c, pe) {
			case BrokerPolicyDrop:
				// Keep the subscriber registered; this Publish dropped
				// its event but future ones may land.
			case BrokerPolicyRemove:
				// The drain writes out what is queued and exits; the
				// handler's unsubscribe joins it. Waiting for it here
				// would wait for the slow client (celeris#926).
				b.removeSubscriber(c, state)
			case BrokerPolicyClose:
				b.removeSubscriber(c, state)
				// Cancel now, without c.mu: the handler, Send and the
				// heartbeat see the close at once.
				c.cancel()
				closeClient = true
			}
		}(c, state)
	}
	// Wait for every policy callback and unregistration; none of them
	// waits for a slow client's write.
	wg.Wait()
}

func (b *Broker) removeSubscriber(c *Client, expected *brokerSubscriber) {
	b.mu.Lock()
	cur, ok := b.subscribers[c]
	if !ok || (expected != nil && cur != expected) {
		b.mu.Unlock()
		return
	}
	delete(b.subscribers, c)
	b.mu.Unlock()
	cur.closeQueue()
}

// SubscriberCount is a point-in-time gauge useful for observability.
// Reflects state at the moment of the call; concurrent Subscribe /
// unsubscribe calls may change the value before the caller observes it.
func (b *Broker) SubscriberCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subscribers)
}

// CallbackPanics returns the cumulative count of user
// OnSlowSubscriber callback panics recovered by the broker's slow-
// path goroutines. A non-zero value points at a misbehaving callback
// — the broker keeps running (panic was caught), but the affected
// subscriber's policy decision was lost so it stays registered with
// whatever queue state it had. Surface this via your metrics pipeline
// to avoid silent callback breakage.
func (b *Broker) CallbackPanics() uint64 {
	return b.callbackPanics.Load()
}

// Close unsubscribes every current subscriber and blocks new Subscribe
// calls. Pending in-flight Publish calls complete in best-effort order.
// Idempotent.
//
// Close closes every subscriber's queue and returns: it does not wait for
// the drain goroutines, which write out what is already queued and exit on
// their own, so a subscriber whose client stopped reading does not hold
// Close (celeris#926). Each subscriber's handler joins its drain through
// its unsubscribe, and the Client stays out of its pool until the drain is
// done with it.
func (b *Broker) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	states := make([]*brokerSubscriber, 0, len(b.subscribers))
	for c, s := range b.subscribers {
		delete(b.subscribers, c)
		states = append(states, s)
	}
	b.mu.Unlock()

	for _, s := range states {
		s.closeQueue()
	}
}
