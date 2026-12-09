package sse

import (
	"context"
	"errors"
)

// ErrLastIDUnknown is returned by [ReplayStore.Since] when the supplied
// lastID is non-empty but the store cannot interpret it (malformed,
// aged out of retention, or never recorded). A [Broker] treats this as
// "fresh start": the subscriber gets live events only and nothing is
// replayed. It is not counted by [Broker.ReplayErrors]. The original
// Last-Event-ID header value remains observable via [Client.LastEventID].
//
// Any other error from Since ends the stream after the headers and the retry
// line, with nothing more written, and the client reconnects from the same
// Last-Event-ID. A store that prefers a fresh start to that when it fails
// returns ErrLastIDUnknown (or an error that wraps it) for its own failures.
var ErrLastIDUnknown = errors.New("sse: last-event-id unknown to replay store")

// ReplayStore persists the events a [Broker] publishes and serves them back
// to a subscriber that reconnects. Set it as [BrokerConfig.ReplayStore]; a
// store belongs to one Broker, which is one topic.
//
// Implementations:
//   - [NewRingBuffer]: in-memory, fixed-size; bounded memory; lost on
//     process restart.
//   - [NewKVReplayStore]: backed by a [store.KV] (memory / Redis /
//     Postgres / Memcached); durable across restarts when the underlying
//     KV is durable. Its Since lists only the events that store itself
//     appended, so a client that reconnects to another process does not
//     resume from this one's log.
//
// The Broker calls Append for one event at a time, from the publish lock, so
// the order of the ids is the order of delivery. It calls Since from the
// goroutines of the subscribers that are catching up, outside every lock, so
// Since calls overlap each other and Append calls. Both have to be safe for
// concurrent use. The Broker has no timeout of its own for either call (it
// passes context.Background() to Append, and a context that ends with the
// client or the subscription to Since, which a store should honour): a slow
// Append delays every publisher (see [BrokerConfig.ReplayStore]).
//
// A catch-up reads Since again from the id of the last event the previous call
// returned, until it has all the events recorded when the subscriber went live
// (the fence, see [BrokerConfig.ReplayStore]), so the id of every event Since
// returns has to be the id Append returned for it (a store that returns an event
// with no id ends the catch-up, as a failed Since does), and ids have to sort in
// append order in the store's own sense of "after". A Since that returns a page,
// fewer events than the store holds, with a nil error, is read on from the last
// event it returned, until the fence or an empty read (an empty read before the
// fence, after the catch-up has written events, is a store that does not hold
// what it recorded: the stream ends, as for a failed Since); the in-tree stores
// do that internally (256 at a time), so that a
// client far behind does not make the server hold everything after its id at
// once. A store of your own that returns everything holds, per reconnecting
// client, everything after its id: bound that by the retention, or return pages.
type ReplayStore interface {
	// Append records the event and returns the canonical ID the Broker
	// writes on the wire. Implementations SHOULD ignore e.ID and assign their
	// own monotonically increasing ID. The event must be visible to every
	// Since call that starts after Append returns (a store that records in
	// the background cannot give a subscriber a replay without a gap).
	//
	// e's strings can be another request's strings, views valid only
	// until Append returns (a handler that publishes c.Param or c.Query).
	// A store that keeps them past Append must keep its own copy, as
	// [NewRingBuffer] does; [NewKVReplayStore] encodes the event before
	// Append returns.
	Append(ctx context.Context, e Event) (id string, err error)

	// Since returns every event appended strictly after lastID, in
	// append order. The Broker never calls it with an empty lastID.
	// Returns ErrLastIDUnknown if lastID is non-empty but cannot be
	// interpreted. On any other error the Broker discards what Since
	// returned with it. An id after the newest one the store has recorded, or
	// one whose next events it no longer holds, is unknown: Since returns
	// ErrLastIDUnknown, not an empty read (the Broker would take the client for
	// caught up, and events recorded after that id during the catch-up would
	// reach it twice or end the stream).
	//
	// A store may return fewer events than it holds (a page), if the events it
	// returns are the first ones after lastID, in order: the Broker reads on from
	// the last of them.
	//
	// What Since returns should move past lastID. A read whose last event is
	// lastID itself (the same page again, or an event at lastID only) holds only
	// events the client already has: the Broker takes it for an empty read and
	// writes none of it. When events are known to follow lastID (the read up to the
	// fence) it is a failed read instead, counted in [Broker.ReplayErrors], and the
	// stream ends, so that a store that repeats a page cannot make the Broker
	// loop. An event at lastID that leads a longer page is dropped (the client has
	// it).
	//
	// A store may skip an event it can no longer return (the KV store skips one
	// whose record has expired by its TTL or been evicted, and returns the rest
	// with no error): a replay then has a hole in the middle that neither the
	// Broker nor the client can see, an event from a period longer than the TTL
	// ago. A ring buffer has no such hole: an event it has dropped is before the
	// oldest it keeps, and a cursor before that is ErrLastIDUnknown.
	Since(ctx context.Context, lastID string) ([]Event, error)
}
