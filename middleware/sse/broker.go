package sse

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/goceleris/celeris/internal/conn"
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
	// subscriber leaves the stream coherent (the next event with a
	// fresh id replaces it, and replay via Last-Event-ID can recover).
	// websocket.HubConfig.OnSlowConn defaults to Close instead — a
	// dropped WS frame would corrupt the message-boundary contract,
	// so the safer default is to evict the bad peer.
	//
	// On epoll, io_uring and Adaptive over HTTP/1.1 the callback now runs for a
	// subscriber whose client is more than 4 MiB behind: the subscriber's drain
	// waits for the client, so its queue fills (see [Broker]). Before, those
	// engines took every write at once and the callback ran only for a queue
	// that filled before the engine cut the stream at 64 MiB unsent. With no
	// callback the Drop default applies to such a client too: on those engines
	// it discards events, and the Broker keeps no count of them. A callback
	// that writes to its Client (Send, SendComment, WritePreparedEvent) queues
	// behind the drain's wait for the client, which can last until the client
	// has read down to 1 MiB, until WriteTimeout ends it (60 s by default;
	// unbounded with WriteTimeout -1) or until the context ends, and a Publish
	// off an event loop thread waits for the callback for that long (measured:
	// 3.0 to 3.4 s per Publish at WriteTimeout 3 s), holding one
	// [BrokerConfig.SlowSubscriberConcurrency] slot meanwhile. That is what std
	// does for such a callback.
	//
	// From a handler running on the event loop a removed or closed subscriber
	// may still be registered for a moment after Publish returns (see
	// [Broker.PublishPrepared]).
	OnSlowSubscriber func(c *Client, pe *PreparedEvent) BrokerPolicy

	// SlowSubscriberConcurrency caps the number of in-flight per-
	// subscriber slow-path goroutines spawned by Publish/PublishPrepared
	// when one or more subscribers' queues are full. Zero means
	// [DefaultBrokerSlowConcurrency] — runtime.GOMAXPROCS(0)*4. Negative
	// opts out (true unbounded) — useful for benchmarks; production
	// callers should keep the cap on so a misbehaving OnSlowSubscriber
	// callback cannot fan out into thousands of goroutines.
	//
	// The cap is per Publish: at most this many callbacks of one Publish run at
	// once. A Publish from a handler running on the event loop hands its slow
	// subscribers to one goroutine and returns, so the goroutines of successive
	// Publishes are not bounded by it: while callbacks are held (a callback that
	// writes to its Client is held until the client reads or WriteTimeout, 60 s
	// by default, ends the wait; with -1 until the client leaves) every inline
	// Publish that finds a slow subscriber adds one goroutine and up to this many
	// callbacks. 1,000 such Publishes in a burst gave about 1,032 goroutines at
	// GOMAXPROCS 8, and a steady 1,000 a second against one stuck subscriber
	// reaches about 60,000 within the default WriteTimeout (before this, the loop
	// was held instead). Publish from a goroutine, not from an inline handler,
	// when that matters.
	SlowSubscriberConcurrency int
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
// A subscriber's queue fills only when its drain goroutine is held up. On std
// a write blocks until the client has read, so a slow client fills it and the
// slow-subscriber policy runs. On epoll, io_uring and Adaptive over HTTP/1.1 a
// write queues and returns, so the drain waits for the client itself: once per
// megabyte it writes (not per event) it looks at how much of the response is
// unsent, and when that is more than 4 MiB it waits until the client has read
// it down to 1 MiB, the marks of [Client.Send]. The queue then fills and the
// policy runs (the default, no OnSlowSubscriber, is [BrokerPolicyDrop]); what
// the engine holds for one subscriber is the 4 MiB mark plus the megabyte
// between two looks and an event or two, not the 64 MiB at which it cuts a
// stream (celeris.ErrStreamRefused). The wait is in the drain, not in Publish:
// there is no block policy, and [Broker.Publish] does not wait for a drain or a
// client (it does wait, off an event loop thread, for the OnSlowSubscriber
// callbacks, and a callback that writes to its Client waits for the drain's
// wait: see [BrokerConfig.OnSlowSubscriber]). A wait ends when the Client's
// context is done, the connection ends (WriteTimeout, 60 s by default, closes a
// peer that took nothing for that long) or the engine cuts the response. Remove
// and Broker.Close leave a wait in progress: the drain writes out what is queued
// at the client's pace, as on std. While the drain waits it holds the Client's
// lock: off an event loop thread a [Client.Send], [Client.SendComment],
// [Client.WritePreparedEvent] or heartbeat write of that Client queues behind
// it, and on one they return [celeris.ErrWaitOnLoop]. On the native engines the
// default Drop discards the events of a client that cannot keep up, silently.
// On std and over HTTP/2 the drain adds no wait.
type Broker struct {
	cfg BrokerConfig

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

	// droppedEvents, removedSubscribers and closedSubscribers count what the
	// slow-subscriber policy has done, for [Broker.DroppedEvents],
	// [Broker.RemovedSubscribers] and [Broker.ClosedSubscribers]. They are
	// written only when a subscriber's queue is full at Publish time, never for
	// a subscriber that accepts the event, and they sit after the fields the
	// fan-out loop reads.
	droppedEvents      atomic.Uint64
	removedSubscribers atomic.Uint64
	closedSubscribers  atomic.Uint64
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
}

// closeQueue closes s.queue exactly once, regardless of how many
// callers reach this method.
func (s *brokerSubscriber) closeQueue() {
	s.closeOnce.Do(func() { close(s.queue) })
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
// drain goroutine that writes each event as [Client.WritePreparedEvent] does
// and, on the native engines over HTTP/1.1, waits for a client that is behind
// (see [Broker]).
// Returns an unsubscribe function the handler MUST defer; calling it
// twice is safe. It waits for the drain goroutine to finish, except on an event
// loop thread (a handler the engine runs inline) and before the Client's stream
// has started (from [Config.OnConnect], or any goroutine then: the drain waits
// for the start, which cannot come while OnConnect runs), where it returns once
// the subscriber is removed. On the native engines that wait can be for the client:
// when the handler returns while its context is live (after a Remove, after
// [Broker.Close], or on its own), the drain writes out what is queued at the
// client's pace, so the unsubscribe can last until the client has read it, until
// WriteTimeout ends it (60 s by default; unbounded with WriteTimeout -1) or until
// the context ends. A Client may be subscribed from [Config.OnConnect], on
// every engine: nothing reaches the connection before its stream has written
// its headers. Until then the drain waits, as for a client that reads
// nothing: the subscriber's queue fills and the slow-subscriber policy runs,
// and what the queue holds is written right after the headers, in publish
// order (see [Config.OnConnect]). On the loop thread the drain can be waiting behind a
// [Client.Send] of c
// that waits for its client, and events already queued for the subscriber, up
// to [BrokerConfig.SubscriberBuffer], can still reach the wire after it returns.
//
// Subscribing a Client to a Broker that has already been Close()'d is a
// no-op — the returned unsubscribe is also a no-op.
func (b *Broker) Subscribe(c *Client) (unsubscribe func()) {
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
		queue: make(chan *PreparedEvent, b.cfg.SubscriberBuffer),
		done:  make(chan struct{}),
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
			// The drain may be queued behind a Send of c that waits for the
			// client (c.mu is held across the wait), which an event loop thread
			// must not wait for: there the join is skipped. The drain exits on
			// its own, and releaseClient waits for it (brokerRefs) before c
			// goes back to its pool. Before the stream has started the drain
			// waits for the start (awaitStart), which cannot come while
			// OnConnect, which may be the caller or wait for it, runs: the join
			// is skipped then too (celeris#1595).
			if !conn.OnLoopThread() && !c.starting.Load() {
				<-s.done
			}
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
// On a paced stream (epoll, io_uring and Adaptive over HTTP/1.1: Client.paced)
// the loop is drainPaced, which also waits for the client now and then so that
// the queue fills for a slow client; every other stream runs the loop below
// unchanged.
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
	if c.paced && (paceDefaultPolicy || b.cfg.OnSlowSubscriber != nil) {
		b.drainPaced(c, s)
		return
	}
	for pe := range s.queue {
		if err := c.writePrepared(pe); err != nil {
			return
		}
	}
}

// Publish formats e once into a [PreparedEvent], dispatches it to every
// current subscriber, and returns the PreparedEvent so the caller can
// reuse it (e.g. for replay-store appends).
//
// Ordering: per subscriber, events are delivered in publish order
// (the per-subscriber drain goroutine pulls from a FIFO channel).
// Across subscribers there is no global ordering guarantee — fan-out
// is concurrent and a fast subscriber may observe event N before a
// slow subscriber observes event N-1.
func (b *Broker) Publish(e Event) *PreparedEvent {
	pe := NewPreparedEvent(e)
	b.PublishPrepared(pe)
	return pe
}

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
// registered, and under [BrokerPolicyClose] its context is cancelled. The
// exception is a call from a handler running on the event loop (a route the
// engine runs inline): there it returns without waiting, a goroutine settles the
// slow subscribers, and a removed or closed subscriber may still be registered
// for a moment after PublishPrepared returns, which lasts until its callback
// returns: for a callback that writes to its Client, up to WriteTimeout, or
// longer while [BrokerConfig.SlowSubscriberConcurrency] callbacks are running. In
// that time the subscriber can receive later events, callbacks for one subscriber
// from successive Publishes can overlap and finish out of order, and a callback
// can run after [Broker.Close] has returned. A callback can write to its Client,
// and that write can wait for a client that reads slowly, which a loop thread
// must not do. A call that finds no slow subscriber, or has no policy set, is
// the same everywhere.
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
				b.droppedEvents.Add(1)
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

	// From a handler the engine runs inline (an event loop thread) the rest does
	// not run here: it waits for every OnSlowSubscriber callback, which can write
	// to its Client and so wait for a client that reads slowly, and a loop thread
	// must not wait for that. One goroutine settles the slow subscribers and
	// Publish returns. The test is made only here, for a Publish that has a slow
	// subscriber and a policy; every other Publish returns above.
	if conn.OnLoopThread() {
		go b.settleSlow(policy, pe, slowClients, slowStates)
		return
	}
	b.settleSlow(policy, pe, slowClients, slowStates)
}

// settleSlow applies the slow-subscriber policy to the subscribers whose queue
// was full at a Publish and waits for the callbacks and their unregistrations:
// the tail of [Broker.PublishPrepared].
func (b *Broker) settleSlow(policy func(*Client, *PreparedEvent) BrokerPolicy, pe *PreparedEvent, slowClients []*Client, slowStates []*brokerSubscriber) {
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
				b.droppedEvents.Add(1)
			case BrokerPolicyRemove:
				// The drain writes out what is queued and exits; the
				// handler's unsubscribe joins it. Waiting for it here
				// would wait for the slow client (celeris#926).
				b.removeSubscriber(c, state)
				b.removedSubscribers.Add(1)
			case BrokerPolicyClose:
				b.removeSubscriber(c, state)
				b.closedSubscribers.Add(1)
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

// DroppedEvents returns the cumulative number of events the Broker's
// subscribers' queues refused under [BrokerPolicyDrop]: the default, when
// [BrokerConfig.OnSlowSubscriber] is nil, and each time the callback answered
// Drop. It is the Broker-wide counterpart of [Client.DroppedEvents]: one count
// for every subscriber, one per event and subscriber. On the native engines a
// client that cannot keep up is dropped for exactly this way (see [Broker]), so
// a rising count is the operator's sign of such a client. An event refused
// while the callback answered [BrokerPolicyRemove] or [BrokerPolicyClose], or
// panicked ([Broker.CallbackPanics]), is not counted here.
func (b *Broker) DroppedEvents() uint64 {
	return b.droppedEvents.Load()
}

// RemovedSubscribers returns the cumulative number of subscribers the
// OnSlowSubscriber callback removed ([BrokerPolicyRemove]).
func (b *Broker) RemovedSubscribers() uint64 {
	return b.removedSubscribers.Load()
}

// ClosedSubscribers returns the cumulative number of subscribers the
// OnSlowSubscriber callback closed ([BrokerPolicyClose]).
func (b *Broker) ClosedSubscribers() uint64 {
	return b.closedSubscribers.Load()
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
