package sse

import (
	"context"
	"errors"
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
	// Publish time. When it is nil, the policy depends on the store. A Broker
	// with a [BrokerConfig.ReplayStore] uses [BrokerPolicyClose]: the client is
	// closed, reconnects with its Last-Event-ID, and is caught up from the
	// store. A Broker without a store uses [BrokerPolicyDrop]: dropping one
	// event from one slow subscriber leaves the stream coherent, since every
	// event is whole.
	//
	// With a store, Close loses nothing within the store's retention for a
	// client that has received an event. A client that is cut before its first
	// event has no Last-Event-ID, and its reconnect gets live events only (see
	// celeris#1733). Drop does not make the loss recoverable: the next event the
	// subscriber does receive moves its Last-Event-ID past the one it missed, so
	// a reconnect replays from after the hole. To keep Drop on a Broker with a
	// store, set a callback that returns [BrokerPolicyDrop]. The callback then
	// runs for every full queue, and the Drop is counted in
	// [Broker.DroppedEvents]. websocket.HubConfig.OnSlowConn defaults to Close
	// too, because a dropped WS frame would corrupt the message boundary.
	//
	// With a store the callback also runs for a subscriber that is being caught
	// up (see [BrokerConfig.ReplayStore], "Slow subscribers"): after 32 reads of
	// the store past the backlog (and past as many reads as the backlog took)
	// without going live, and from the eighth time in a row that its queue
	// overflows during the last read of the catch-up. The first seven overflows
	// send the subscriber back to the catch-up and run no callback. In the first
	// case the event the callback gets is the last one the catch-up read, which
	// the client has already received, and Drop loses nothing: the catch-up goes
	// on, and an answer of Drop every time keeps it reading the store.
	// After an answer of Close or Remove the callback has run once for that
	// subscriber. After an answer of Drop it runs again for a later event that
	// finds the queue full before the last read ends, when no callback for that
	// subscriber is running.
	//
	// On epoll, io_uring and Adaptive over HTTP/1.1 the callback now runs for a
	// subscriber whose client is more than 4 MiB behind: the subscriber's drain
	// waits for the client, so its queue fills (see [Broker]). Before, those
	// engines took every write at once and the callback ran only for a queue
	// that filled before the engine cut the stream at 64 MiB unsent. With no
	// callback the default applies to such a client too: on those engines a
	// Broker without a store discards events, and the Broker keeps no count of
	// them, and a Broker with a store closes the client. A callback that writes
	// to its Client (Send, SendComment, WritePreparedEvent) queues behind the
	// drain's wait for the client, which can last until the client
	// has read down to 1 MiB, until WriteTimeout ends it (60 s by default;
	// unbounded with WriteTimeout -1) or until the context ends, and a Publish
	// off an event loop thread waits for the callback for that long (measured:
	// 3.0 to 3.4 s per Publish at WriteTimeout 3 s), holding one
	// [BrokerConfig.SlowSubscriberConcurrency] slot meanwhile. That is what std
	// does for such a callback.
	//
	// The callback must not call [Broker.Publish] or [Broker.PublishPrepared].
	// It should not end the subscription with the function [Broker.Subscribe]
	// returned: it should answer Close or Remove. That function waits for the
	// subscriber's drain, which first writes out its queue at the client's pace,
	// while the callback holds its slot and the publisher waits for it; and a
	// subscription ended that way is not counted in [Broker.ClosedSubscribers]
	// or [Broker.RemovedSubscribers]. A callback that publishes
	// can find another slow subscriber, and its
	// settling waits for a free [BrokerConfig.SlowSubscriberConcurrency] slot.
	// When every slot is held by a callback that waits like that, none ever
	// returns.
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
	//     subscriber's own goroutine reads the store, outside every lock, and
	//     writes what it reads 64 events at a time; while it does, the publishers
	//     skip the subscriber (what they publish is in the store, which the
	//     catch-up reads next), so the catch-up takes nothing from the
	//     subscriber's queue, the slow-subscriber policy does not apply to it, and
	//     however many events are published meanwhile, however long the client
	//     takes, each recorded event after its id reaches it once and in order:
	//     none missing, none twice, unless the last read of the catch-up
	//     overflows eight times in a row and the policy answers Drop (see "Slow
	//     subscribers" below). A catch-up that cannot go live is ended by the
	//     policy after 32 reads past the backlog (plus as many as the backlog
	//     took), or eight overflows of the last read. When a read has reached the head of the store
	//     and was short (fewer than 64 events), or nothing was recorded while it
	//     ran, the subscriber goes live under the publish lock, noting the id of
	//     the last event recorded (the fence): from then on the publishers enqueue
	//     to it, and the drain reads the store once more, outside the lock, up to
	//     the fence, and then goes on with the queue, which holds exactly what
	//     follows the fence. If that queue fills during the last read, the
	//     subscriber catches up again from the store; the eighth time in a row it
	//     goes to the slow-subscriber policy instead (see "Slow subscribers"
	//     below). A subscriber that is not closed, removed or dropped gets each
	//     event once and in order. A policy answer of Drop is the exception: it
	//     loses events (see "Slow subscribers" below). Under the lock there is a
	//     compare and a flag, never a store call. A client that takes events
	//     faster than they are recorded reaches a short read after a number of reads that grows with the
	//     logarithm of its backlog, since each pass finds only what was recorded
	//     during the last (measured: 2 to 8 reads, live within 10 ms, with
	//     publishers at 5,000 to 100,000 events a second and a write of 50 us); one
	//     that takes them slower than they are recorded stays in the catch-up,
	//     reading the store, and loses nothing as long as the store retains what it
	//     has not read. A handler that returns, a client that goes away and a Close
	//     stop the catch-up at the next chunk (and cancel a store read in flight);
	//     the live events are then not written either, since they would follow a
	//     gap, and the client resumes from the last id it received. The catch-up
	//     writes as the live drain does: on epoll, io_uring and Adaptive over
	//     HTTP/1.1 it waits for a client that is more than 4 MiB behind (see
	//     [Broker]), and a Client subscribed before its stream has written its
	//     headers (from [Config.OnConnect]) is caught up after them, never
	//     before.
	//   - A Since that fails with any error but [ErrLastIDUnknown] (a store that
	//     errors, or returns an event with no id), on the first read or a later
	//     one, ends the stream after the headers and the retry line, with nothing
	//     more written: the client's context is cancelled and the stream closed,
	//     so that the client reconnects from the last id it received and is
	//     caught up without a hole; it is counted in [Broker.ReplayErrors]. Going
	//     live instead would send events past the range the client missed, and
	//     its reconnect would skip that range for good. An id the store does not
	//     know ([ErrLastIDUnknown]: aged out, never recorded, not a number) is a
	//     fresh start: live events only. A store that prefers a fresh start to an
	//     ended stream when it fails returns ErrLastIDUnknown for its own failures
	//     (wrapped, errors.Is finds it). A cursor that ages out of the store
	//     during the catch-up (a ring that wrapped over it) makes the subscriber
	//     live from where it is: what the store no longer has is lost to it, and
	//     only a larger store prevents that. [Broker.Subscribe] has no error to
	//     return; see [Broker.ReplayErrors].
	//   - [Broker.PublishPrepared] is not recorded: a PreparedEvent is bytes
	//     shared by every broadcast, with its id (if any) baked in, and
	//     recording it would mean encoding it again under the store's id, which is
	//     what PublishPrepared exists to avoid. It reaches the subscribers
	//     that are live (a catching-up subscriber is skipped, so that no policy
	//     can close a client that is being caught up because of it) and is not in a
	//     replay. Give a prepared event no id, so the client's Last-Event-ID stays
	//     on the last recorded event.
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
	// Slow subscribers. With a replay store and no OnSlowSubscriber, the default
	// policy is [BrokerPolicyClose]: a client that cannot keep up is closed, and
	// it reconnects from the last id it received and is caught up from the
	// store. That loses nothing within the store's retention for a client that
	// has received an event. A client that is cut before its first event has no
	// Last-Event-ID, and its reconnect gets live events only (see celeris#1733).
	// Without a store the default is [BrokerPolicyDrop]. To keep Drop with a
	// store, set OnSlowSubscriber to a callback that returns [BrokerPolicyDrop]:
	// Drop after the client is live stays lossy (the event is lost to that
	// client for good: the next one it receives moves its Last-Event-ID past the
	// hole, so no reconnect recovers it, although it is in the store). The
	// catch-up is not charged to [BrokerConfig.SubscriberBuffer], and no policy
	// applies to it: neither Drop nor Close can lose an event that arrives
	// during a catch-up, because the subscriber is not offered it. Two limits
	// end a catch-up that cannot go live, and the policy runs at each: the
	// reads past the backlog, and the last read (the tail).
	//
	// Reads past the backlog. The backlog is what the store held for the client
	// when its catch-up began. The reads that reach its end are the backlog's,
	// and are not counted, however many there are. A later read exists because
	// events were published during the catch-up. A long backlog takes many
	// reads, and the events published meanwhile take reads in proportion, even
	// for a client that keeps up. So the cap is 32 reads past the end of the
	// backlog, plus as many reads as the backlog took after the first. With a
	// backlog of one read it is 32. When that many reads past the backlog have
	// been made and the subscriber is not live, the slow-subscriber policy runs
	// before the next one. So the length of a backlog alone does not close a
	// client. A client is not closed for its backlog while the publishers record
	// fewer than about 128 events (half a read) during each read of the store
	// and the write of what it returned. A client closer to the publishers' pace
	// than that can be closed after a long backlog. With no callback the policy is Close: the client is closed
	// and reconnects from the last id it received. With a callback it is the
	// callback's answer, and the callback gets the last event the catch-up read,
	// which the client has already received. Close and Remove end the
	// subscription, as they do for a full queue. Drop has nothing to drop here.
	// It is not counted, nothing is lost, the catch-up goes on, and the callback
	// runs again after the same number of reads. A callback that always answers
	// Drop keeps such a catch-up reading the store for as long as it lasts. That
	// is the callback's choice. The cap is reached when the client is slower than
	// the publishers. It is also reached when one read of the store takes longer
	// than the publishers need to record 64 events: then no read is short,
	// whatever the client.
	//
	// The tail. The catch-up ends with a last read of the store, up to the event
	// recorded last when the subscriber went live. The publishers already queue
	// for the subscriber then. If its queue fills during the tail, the first
	// seven times nothing is dropped and no policy runs. The queue is discarded
	// and the subscriber catches up again from the store, which holds what the
	// queue held. The eighth time in a row, with the subscriber not live in
	// between, the slow-subscriber policy runs. With no callback that is Close,
	// as above. With a callback it is the callback's answer. Remove ends the
	// subscription. Drop keeps the subscriber and loses events. The event that
	// did not fit is lost to it, and so is every later event that finds the queue
	// full before the tail ends, and every event published while the callback
	// runs. Each is counted in [Broker.DroppedEvents]. The subscriber then goes
	// live: it receives the events up to the fence, the events its queue held,
	// and the events published after the loss, with a hole between the last two
	// that a reconnect does not repair. Eight overflows in a row end a catch-up
	// that cannot go live. That happens when the client is slower than the
	// publishers. It also happens, however fast the client, when
	// SubscriberBuffer holds fewer events than are published during one read of
	// the store and the write of what it returned. Give a Broker whose store
	// answers in a time L a SubscriberBuffer of at least the publish rate times L.
	//
	// The two counts are per subscriber and independent: the reads past the
	// backlog start again from zero after a tail. A client that is only slow
	// between those limits stays in the catch-up, reading the store; that is not
	// an error and is not counted. An event without an id ([Broker.PublishPrepared],
	// a Publish whose Append failed) may be skipped for a client that is being
	// caught up; one that is delivered is in order. A client whose cost per
	// write is high keeps up during the catch-up, which writes 64 events at a
	// time, and not live, where the queue is written one event per write: with
	// the default it is closed right after the switch to live, and reconnects
	// from the last id it received. A SubscriberBuffer sized for the burst
	// avoids that. With a store, while a policy callback for a subscriber is
	// pending, the later events are not offered to that subscriber either, so
	// that none can overtake the one that did not fit; with Close the client then
	// never receives an event past the hole, and its reconnect replays it. A
	// closed client costs a reconnect, and a Close for every full queue also
	// takes the slow path: a goroutine per slow subscriber, under
	// [BrokerConfig.SlowSubscriberConcurrency].
	//
	// Memory and reconnect waves. A catch-up reads the store in pieces of at most
	// 256 events when the store can limit a read (the in-tree stores can), and
	// writes them 64 at a time, so what a reconnecting subscriber holds is a piece
	// and a chunk, about 25 KB for small events (more for large events: 256 times
	// their size), whatever the store retains and however far behind the client
	// is: a wave of N clients reconnecting at once with old ids holds about N times
	// that. Measured (2,000 clients reconnecting at once, each far behind, each
	// write taking what a client on a network takes, linux/arm64, peak heap over
	// the idle server): ring of 1,000 events 25 MB, ring of 10,000 events 27 MB,
	// KV store with 100,000 events retained 90 MB (the test is
	// TestReplayWaveMemory). A store that has only Since (a store of your own, or one wrapped in a
	// decorator that hides the in-tree store's read) is read whole: a catch-up then
	// holds everything after the client's id, up to the retention, times the size of
	// an Event (56 bytes and its strings) per reconnecting client, and a store of
	// your own should return fewer events than it holds (a page) only if it also
	// returns the id of the last record it covered; see [ReplayStore.Since]. What
	// bounds a wave is therefore the pieces; what the retention bounds is how much
	// there is to read. The ring buffer has no default size: [NewRingBuffer] keeps
	// what you ask for. The KV store keeps its index up to [MaxKVReplayIndex]
	// (65,536 events) by default and its records for
	// [KVReplayStoreConfig.TTL] (0, no expiry, by default): a client that was away
	// longer than the index covers gets a fresh start. After a restart the ring,
	// and the KV store without a shared Counter, start ids at 1: an older
	// Last-Event-ID is a position in the new log, a fresh start past its newest.
	// After a network blip the clients read their own gaps, concurrently, outside
	// every lock: one read per piece, and with the KV store one Get per event read.
	//
	// A wave costs CPU and store load, not memory: N clients each D events behind
	// make N times D record reads, concurrently, and with a networked KV store
	// N times D round trips, so the KV's throughput bounds how fast the wave is
	// served (in-memory KV, 200 clients 100,000 events behind: 20 million reads in
	// 17 s of wall time, about 0.9 us an event). Nothing of that is under the
	// publish lock. A limit on what a client may be sent, or batched KV reads,
	// would bound it further.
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
// A subscriber's queue fills only when its drain goroutine is held up. On std
// a write blocks until the client has read, so a slow client fills it and the
// slow-subscriber policy runs. On epoll, io_uring and Adaptive over HTTP/1.1 a
// write queues and returns, so the drain waits for the client itself: once per
// megabyte it writes (not per event) it looks at how much of the response is
// unsent, and when that is more than 4 MiB it waits until the client has read
// it down to 1 MiB, the marks of [Client.Send]. The queue then fills and the
// policy runs (the default, no OnSlowSubscriber, is [BrokerPolicyClose] with a
// store and [BrokerPolicyDrop] without one: see [BrokerConfig.OnSlowSubscriber]);
// what the engine holds for one subscriber is the 4 MiB mark plus the megabyte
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
// default of a Broker without a store, Drop, discards the events of a client
// that cannot keep up, silently; a Broker with a store closes that client, and
// it reconnects and is caught up. On std and over HTTP/2 the drain adds no wait.
//
// A Broker is resumable when [BrokerConfig.ReplayStore] is set: a client that
// reconnects with a Last-Event-ID gets what it missed, once, however many
// clients are connected; see there for the exact rules and their cost.
type Broker struct {
	// The fields up to closedSubscribers are the ones a Broker without a store
	// uses, at the offsets they have without replay; the replay fields follow
	// them (see TestBrokerLayoutHotFields).
	cfg brokerSettings

	mu          sync.RWMutex
	subscribers map[*Client]*brokerSubscriber
	closed      bool
	// hasStore is true when a replay store is configured. It sits next to mu and
	// subscribers, so the one test per publish that picks the loop reads a line
	// the publish touches anyway.
	hasStore bool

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

	// The replay fields. Nothing below is read or written by a Broker without a
	// store.

	// store is BrokerConfig.ReplayStore.
	store ReplayStore

	// pubMu makes "record, then enqueue to every subscriber" one step for a
	// publisher. Publishers take it exclusively, a catching-up subscriber shared
	// for the compare that lets it go live. It is used only when there is a
	// store. Lock order: pubMu, then mu.
	pubMu sync.RWMutex

	// replayErrors counts failures of the replay store (see ReplayErrors).
	replayErrors atomic.Uint64

	// recorded counts the events recorded so far. It is incremented under
	// pubMu (exclusive) after a successful Append, so while a catching-up
	// subscriber holds pubMu shared it cannot change: it is how the subscriber
	// knows that what it has read is everything the store holds.
	recorded atomic.Uint64

	// lastID is the id of the last event recorded, set with recorded under pubMu
	// (exclusive) and read under pubMu (shared): the fence a catching-up
	// subscriber notes when it goes live.
	lastID string

	// pager is the store's piecewise read when it has one (the in-tree stores
	// do), nil for a store that has only Since.
	pager pagedStore
}

// brokerSettings are the BrokerConfig fields a Broker uses, in the order and
// with the sizes BrokerConfig had before ReplayStore was added, so that the
// Broker's other fields stay where they were.
type brokerSettings struct {
	SubscriberBuffer          int
	OnSlowSubscriber          func(c *Client, pe *PreparedEvent) BrokerPolicy
	SlowSubscriberConcurrency int
}

type brokerSubscriber struct {
	queue chan *PreparedEvent
	done  chan struct{}
	// closing guards close(queue): the first closeQueue sets it and closes, a
	// later one returns at once (close-of-closed-channel is a runtime panic).
	// Every path that closes the queue (removeSubscriber, from a slow-disconnect
	// goroutine, the drain's exit or the unsubscribe closure, and Broker.Close)
	// first deletes the subscriber from the map under mu, and only the one that
	// found it there goes on, so in practice one caller reaches closeQueue; no
	// caller relies on a second one waiting for the first to finish, as a
	// sync.Once makes it (a CAS flag keeps the record at 32 bytes with rs).
	closing atomic.Bool

	// rs is the replay state of a subscriber of a Broker with a store, nil
	// otherwise (the last field: a Broker without a store never reads it).
	rs *replayState
}

// catchUpTailOverflows is the number of consecutive tail overflows, with no
// going live between them, at which the subscriber goes to the slow-subscriber
// policy. The first catchUpTailOverflows-1 send it back to the catch-up; the
// catchUpTailOverflows-th is the policy's.
const catchUpTailOverflows = 8

// catchUpReadCap is the number of store reads a catch-up may make past its
// backlog, without going live, before the slow-subscriber policy runs (see
// catchUpOverCap), when the backlog took one read. A longer backlog adds the
// reads it took: the events published while it is read take reads in
// proportion to it, for a client that keeps up as for one that does not.
const catchUpReadCap = 32

// replayState is what a subscriber of a Broker with a store carries. Every such
// subscriber has one (the publishers read catchingUp and pending on all of them);
// only a replaying one has a stopCh.
type replayState struct {
	// replay is set when the client reconnected with a Last-Event-ID and the
	// store gave a first read: the drain first catches the client up from the
	// store (catchUp), then reads the queue. Immutable after the subscriber is made.
	replay bool

	// tailOverflows counts the tail overflows of this catch-up since the
	// subscriber was last live: the times a recorded publish found the queue
	// full during a tail and sent the subscriber back to catching up (fanOut).
	// At catchUpTailOverflows-1 the next one goes to the slow-subscriber policy
	// instead, so the count stops there. It is written by fanOut under pubMu
	// exclusive and reset by the drain, under pubMu shared, when the subscriber
	// goes live (the catch-up has no tail, or endTail finds no overflow). A plain
	// field: the live publish path never touches it. It sits in the padding
	// after replay, the only padding in the record: the record stays 96 bytes
	// and no other field moves.
	tailOverflows uint8

	// first and seen are the first read of the store, made by Subscribe: the
	// events after the client's Last-Event-ID and the value of Broker.recorded
	// before the read. Read only by the drain, which drops them when it has
	// written them.
	first replayPage
	seen  uint64

	// catchingUp is true from the registration of a replay subscriber until its
	// drain has written everything the store holds and goes live. While it is
	// set, recorded publishes skip the subscriber (their events are in the
	// store, which the drain reads), so the replay never takes a slot of the
	// live queue and the slow-subscriber policy does not apply to it (it
	// applies in the tail, see inTail). It is set before the subscriber is
	// registered and cleared only under pubMu.RLock, which excludes the
	// publishers that read it.
	catchingUp atomic.Bool

	// stopped is set, and stopCh closed, when a replaying subscriber is removed
	// or the Broker closes. A drain that is catching up stops at the next chunk
	// and cancels the store call it is in.
	stopped atomic.Bool
	stopCh  chan struct{}

	// pending is set, under pubMu, by a recorded publish that found the queue
	// full and handed the subscriber to the slow-subscriber callback, and is
	// cleared when the callback has run and its decision is carried out. While
	// it is set, later recorded publishes skip the subscriber: if the decision
	// is to close it, an event that overtook the one that did not fit would move
	// the client's Last-Event-ID past a hole that its reconnect never replays.
	pending atomic.Bool

	// inTail is set, with catchingUp cleared, when a replaying subscriber goes
	// live with a fence ahead of its cursor: the drain still reads the store up
	// to the fence (readToFence) while the publishers queue for it. A recorded
	// publish that finds its queue full then neither drops the event nor runs
	// the policy, the first catchUpTailOverflows-1 times in a row (the next one
	// runs the policy, see tailOverflows): it sets catchingUp again (fanOut,
	// under pubMu), and the drain,
	// once at the fence, discards the queue and catches up from the fence
	// (endTail). Set and cleared by the drain under pubMu shared (cleared after
	// endTail's barrier once catchingUp is set again); read by the publishers
	// only when the queue is full. It sits in the padding before
	// skipped: the record stays 96 bytes, catchingUp and pending keep their
	// offsets.
	inTail atomic.Bool

	// skipped counts the recorded publishes that skipped the subscriber while
	// pending was set (fanOut, under pubMu). settleSlow reads and clears it
	// with pending, under pubMu shared, and adds it to Broker.DroppedEvents when
	// the callback answered Drop.
	skipped atomic.Uint64
}

// closeQueue closes s.queue exactly once, regardless of how many
// callers reach this method.
func (s *brokerSubscriber) closeQueue() {
	if !s.closing.CompareAndSwap(false, true) {
		return
	}
	if rs := s.rs; rs != nil && rs.stopCh != nil {
		rs.stopped.Store(true)
		close(rs.stopCh)
	}
	close(s.queue)
}

// closeSlowSubscriber is the default OnSlowSubscriber of a Broker with a
// ReplayStore. It is a package-level function, so setting it allocates nothing.
func closeSlowSubscriber(*Client, *PreparedEvent) BrokerPolicy {
	return BrokerPolicyClose
}

// NewBroker constructs a Broker with the provided config. A Broker with a
// [BrokerConfig.ReplayStore] and no [BrokerConfig.OnSlowSubscriber] closes a
// slow subscriber by default; one without a store drops.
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
	if cfg.ReplayStore != nil && cfg.OnSlowSubscriber == nil {
		// A Broker with a store closes a slow subscriber by default: the client
		// reconnects with its Last-Event-ID and is caught up from the store.
		// The callback is set here, before the config is copied, so that the
		// fan-out loops see an ordinary policy.
		cfg.OnSlowSubscriber = closeSlowSubscriber
	}
	b := &Broker{
		cfg:         brokerSettings{cfg.SubscriberBuffer, cfg.OnSlowSubscriber, cfg.SlowSubscriberConcurrency},
		subscribers: make(map[*Client]*brokerSubscriber),
		slowSema:    sema,
		store:       cfg.ReplayStore,
		hasStore:    cfg.ReplayStore != nil,
	}
	b.pager, _ = cfg.ReplayStore.(pagedStore)
	return b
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
// When [BrokerConfig.ReplayStore] is set and c carries a Last-Event-ID
// ([Client.LastEventID]), c is caught up from the store: the events recorded
// after that id are written to it, in order and once each, and when it has
// caught up it receives the live ones. The replay has no gap and no
// duplicate however many events are published while it is written, and the
// live events that arrive meanwhile are not queued for c (they are in the
// store, which the catch-up reads), so the slow-subscriber policy does not
// apply to the catch-up. There are two exceptions. After 32 reads of the store
// past the backlog (and past as many reads as the backlog took) without going
// live, the policy runs. During the last read of
// the catch-up, while the publishers already queue for c, a full queue sends c
// back to the store seven times, and the eighth time in a row the policy runs.
// The policy is Close by default, which ends the stream, and Drop loses events
// only in the last read (see [BrokerConfig.ReplayStore], "Slow subscribers").
// What holds after c is live is the policy as for any
// subscriber: with a store the default is [BrokerPolicyClose], which loses
// nothing within the store's retention for a client that has received an event,
// and Drop after the client is live stays lossy by contract. An id the
// store does not know ([ErrLastIDUnknown]) is a fresh start: live events only;
// a store read that fails otherwise ends the stream (see
// [BrokerConfig.ReplayStore]), and nothing is subscribed. Without a store the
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
	var rs *replayState
	if b.hasStore {
		var ok bool
		if rs, ok = b.replayStart(c); !ok {
			return func() {}
		}
	}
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
		rs:    rs,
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

// replayStart makes the replay state of a subscriber of a Broker with a store.
// A client with a Last-Event-ID gets one read of the store here, outside every
// lock; the drain writes it and then keeps reading until it has caught up
// (catchUp), and the subscriber is registered as catching up: the publishers skip
// it until then. An id the store does not know (ErrLastIDUnknown) is a fresh
// start: the subscriber is registered live at once, with no replay. Any other
// failure of that read ends the stream (counted in ReplayErrors) and registers
// nothing. It reports false then, and when the Broker is closed or c is already
// subscribed (no read is made), or the client is gone.
func (b *Broker) replayStart(c *Client) (*replayState, bool) {
	if c.lastEventID == "" {
		return &replayState{}, true
	}
	b.mu.RLock()
	skip := b.closed
	if !skip {
		_, skip = b.subscribers[c]
	}
	b.mu.RUnlock()
	if skip {
		return nil, false
	}
	seen := b.recorded.Load()
	pg, err := b.readStore(c.Context(), c.lastEventID)
	if err != nil {
		if errors.Is(err, ErrLastIDUnknown) {
			return &replayState{}, true // an id the store does not know: a fresh start
		}
		if c.Context().Err() != nil {
			return nil, false // the client is gone: no subscriber, nothing counted
		}
		// The store cannot say what the client missed. Going live would send
		// it events past that range, and its reconnect, from the last of them,
		// would skip the range for good. The stream ends instead, as a failed
		// read later in the catch-up ends it (catchUpFailed): the client
		// reconnects from the same Last-Event-ID. Before the stream has
		// started, Close leaves the response to the start, which writes the
		// headers, the retry line and its end, nothing more.
		b.replayErrors.Add(1)
		c.cancel()
		_ = c.Close()
		return nil, false
	}
	rs := &replayState{replay: true, first: pg, seen: seen, stopCh: make(chan struct{})}
	rs.catchingUp.Store(true)
	return rs, true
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
// unchanged. A subscriber of a Broker with a store that replays first catches
// up (catchUp, whose writes wait for the client the same way, see
// writeEvents) and then runs the same loop as any other.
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
	if rs := s.rs; rs != nil && rs.replay && !b.catchUp(c, s) {
		return
	}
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

// replayChunk is the number of replayed events the drain writes, and flushes,
// at once.
const replayChunk = 64

// replayPageSize is the number of events a catch-up reads from the store at a time
// when the store can limit a read: it bounds the memory a reconnecting
// subscriber holds, whatever the store retains.
const replayPageSize = 256

// replayPage is one read of the store.
type replayPage struct {
	events []Event
	// last is the id of the last record the read covered (the id of the last
	// event, or, for a store that skips a record it cannot return, of the last
	// record it looked at), the cursor of the next read.
	last string
	// more is true when the store holds records after last that the read did
	// not cover because of the limit.
	more bool
	// noProgress is set for a store read with Since only: the read did not move
	// past the cursor (see readStore).
	noProgress bool
}

// pagedStore is implemented by the in-tree stores: Since with an upper bound on
// the records it reads (limit <= 0: all of them). A store that does not have it
// is read with Since, whole.
type pagedStore interface {
	sinceLimit(ctx context.Context, lastID string, limit int) (replayPage, error)
}

// errReplayNoID is what a catch-up makes of a store whose Since returns an event
// with no id: the next cursor would be empty, which means "no checkpoint".
var errReplayNoID = errors.New("sse: replay store returned an event with no id")

// errReplayNoProgress is a store whose Since does not move past lastID: what it
// returned ends at the id it was asked from.
var errReplayNoProgress = errors.New("sse: replay store did not move past the last-event-id it was asked for")

// errReplayFence is a store that, asked for the events up to the one that was
// last recorded when a catch-up went live, ends before it.
var errReplayFence = errors.New("sse: replay store does not hold the last recorded event")

// readStore reads the store after cursor: a piece of it when the store can limit
// a read, the whole of it otherwise.
func (b *Broker) readStore(ctx context.Context, cursor string) (replayPage, error) {
	var pg replayPage
	var err error
	if b.pager != nil {
		pg, err = b.pager.sinceLimit(ctx, cursor, replayPageSize)
	} else {
		pg.events, err = b.store.Since(ctx, cursor)
		if err == nil && len(pg.events) > 0 {
			dropped := false
			if pg.events[0].ID == cursor {
				pg.events = pg.events[1:] // a store whose Since includes lastID: the client has it
				dropped = true
			}
			if n := len(pg.events); n > 0 {
				pg.last = pg.events[n-1].ID
			}
			// The read did not move past the cursor: the same page again, or only
			// the cursor's own event. That is no failure where nothing is known to
			// follow the cursor (a client that missed nothing, at an inclusive
			// store's head); readToFence, which knows events follow it, takes it
			// for one.
			pg.noProgress = (dropped && len(pg.events) == 0) || (pg.last != "" && pg.last == cursor)
			if pg.noProgress {
				// Such a read holds only events the client already has: it is an
				// empty read, whatever it was asked by.
				pg.events, pg.last = nil, ""
			}
		}
	}
	if err == nil && len(pg.events) > 0 && pg.events[len(pg.events)-1].ID == "" {
		err = errReplayNoID
	}
	return pg, err
}

// replayWriter is what a catch-up writes with: the chunk it formats the events
// into and, on a paced stream, how many bytes it may still write before it looks
// at how far its client is behind (see drainPaced).
type replayWriter struct {
	buf []byte
	one []byte // one event at a time, in a scratch reused for every event
	// paced is drain's own condition for drainPaced; left counts down from
	// paceEvery as drainPaced's does.
	paced bool
	left  int64
	// wrote is set once the catch-up has written an event.
	wrote bool
}

// newReplayWriter is the writer of one catch-up of c.
func (b *Broker) newReplayWriter(c *Client) replayWriter {
	return replayWriter{
		paced: c.paced && (paceDefaultPolicy || b.cfg.OnSlowSubscriber != nil),
		left:  paceEvery.Load(),
	}
}

// writeEvents writes events to c, replayChunk at a time, and reports false when
// the subscriber was stopped or a write failed.
//
// Each chunk is written as the live drain writes an event (Client.writePrepared):
// before the stream has written its headers the write waits for them
// (awaitStart, celeris#1595), so a replay is never ahead of the status line, even
// for a Client subscribed from OnConnect. On a paced stream the catch-up waits
// for its client as drainPaced does: once per paceEvery bytes it looks at the
// client's backlog (Client.waitForClient) and waits while more than paceHigh
// are unsent (a chunk ends early where a look is due), so what the engine holds
// for a catching-up subscriber is bounded by the high mark, paceEvery and an
// event, as for a live one, not by the 64 MiB at which it cuts the stream. The publishers skip a catching-up subscriber, so the wait fills no
// queue: a client slower than the feed stays in the catch-up, reading the store.
func (b *Broker) writeEvents(c *Client, s *brokerSubscriber, w *replayWriter, events []Event) bool {
	for len(events) > 0 {
		if s.rs.stopped.Load() {
			return false
		}
		w.buf = w.buf[:0]
		n := 0
		for n < len(events) && n < replayChunk {
			w.one = formatEvent(w.one, &events[n])
			w.buf = append(w.buf, w.one...)
			n++
			if w.paced && int64(len(w.buf)) >= w.left {
				// A chunk ends where the next look is due, so that what is
				// written between two looks is paceEvery and an event, as in
				// drainPaced, however large the events are.
				break
			}
		}
		if w.paced {
			w.left -= int64(len(w.buf))
			if w.left <= 0 {
				w.left = paceEvery.Load()
				if !c.waitForClient() {
					return false
				}
			}
		}
		if err := c.writePrepared(&PreparedEvent{bytes: w.buf}); err != nil {
			return false
		}
		w.wrote = true
		events = events[n:]
	}
	return true
}

// catchUp brings a reconnected client up to date from the store, then lets the
// drain go on with the live queue. The publishers skip a catching-up subscriber
// (what they publish is in the store), so the catch-up takes nothing from its
// queue and no policy applies to it, except past the cap on reads and in the
// tail (below). The drain loops: write the events read (the
// first read was Subscribe's, the later ones are made here, outside every lock),
// read again from the last one. Reads are pieces of at most replayPageSize events
// when the store can limit a read, so the memory a subscriber holds does not
// depend on how much the store retains. When a read returned the rest of the
// store and either nothing was recorded since it began (Broker.recorded is the
// same under pubMu, shared) or it was a short one, the subscriber goes live
// under pubMu, shared, noting the id of the last event recorded (the fence); the
// publishers enqueue to it from then on, so the queue holds exactly the events
// after the fence. It then reads the store, outside the lock, up to the fence,
// writes that, and goes on with the queue. Each recorded event after the
// client's id reaches it once, from the store or from the queue, never both and
// never neither (unless the eighth tail overflow in a row meets a policy answer
// of Drop, which loses the events that do not fit), and no publisher waits for a store read or a wire write: under
// the lock there is a compare and a flag.
//
// While the drain reads up to the fence (the tail, rs.inTail), a recorded publish
// that finds the queue full sets catchingUp again instead of dropping or running
// the policy; the drain then discards the queue (endTail) and goes on catching
// up from the fence. That happens at most catchUpTailOverflows-1 times in a row
// (rs.tailOverflows). The next publish that finds the queue full in a tail is
// handled as one for a live subscriber: the slow-subscriber policy runs (Close
// by default with a store). The count is reset when the subscriber goes live.
//
// The reads before the tail are bounded too. The backlog is the events in the
// store when the catch-up began: the reads up to the end of the store, or up to
// head, the id of the last event recorded then (read again while it is empty).
// Each read after that is counted in past, a local of this goroutine, and when
// it reaches catchUpReadCap plus backlogReads, the reads the backlog took, the
// policy runs (catchUpOverCap) before the next read. An answer that ends the
// subscription ends the catch-up. Drop, or a callback that panics, resets past
// and goes on. A tail resets past too, so that the count and rs.tailOverflows are
// independent: each bounds its own leg of the catch-up.
//
// A subscriber that takes events faster than they are recorded gets a short read
// after a number of reads that grows with the logarithm of its backlog (each pass
// finds the events recorded during the last one, fewer than it wrote); one that
// takes them slower stays in the catch-up, reading from the store, and loses
// nothing as long as the store retains what it has not read.
//
// It reports false when the subscriber was stopped (unsubscribed, Close, the
// client's context ended) or a write failed: the live queue is then not
// written either, since it would follow a gap in the ids, and the client
// resumes from the last id it received. A Since that fails ends the stream
// (endStream), so that the client reconnects from the last id it received and is
// caught up without a hole; one whose cursor has aged out of the store
// (ErrLastIDUnknown) makes the subscriber live from where it is, as a fresh
// start does.
func (b *Broker) catchUp(c *Client, s *brokerSubscriber) bool {
	ctx, cancel := context.WithCancel(c.Context())
	defer cancel()
	go func() {
		select {
		case <-s.rs.stopCh:
			cancel() // a store call in flight is not waited for
		case <-ctx.Done():
		}
	}()
	cursor := c.lastEventID
	w := b.newReplayWriter(c)
	pg, seen := s.rs.first, s.rs.seen
	s.rs.first = replayPage{}
	// The backlog is what the store held for this client when the catch-up began:
	// the events up to head, the id of the last event recorded then (when the
	// first read did not already reach the end of the store). The reads that
	// reach it are the backlog's; every read after it exists because events were
	// published during the catch-up, and those are counted against
	// catchUpReadCap. Both are locals: only this goroutine touches them.
	// backlogReads is the number of reads the backlog took after Subscribe's: the
	// reads past it may number as many again, plus catchUpReadCap. The events
	// published while a long backlog is read take reads in proportion to it, for a
	// client that keeps up as for one that does not.
	pastBacklog, head, past, backlogReads := !pg.more, "", 0, 0
	for first := true; ; first = false {
		if s.rs.stopped.Load() {
			return false
		}
		if !pastBacklog && head == "" {
			// The last event recorded by this Broker, read again until there is
			// one: a Broker that has recorded nothing yet (a store kept across a
			// restart) gets its head from its first Publish.
			b.pubMu.RLock()
			head = b.lastID
			b.pubMu.RUnlock()
		}
		if !first {
			if !pastBacklog {
				backlogReads++
			} else {
				if past >= catchUpReadCap+backlogReads {
					// catchUpReadCap reads past the backlog and still not live:
					// the same policy as the tail's. It goes on, with a fresh
					// count, unless the answer ended the subscription.
					if !b.catchUpOverCap(c, s, pg) {
						return false
					}
					past = 0
				}
				past++
			}
			seen = b.recorded.Load()
			var err error
			if pg, err = b.readStore(ctx, cursor); err != nil {
				return b.catchUpFailed(ctx, c, s, err, false)
			}
		}
		if !b.writeEvents(c, s, &w, pg.events) {
			return false
		}
		if pg.last != "" {
			cursor = pg.last
		}
		if !pastBacklog && head != "" {
			pastBacklog = pg.last == head
			for i := 0; !pastBacklog && i < len(pg.events); i++ {
				pastBacklog = pg.events[i].ID == head
			}
		}
		if pg.more {
			continue
		}
		pastBacklog = true // the read reached the end of the store
		b.pubMu.RLock()
		complete := b.recorded.Load() == seen
		if complete || (len(pg.events) < replayChunk && b.lastID != "") {
			fence := b.lastID
			tail := fence != "" && cursor != fence
			if tail {
				past = 0 // the tail has its own bound (tailOverflows): the two counts are independent
			}
			s.rs.inTail.Store(tail)
			s.rs.catchingUp.Store(false)
			if !tail {
				s.rs.tailOverflows = 0 // live with nothing to read up to
			}
			b.pubMu.RUnlock()
			if !tail {
				return !s.rs.stopped.Load() // caught up: nothing recorded by this Broker, or all of it written
			}
			// Recorded meanwhile, or the store gave less than it holds: the queue
			// has what follows the fence, the store the rest up to it.
			if !b.readToFence(ctx, c, s, &w, cursor, fence) {
				return false
			}
			if b.endTail(s) {
				return !s.rs.stopped.Load()
			}
			if s.rs.stopped.Load() {
				return false
			}
			// The queue overflowed during the tail and was discarded: what it
			// held, and what was published after it, is in the store after the
			// fence, which the drain has written. Catch up from there.
			cursor = fence
			continue
		}
		b.pubMu.RUnlock()
	}
}

// catchUpOverCap runs the slow-subscriber policy for a catch-up that has made
// catchUpReadCap reads past its backlog and is not live, and reports whether the
// subscription goes on. It is settleSlow, as for a full queue, run on the drain
// goroutine: the answer Close or Remove ends the subscription, as it does for a
// live subscriber (the same removeSubscriber, counters and client close), and
// the callback gets the last event the catch-up read. There is no event that did
// not fit, so Drop has nothing to drop: it is not counted in DroppedEvents, the
// subscriber stays, and the catch-up goes on. So does a callback that panics.
// The callback runs in a goroutine of its own, and the drain waits for its
// answer or for the end of the subscription, whichever comes first, so that a
// callback that unsubscribes (which waits for the drain) does not deadlock.
func (b *Broker) catchUpOverCap(c *Client, s *brokerSubscriber, pg replayPage) bool {
	var pe *PreparedEvent
	if n := len(pg.events); n > 0 {
		pe = NewPreparedEvent(pg.events[n-1])
	} else {
		pe = NewPreparedEvent(Event{})
	}
	policy := b.cfg.OnSlowSubscriber
	c.brokerRefs.Add(1) // settleSlow's goroutine ends it
	// The drain waits for the answer, or for the end of the subscription,
	// whichever comes first: a callback that unsubscribes c (which waits for
	// this drain) must not wait for a drain that waits for it.
	settled := make(chan struct{})
	go func() {
		defer close(settled)
		b.settleSlow(func(c *Client, pe *PreparedEvent) BrokerPolicy {
			if a := policy(c, pe); a != BrokerPolicyDrop {
				return a
			}
			return BrokerPolicy(255) // no arm of settleSlow: nothing dropped, nothing counted
		}, pe, []*Client{c}, []*brokerSubscriber{s}, false)
	}()
	select {
	case <-settled:
	case <-s.rs.stopCh:
	}
	return !s.rs.stopped.Load()
}

// endTail ends the tail of a catch-up (the read up to the fence) and reports
// whether the subscriber is live. When no recorded publish found its queue full
// meanwhile, the subscriber is live and the queue holds what follows the fence,
// in order. When one did (fanOut set catchingUp again, and offered nothing more
// after it), the queue is discarded and the drain catches up from the fence: the
// store holds every recorded event the queue held and those that followed. What
// a discarded queue held without an id (a PublishPrepared, or a Publish whose
// Append failed) is not written: a catching-up subscriber does not receive such
// events.
//
// Before the discard, b.mu taken and released once waits out every
// PublishPrepared that read catchingUp before the flip and has not sent yet (it
// holds b.mu shared from that read to its send): its send finds the queue full
// and the subscriber still in its tail, and skips it. A later one reads
// catchingUp set. So no event without an id lands in the queue after the
// discard, to be written after recorded events published after it. b.mu is
// taken alone here, as in removeSubscriber, and only after an overflow.
func (b *Broker) endTail(s *brokerSubscriber) bool {
	b.pubMu.RLock()
	back := s.rs.catchingUp.Load()
	if !back {
		s.rs.inTail.Store(false)
		s.rs.tailOverflows = 0 // live: the count of consecutive tail overflows starts again
	}
	b.pubMu.RUnlock()
	if !back {
		return true
	}
	b.mu.Lock()
	b.mu.Unlock() //nolint:staticcheck // SA2001: the empty critical section is the barrier
	s.rs.inTail.Store(false)
	for {
		select {
		case _, ok := <-s.queue:
			if !ok {
				return false // removed: the drain ends (stopped is set)
			}
		default:
			return false
		}
	}
}

// readToFence writes the events after cursor up to and including the one with the
// id fence, the last recorded when the subscriber went live; the queue holds the
// ones after it.
func (b *Broker) readToFence(ctx context.Context, c *Client, s *brokerSubscriber, w *replayWriter, cursor, fence string) bool {
	for cursor != fence {
		if s.rs.stopped.Load() {
			return false
		}
		pg, err := b.readStore(ctx, cursor)
		if err != nil {
			return b.catchUpFailed(ctx, c, s, err, true)
		}
		if pg.noProgress {
			// Events after the cursor are known to exist (the fence is beyond it),
			// and the read does not move past it: reading on would repeat for ever.
			return b.catchUpFailed(ctx, c, s, errReplayNoProgress, true)
		}
		if pg.last == "" {
			if w.wrote {
				// The store held events after the client's id and has nothing
				// after the last one written, before the fence: it does not hold
				// what it recorded (or it took an id past its newest for one it
				// knows, which the contract makes ErrLastIDUnknown). Going on with
				// the queue would write a hole or what was written already.
				return b.catchUpFailed(ctx, c, s, errReplayFence, true)
			}
			// Nothing after the client's id: a store of your own that returned
			// an empty read for an id past its newest; a fresh start, the queue
			// has what follows.
			return !s.rs.stopped.Load()
		}
		events, reached := pg.events, pg.last == fence
		for i := range events {
			if events[i].ID == fence {
				events, reached = events[:i+1], true
				break
			}
		}
		if !b.writeEvents(c, s, w, events) {
			return false
		}
		// A store of your own has no "more" to report: any page it returns is read
		// on from its last event, until the fence or an empty read.
		if !reached && !pg.more && b.pager != nil {
			return b.catchUpFailed(ctx, c, s, errReplayFence, true)
		}
		cursor = pg.last
		if reached {
			cursor = fence
		}
	}
	return !s.rs.stopped.Load()
}

// catchUpFailed handles a store that failed during a catch-up. A cursor that
// aged out of the store (ErrLastIDUnknown) is not a failure: the subscriber goes
// live from where it is (it is, already, when live is true). Any other failure is
// counted, unless the client or the subscription had ended, and ends the stream:
// going live would leave a hole that neither side can see, where a reconnect
// from the last id the client received is caught up without one.
func (b *Broker) catchUpFailed(ctx context.Context, c *Client, s *brokerSubscriber, err error, live bool) bool {
	if errors.Is(err, ErrLastIDUnknown) {
		if live {
			return !s.rs.stopped.Load()
		}
		return b.goLive(s)
	}
	if ctx.Err() != nil || s.rs.stopped.Load() {
		return false
	}
	b.replayErrors.Add(1)
	// The same two steps as BrokerPolicyClose: the handler sees its context end
	// and returns, and the stream is closed. The drain holds no lock.
	c.cancel()
	_ = c.Close()
	return false
}

// goLive ends a catch-up with nothing more to replay.
func (b *Broker) goLive(s *brokerSubscriber) bool {
	b.pubMu.RLock()
	s.rs.catchingUp.Store(false)
	s.rs.tailOverflows = 0
	b.pubMu.RUnlock()
	return !s.rs.stopped.Load()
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
	if b.hasStore {
		return b.publishRecorded(e)
	}
	pe := NewPreparedEvent(e)
	b.publishNoStore(pe)
	return pe
}

// publishRecorded records e and enqueues it to every subscriber in one
// critical section under pubMu, so the order of the ids is the order of
// delivery for every subscriber, and a replaying Subscribe sees each recorded
// event either in its replay or behind its registration. The slow-subscriber
// policy runs after the lock is released, so a slow callback does not hold the
// other publishers; from an event loop thread it runs in a goroutine of its own,
// as PublishPrepared's does.
func (b *Broker) publishRecorded(e Event) *PreparedEvent {
	pe, slowClients, slowStates := b.recordAndFanOut(e)
	if len(slowClients) > 0 {
		if conn.OnLoopThread() {
			go b.settleSlow(b.cfg.OnSlowSubscriber, pe, slowClients, slowStates, true)
		} else {
			b.settleSlow(b.cfg.OnSlowSubscriber, pe, slowClients, slowStates, true)
		}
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
	if id, err := b.store.Append(context.Background(), e); err != nil {
		// The store failed: the event still goes out, live, as it would
		// without a store, but not recorded and with no id, so the id the
		// client resumes from stays that of the last event that was recorded.
		b.replayErrors.Add(1)
		e.ID = ""
	} else {
		e.ID = id
		b.lastID = id
		b.recorded.Add(1)
	}
	pe := NewPreparedEvent(e)
	slowClients, slowStates := b.fanOut(pe)
	return pe, slowClients, slowStates
}

// ReplayErrors returns the cumulative number of times the
// [BrokerConfig.ReplayStore] failed: an Append that returned an error (the
// event was delivered live, unrecorded and without an id), a Since that
// returned an error other than [ErrLastIDUnknown], and a Since that, after the
// catch-up had written events, came back empty before the event recorded last
// when the subscriber went live (the store does not hold what it recorded); in
// the last two the stream was ended, so that the client reconnects from the last
// id it received. A subscriber whose client
// had gone away before its Since returned is not counted. Always zero without a
// store.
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
// must not do. A call that finds no slow subscriber is the same everywhere. A Broker without a
// store and without a policy drops, and a call that finds a slow subscriber
// of a Broker with a store and no policy runs the default Close like any
// callback: off a loop thread it waits for those Close goroutines (and, past
// the slow-subscriber concurrency cap, for a free slot), and on a loop thread
// it hands them to a goroutine of its own.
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
// Default OnSlowSubscriber == nil, on a Broker without a store, short-circuits
// without spawning any slow-path goroutines: events were already dropped at the
// non-blocking-send branch and no cleanup is required. A Broker with a store
// has a policy (Close) when none is set, and takes the slow path.
func (b *Broker) PublishPrepared(pe *PreparedEvent) {
	if pe == nil {
		return
	}
	// The loop is picked once per call: a Broker without a store runs the loop
	// below, which is the loop it ran before replay existed. Publish runs a copy
	// of it, publishNoStore, so that it tests for a store once: change both.
	if b.hasStore {
		b.publishPreparedStore(pe)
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
		go b.settleSlow(policy, pe, slowClients, slowStates, false)
		return
	}
	b.settleSlow(policy, pe, slowClients, slowStates, false)
}

// publishNoStore is the loop of PublishPrepared for a Broker without a store,
// copied so that Publish, which has tested for a store, calls it and does not
// test again in PublishPrepared. Keep it the same as that loop. The caller has
// checked that there is no store and that pe is not nil.
func (b *Broker) publishNoStore(pe *PreparedEvent) {
	policy := b.cfg.OnSlowSubscriber
	var slowClients []*Client
	var slowStates []*brokerSubscriber

	b.mu.RLock()
	for c, s := range b.subscribers {
		select {
		case s.queue <- pe:
		default:
			if policy == nil {
				// Default is BrokerPolicyDrop: nothing to clean up: the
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
		go b.settleSlow(policy, pe, slowClients, slowStates, false)
		return
	}
	b.settleSlow(policy, pe, slowClients, slowStates, false)
}

// publishPreparedStore is PublishPrepared's loop for a Broker with a store. A
// subscriber that is catching up is not offered a prepared event: it is
// live-only, and no policy may close a client that is being caught up because of
// it. It is the loop above plus that skip, kept apart so that the loop of a
// Broker without a store is not changed; it counts and settles as that loop
// does (DroppedEvents for a full queue with no policy: only a Broker without a
// store has none, as a store gives the default Close; settleSlow off an event
// loop thread, a goroutine of its own on one).
func (b *Broker) publishPreparedStore(pe *PreparedEvent) {
	policy := b.cfg.OnSlowSubscriber
	var slowClients []*Client
	var slowStates []*brokerSubscriber

	b.mu.RLock()
	for c, s := range b.subscribers {
		if s.rs.catchingUp.Load() {
			continue
		}
		select {
		case s.queue <- pe:
		default:
			if s.rs.inTail.Load() {
				// Still being caught up (the tail): skipped, as a catching-up
				// subscriber is, with no policy.
				continue
			}
			if policy == nil {
				b.droppedEvents.Add(1)
				continue
			}
			c.brokerRefs.Add(1)
			slowClients = append(slowClients, c)
			slowStates = append(slowStates, s)
		}
	}
	b.mu.RUnlock()

	if len(slowClients) == 0 {
		return
	}
	if conn.OnLoopThread() {
		go b.settleSlow(policy, pe, slowClients, slowStates, false)
		return
	}
	b.settleSlow(policy, pe, slowClients, slowStates, false)
}

// fanOut does PublishPrepared's non-blocking sends for a recorded publish; it
// is the same loop as there plus the pending mark (see brokerSubscriber), kept
// apart so that the loop of a Broker without a store is not changed. It counts
// as that loop does: a full queue with an explicit Drop callback is one event in
// DroppedEvents (a store Broker with no callback closes the subscriber instead). An event it does not offer a subscriber whose callback for an
// earlier event is still running (pending) is counted in rs.skipped and goes to
// DroppedEvents with that callback's answer when the answer is Drop (see
// settleSlow): the subscriber stays and has lost it, as a Broker without a
// store would have lost it to the full queue under that answer.
func (b *Broker) fanOut(pe *PreparedEvent) (slowClients []*Client, slowStates []*brokerSubscriber) {
	policy := b.cfg.OnSlowSubscriber
	b.mu.RLock()
	for c, s := range b.subscribers {
		if s.rs.catchingUp.Load() {
			// The drain reads this one from the store (catchUp).
			continue
		}
		if s.rs.pending.Load() {
			// An earlier event of this subscriber is waiting for its
			// policy: this one is dropped for it, as the earlier one was, and
			// is in the log for a reconnect.
			s.rs.skipped.Add(1)
			continue
		}
		select {
		case s.queue <- pe:
		default:
			if s.rs.inTail.Load() && s.rs.tailOverflows < catchUpTailOverflows-1 {
				// The drain is still writing the replay up to the fence: the
				// subscriber is caught up again from the store (endTail), so
				// nothing is dropped and no policy runs, and nothing later is
				// offered to it. The catchUpTailOverflows-th overflow in a row
				// is not sent back: it goes to the policy below, as a full
				// queue of a live subscriber does, so that a subscriber that
				// never gets live is closed and does not read the store for as
				// long as the publishers keep their rate.
				s.rs.tailOverflows++
				s.rs.catchingUp.Store(true)
				continue
			}
			if policy == nil {
				b.droppedEvents.Add(1)
				continue
			}
			s.rs.pending.Store(true)
			c.brokerRefs.Add(1)
			slowClients = append(slowClients, c)
			slowStates = append(slowStates, s)
		}
	}
	b.mu.RUnlock()
	return slowClients, slowStates
}

// settleSlow applies the slow-subscriber policy to the subscribers whose queue
// was full at a Publish and waits for the callbacks and their unregistrations:
// the tail of [Broker.PublishPrepared]. recorded is true for a recorded publish
// that marked them pending (fanOut): the mark is cleared when the decision is
// carried out, and the events skipped meanwhile are counted with it.
func (b *Broker) settleSlow(policy func(*Client, *PreparedEvent) BrokerPolicy, pe *PreparedEvent, slowClients []*Client, slowStates []*brokerSubscriber, recorded bool) {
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
			// answer is the callback's decision; it keeps a value no policy has
			// when the callback panicked (the subscriber stays registered and
			// receiving).
			answer := BrokerPolicy(255)
			if recorded {
				// After the decision (and after a panic in the callback, which
				// runs first: deferred calls run last to first). The mark is
				// cleared, and the events fanOut skipped while it was set are
				// read, under pubMu shared, which excludes the recorded publishes
				// that set and read both: each skipped event is counted once,
				// under this answer. A Drop keeps the subscriber, which has lost
				// them, so they are dropped events; a Remove or a Close ends the
				// subscription, and a panic decided nothing, so they are not.
				defer func() {
					b.pubMu.RLock()
					state.rs.pending.Store(false)
					n := state.rs.skipped.Swap(0)
					b.pubMu.RUnlock()
					if answer == BrokerPolicyDrop && n > 0 {
						b.droppedEvents.Add(n)
					}
				}()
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
			answer = policy(c, pe)
			switch answer {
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
// subscribers' queues refused under [BrokerPolicyDrop]: the default of a Broker
// without a [BrokerConfig.ReplayStore], when [BrokerConfig.OnSlowSubscriber] is
// nil, and each time the callback answered Drop. A Broker with a store closes
// instead when the callback is nil (see [Broker.ClosedSubscribers]). It is the
// Broker-wide counterpart of [Client.DroppedEvents]: one count for every
// subscriber, one per event and subscriber. On the native engines a Broker
// without a store drops the events of a client that cannot keep up in exactly
// this way (see [Broker]), so a rising count is the operator's sign of such a
// client; with a store the sign is [Broker.ClosedSubscribers]. An event refused
// while the callback answered [BrokerPolicyRemove] or [BrokerPolicyClose], or
// panicked ([Broker.CallbackPanics]), is not counted here.
//
// With a [BrokerConfig.ReplayStore] the count is the same: a full queue under
// Drop, from [Broker.Publish] and [Broker.PublishPrepared] alike. A recorded
// Publish does not offer an event to a subscriber whose callback for an earlier
// event is still running (see [BrokerConfig.ReplayStore], "Slow subscribers");
// such events are counted with that callback's answer, here when it is Drop. A
// subscriber that is catching up from the store is not offered live events
// either, but it reads them from the store: they are not dropped and not
// counted. Nor is an event that found the queue full while the drain read the
// store up to the fence, the first seven times in a row (see
// [BrokerConfig.ReplayStore], "Slow subscribers"): it is read from the store
// again, or, with no id, skipped. The eighth time the policy runs, and under
// Drop the events that do not fit are counted here. A Drop answered after 32
// reads past the backlog loses nothing and is not counted.
func (b *Broker) DroppedEvents() uint64 {
	return b.droppedEvents.Load()
}

// RemovedSubscribers returns the cumulative number of subscribers the
// OnSlowSubscriber callback removed ([BrokerPolicyRemove]).
func (b *Broker) RemovedSubscribers() uint64 {
	return b.removedSubscribers.Load()
}

// ClosedSubscribers returns the cumulative number of subscribers closed under
// [BrokerPolicyClose]: by the OnSlowSubscriber callback, or by the default of a
// Broker with a [BrokerConfig.ReplayStore] when no callback is set. With a
// store that includes a subscriber whose catch-up overflowed its queue eight
// times in a row, or reached the cap on reads past its backlog without going
// live (see [BrokerConfig.ReplayStore], "Slow subscribers").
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
