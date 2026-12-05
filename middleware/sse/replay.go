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
// the order of the ids is the order of delivery. It calls Since for
// a subscriber under the same lock, so an Append never runs while a Since
// does, but several Since calls can overlap. Both have to be safe for
// concurrent use. The Broker has no timeout of its own for either call (it
// passes context.Background() to Append and the client's context to Since):
// a slow Append delays every publisher (see [BrokerConfig.ReplayStore]).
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
	// returned with it.
	Since(ctx context.Context, lastID string) ([]Event, error)
}
