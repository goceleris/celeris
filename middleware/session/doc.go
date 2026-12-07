// Package session provides server-side session management middleware for
// celeris.
//
// Sessions are identified by a cookie (default), header, or query parameter,
// and data is stored server-side in a pluggable [store.KV]. The built-in
// [NewMemoryStore] uses sharded maps with a background cleanup goroutine,
// suitable for single-instance deployments.
//
// Attach the middleware with defaults (in-memory store, 24 h sessions):
//
//	server.Use(session.New())
//
// Retrieve and mutate the session in downstream handlers via [FromContext]:
//
//	s := session.FromContext(c)
//	s.Set("user", "admin")
//	name, ok := s.Get("user")
//
// Modified sessions are saved automatically, before the response that carries
// the session cookie can reach the client (see "When the session is saved").
// Call [Session.Destroy] to invalidate a session, [Session.Regenerate] to
// issue a new session ID (required after any authentication state change to
// prevent session fixation), or [Session.SetIdleTimeout] to override the
// per-session idle window ("remember me" flows).
//
// # Value types
//
// Session data is JSON-encoded when it is saved. Within the request that
// calls [Session.Set] a value keeps its Go type; in a later request, loaded
// from the store, [Session.Get] returns float64 for every number, string for
// a string, bool for a bool, map[string]any for a map or a struct, and []any
// for a slice. A time.Time comes back as an RFC 3339 string, a []byte as a
// base64 string, and any value with a MarshalJSON or MarshalText method as
// what that method wrote.
//
// For integers, float64 values, strings and bools, [Session.GetInt],
// [Session.GetFloat64], [Session.GetString] and [Session.GetBool] return the
// same result in the request that stored the value and in a later one, so
// read those with them rather than by asserting the type of Get's result.
// They do not convert between kinds: GetString on a time.Time or a []byte
// returns "" in the request that stored it and the string form after a
// reload, and on a number it returns "" in both. GetInt returns 0 for a
// number that is not whole (1.5) or does not fit an int, and for a string.
// A float32 is the exception among numbers: GetFloat64 reads its float32
// digits in the request that stored it (0.1 reads 0.10000000149) and the
// shortest decimal after a reload (0.1). JSON keeps integers exact only up to
// 2^53; store a larger one, such as a 64-bit ID, as a string.
//
// # When the cookie is emitted
//
// celeris puts the response headers on the wire the moment a handler calls
// c.JSON, c.String, c.Blob or another body writer, so the session cookie
// cannot be added after the handler returns. The middleware therefore emits
// the Set-Cookie header (or, with a non-cookie [Extractor], the session-id
// response header) at the FIRST of: a mutation ([Session.Set],
// [Session.Delete], [Session.Clear], [Session.SetIdleTimeout]), an explicit
// [Session.Save], [Session.Regenerate] (which re-emits with the new ID),
// [Session.Destroy] (which emits the clearing cookie), or — when
// [Config.SaveUnmodified] is set — before the handler runs for a fresh
// session. Exactly one session Set-Cookie is ever present on a response.
//
// Mutate the session before writing the response body:
//
//	s := session.FromContext(c)
//	s.Set("user", id)           // cookie goes on the response here
//	return c.JSON(200, payload) // headers, cookie included, hit the wire
//
// A mutation made after the body was written still persists the session,
// but no cookie can reach the client. When that cookie would have changed
// what the client holds — a fresh session's id, a regenerated id, or the
// clearing cookie — the request is counted in [DroppedCookies] (and
// validation.SessionCookieDrops under -tags=validation) and the client
// starts a new session on its next request. Mutating a loaded session late
// is not counted: the client already holds that id and the data is saved
// under it; only the cookie's Max-Age refresh is lost.
//
// # When the session is saved
//
// With [Config.WriteBehind] false (the default) the store holds the session
// before any byte of the response that carries its cookie can reach the
// client, on every engine and protocol, for every response a handler or
// middleware sends through the Context (a panic that no recovery middleware
// catches is the exception, below). The first mutation registers the save
// with the response: it runs when the handler (or a middleware below this one)
// first sends the response, that is at c.JSON, c.String, c.Blob, c.NoContent,
// c.Redirect, a file method, the first write of a StreamWriter, Hijack or
// the upgrade of a WebSocket, just before the engine is given the first byte.
// A client that holds the cookie therefore finds the session on its next
// request, whatever the store's latency, and a response a middleware outside
// the session holds back with BufferResponse (compress, etag, cache) is saved
// when it is flushed. Several session middleware on one route (an application
// session and a flash session, with their own cookies and stores) are each
// saved before the send, in the order their first mutations registered them.
// A fresh session under [Config.SaveUnmodified] is registered before the
// handler runs, so it too is saved before the response is sent. A session that
// was changed but whose handler wrote no response is saved after the handler
// chain returns.
//
// What a handler changes after its response has left (a mutation after
// c.JSON, say) is saved after the chain returns: the client's response
// carries the session as it was when the response was sent, and the store
// holds the later change shortly after. A handler that detaches and answers
// from its own goroutine has the session saved when the handler returns or
// when that goroutine sends the response, whichever comes first, and the
// other finds nothing left to write. The goroutine must not change the
// session while the middleware saves it: a [Session] is not safe for
// concurrent use. A StreamWriter used for the first time after its request
// ended, without Detach, is invalid on every engine; the session does not guard
// against it.
//
// A handler panic. With a recovery middleware outside the session, the
// recovery middleware's answer is a response like any other: the session as
// the panicking handler left it, possibly half changed, is saved before that
// answer is sent (one store write; before v1.6.0 the panic left it unsaved).
// With no recovery middleware the router answers the panic itself, directly: that
// 500 carries the session cookie emitted at the first mutation, and the session
// is not saved. Install recovery outside the session if that matters.
//
// With [Config.WriteBehind] true the save is enqueued when the response is
// first sent, and a change made after the response is enqueued again: a request
// that changes the session on both sides of its response makes two store
// writes.
//
// When the save fails (store.Set or JSON encoding), the send is refused: the
// response method returns the error and writes nothing, the session cookie
// emitted earlier in the request for an id the store never received (a fresh
// session's, or the new id after [Session.Regenerate]) is taken back off the
// response, and the error goes to [Config.ErrorHandler], which answers as for
// any other error. A loaded session's own id stays on the response: it is still
// valid server-side. A handler that drops the error from its response method
// gets the same answer. The exception is a detached handler: the response has
// already gone back, so the ErrorHandler cannot answer it. Over HTTP/1.1 the
// goroutine can still send with headers captured before the save and get a 200
// with a cookie for an id the store never received; on the std and HTTP/2
// engines it gets an empty 200 and no cookie. Before this change the cookie
// went out on every such response, so this is better than main.
// With [Config.WriteBehind] the save cannot fail
// synchronously (the store error reaches ErrorHandler later, with a nil
// Context) and the cookie stays.
//
// [CookieExtractor], [HeaderExtractor], [QueryExtractor], and
// [ChainExtractor] control where the session ID is read from. For
// out-of-band access (admin tools, background jobs) use [NewHandler], which
// exposes the middleware via [Handler.Middleware] and direct lookup via
// [Handler.GetByID]. Implement the [store.KV] interface to back sessions with
// any storage backend.
//
// # Documentation
//
// Full guides and examples: https://goceleris.dev/docs/data-stores
package session
