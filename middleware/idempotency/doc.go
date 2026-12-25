// Package idempotency implements the HTTP Idempotency-Key request pattern for Celeris.
//
// [New] returns a middleware that deduplicates retried writes. When a request
// carries the header named by [Config.KeyHeader] (default "Idempotency-Key"),
// the middleware acquires an atomic lock via [KVStore], runs the handler once,
// persists the response, and replays it on subsequent requests with the same
// key. When the first response cannot be given again (it was
// streamed, or the handler took over the connection), a retry
// gets OnConflict.
// Concurrent duplicates return 409 Conflict (overridable via
// [Config.OnConflict]). Requests without the key header pass through unchanged.
//
// It buffers the response of a request it acts on, so such a request cannot
// stream. Skip the routes that stream.
//
// Install it with Server.Use, or on a group or route. Server.Pre runs
// before the handler is chosen, so the middleware cannot store the
// handler's response there. A retry then gets the OnConflict answer
// until the entry expires, also when the first request failed.
//
// A replay is the response the handler sent, Content-Type included: the type
// written with c.String, c.JSON or c.Blob is stored with the headers (as a
// content-type header) and a replay carries it. A response written with no
// type is replayed as it was written: a NoContent (a 204) as a NoContent, a
// Blob with an empty type as a Blob with an empty type. An entry stored by an
// earlier version holds no type: with a body it is replayed as
// application/octet-stream, as it was then; without one, as a NoContent. The
// stored entry's wire format is unchanged, so entries are read across a
// rolling deploy in both directions.
//
// Key types: [Config] controls all behaviour; [KVStore] is the store interface
// ([store.KV] + [store.SetNXer]); [NewMemoryStore] provides a sharded
// in-memory default suitable for single-instance deployments. For
// multi-instance deployments, supply a Redis-backed store and namespace it
// with [store.Prefixed]. Set [Config.BodyHash] to detect key reuse with
// different payloads (returns 422 on mismatch). [ErrStoreMissingSetNX] is
// returned by [New] when a provided store lacks atomic SetNX support.
//
// # Documentation
//
// Full guides and examples: https://goceleris.dev/docs/middleware-traffic
package idempotency
