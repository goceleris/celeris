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
	//   - Subscribe, for a client with a non-empty [Client.LastEventID],
	//     reads the store's events after that id and registers the subscriber
	//     in one critical section, so the client gets every recorded event after
	//     its id exactly once: none missing, none twice, replay first, then live.
	//     The replay is held by the subscriber and written by its drain
	//     goroutine, 64 events at a time; a handler that returns, or a
	//     Close, stops it at the next chunk, and then the live events behind it
	//     are not written either (they would follow a gap), so the client resumes
	//     from the last id it received. Memory per replaying subscriber is bounded
	//     by the store's retention.
	//   - An id the store does not know (aged out, never recorded, not a
	//     number) is a fresh start: live events only. So is a Since that fails.
	//     [Broker.Subscribe] has no error to return; see [Broker.ReplayErrors].
	//   - [Broker.PublishPrepared] is not recorded: a PreparedEvent is bytes
	//     shared by every broadcast, with its id (if any) baked in, and
	//     recording it would mean encoding it again under the store's id, which is
	//     what PublishPrepared exists to avoid. It reaches the subscribers
	//     that are connected and is not in a replay. Give a prepared event no id,
	//     so the client's Last-Event-ID stays on the last recorded event.
	//   - A Publish whose Append fails is not dropped: it is delivered, live,
	//     without an id, and not recorded, so a store outage does not take the
	//     live stream down; it is counted in [Broker.ReplayErrors].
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
	// Cost. Publishers serialise on the publish lock and on the store: an
	// Append that takes d bounds the whole Broker at 1/d events a second, however
	// many publishers there are, and a Subscribe with a Last-Event-ID waits for
	// the Append in flight and holds every publisher while its Since runs. The
	// slow-subscriber policy is not part of that: it runs after the lock is
	// released. The Broker calls Append with context.Background() and Since with
	// the client's context, and sets no timeout of its own, so a store has to
	// bound its calls. Measured (darwin/arm64 laptop, indicative; benchmarks
	// BenchmarkBrokerPublishStore and BenchmarkBrokerReplayStoreSince): an Append
	// of 5 ms with 8 publishers gave 182 events a second (the bound is 200), and
	// a Since of 60 ms held a publisher for 61 ms. With no subscriber, Publish
	// takes about 0.13 us with the ring store and 0.9 us with the in-memory KV
	// store (about 0.05 us with no store), and a Since of 1000 missed
	// events takes 26 us with the ring and 360 us with the in-memory KV (one Get
	// each; over a network that is 1000 round trips under the lock: replay from a
	// KV is for a short gap). A Broker without a store, PublishPrepared and a
	// Subscribe without a Last-Event-ID do not take the lock.
	//
	// Slow subscribers. The replay is not charged to [BrokerConfig.SubscriberBuffer]:
	// the queue holds live events only, from the moment the subscriber is
	// registered. Events published while the replay is being written fill that
	// queue, and when it is full [BrokerConfig.OnSlowSubscriber] applies to them
	// exactly as to any slow subscriber: Drop (the default) loses the event for
	// that client for good, Remove unsubscribes it without closing its stream (a
	// replay still being written is abandoned), Close ends the client, which
	// reconnects from the last id it received and loses nothing within retention.
	// Nothing blocks a publisher.
	// A subscriber that is slow while it replays is therefore treated as slow,
	// never waited for.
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

	// missed is the replay for a subscriber that reconnected with a
	// Last-Event-ID: the events recorded after it, which the drain writes
	// before the first live event. Set before the drain starts and read only
	// by it.
	missed []Event

	// stopped is set when the subscriber is removed or the Broker closes. A
	// drain that is still writing the replay stops at the next chunk.
	stopped atomic.Bool
}

// closeQueue closes s.queue exactly once, regardless of how many
// callers reach this method.
func (s *brokerSubscriber) closeQueue() {
	s.closeOnce.Do(func() {
		s.stopped.Store(true)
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
// ([Client.LastEventID]), the events recorded after it are written to c
// first, and then the live ones, with no gap and none twice. An id the
// store does not know is a fresh start: live events only. Without a store the
// Last-Event-ID is ignored.
//
// Subscribing a Client to a Broker that has already been Close()'d is a
// no-op — the returned unsubscribe is also a no-op.
func (b *Broker) Subscribe(c *Client) (unsubscribe func()) {
	if b.cfg.ReplayStore != nil && c.lastEventID != "" {
		return b.subscribeReplay(c)
	}
	return b.subscribe(c, nil)
}

// subscribeReplay reads the replay and registers the subscriber under pubMu
// (shared), so a recorded publish either is in the replay or is enqueued after
// the subscriber is registered, behind it: no gap and no duplicate.
func (b *Broker) subscribeReplay(c *Client) func() {
	b.mu.RLock()
	skip := b.closed
	if !skip {
		_, skip = b.subscribers[c]
	}
	b.mu.RUnlock()
	if skip {
		return func() {}
	}

	b.pubMu.RLock()
	defer b.pubMu.RUnlock()
	missed, err := b.cfg.ReplayStore.Since(c.Context(), c.lastEventID)
	if err != nil {
		// A fresh start, whatever Since returned with the error: the part
		// of a replay that stops short would leave a gap in the middle.
		missed = nil
		if !errors.Is(err, ErrLastIDUnknown) && c.Context().Err() == nil {
			b.replayErrors.Add(1)
		}
	}
	return b.subscribe(c, missed)
}

func (b *Broker) subscribe(c *Client, missed []Event) (unsubscribe func()) {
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
		missed: missed,
	}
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
	if len(s.missed) > 0 && !b.writeReplay(c, s) {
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

// writeReplay writes the subscriber's replay, replayChunk events at a time.
// It reports false when the replay did not finish: a write failed, or the
// subscriber was removed or the Broker closed first. Then the live events
// queued behind it are not written either, since they would follow a gap in
// the ids; the client resumes from the last id it received.
func (b *Broker) writeReplay(c *Client, s *brokerSubscriber) bool {
	missed := s.missed
	s.missed = nil
	var buf []byte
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
		missed = missed[n:]
	}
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
		b.settleSlow(pe, slowClients, slowStates)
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
	b.settleSlow(pe, slowClients, slowStates)
}

// fanOut does PublishPrepared's non-blocking sends for a recorded publish; it
// is the same loop as there, kept apart so that the loop of a Broker without a
// store is not changed.
func (b *Broker) fanOut(pe *PreparedEvent) (slowClients []*Client, slowStates []*brokerSubscriber) {
	policy := b.cfg.OnSlowSubscriber
	b.mu.RLock()
	for c, s := range b.subscribers {
		select {
		case s.queue <- pe:
		default:
			if policy == nil {
				continue
			}
			c.brokerRefs.Add(1)
			slowClients = append(slowClients, c)
			slowStates = append(slowStates, s)
		}
	}
	b.mu.RUnlock()
	return slowClients, slowStates
}

// settleSlow applies the slow-subscriber policy to the subscribers whose queue
// was full; see PublishPrepared.
func (b *Broker) settleSlow(pe *PreparedEvent, slowClients []*Client, slowStates []*brokerSubscriber) {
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
