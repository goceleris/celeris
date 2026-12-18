package celeris

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/goceleris/celeris/internal/ctxkit"
)

// RequestCopy is a read-only copy of a request's values, made by
// [Context.Copy] for a goroutine that keeps reading the request after the
// handler returns. It shares no memory with the connection's buffers or with
// the Context: every string it returns was copied, at the call of Copy, into
// one allocation of its own, so the strings, and the copy's own slices and map,
// stay valid for as long as the copy is kept, whatever the connection serves
// next. A value stored with [Context.Set] that is not a string is the one the
// handler stored (or, for the values middleware/jwt and middleware/session
// recycle, a snapshot of it), and it is valid only for as long as whoever
// stored it keeps it (see [Context.Copy]).
//
// It has no method that writes: no response method, no Next, Abort, Detach,
// StreamWriter, Hijack or Set. To keep writing the response, call
// [Context.Detach] before the handler returns.
//
// A RequestCopy may be read by several goroutines at once. Its methods that
// return a slice or a map return one of the caller's own.
type RequestCopy struct {
	method    string
	path      string
	fullPath  string
	rawQuery  string
	requestID string
	clientIP  string
	scheme    string
	host      string
	headers   [][2]string
	params    Params
	keys      map[string]any
	ctx       context.Context

	queryOnce sync.Once
	query     url.Values
}

// Copy returns a read-only copy of the request's values, for a goroutine that
// keeps reading the request after the handler returns. A Context is valid only
// until its handler returns; the copy's strings are valid for as long as it is
// kept (a stored value that is not a string: see below).
//
// The copy holds the method, the path, the route pattern ([Context.FullPath]),
// the raw query (parsed from the copy when [RequestCopy.QueryValues] first
// asks), the route parameters, every request header (the cookies are read
// from the copied Cookie header), the values stored with [Context.Set],
// [Context.SetString] and [Context.SetRequestID], and the request's
// [context.Context]. [Context.RequestID], [Context.ClientIP],
// [Context.Scheme] and [Context.Host] are taken at the call, because they
// depend on the trusted proxies and the connection, which are gone later.
//
// Every string is copied into one allocation, so nothing the copy returns
// points into the connection's receive buffer, which the next request reuses.
// That includes the values of type string stored with Set (and their keys).
// Any other value stored with Set is shared, not cloned: the copy's map is its
// own, but a pointer, a slice, a map or a struct in it is the same one the
// handler stored, and it is valid only for as long as whoever stored it keeps
// it. The in-tree middleware that give what they store back to a pool when the
// request ends say what a copy holds instead, a snapshot taken at the call:
// middleware/jwt's token and map claims are cloned, and middleware/session's
// session is a private snapshot of its ID and data, never saved: a call on it
// that would change it panics (after the snapshot's own data has been written,
// or before, for Save, Destroy and Regenerate; a Delete of a key it does not
// hold changes nothing and does not panic), and the live session is never
// affected. The change is written to the snapshot's map before the panic, and a
// copy may be read by several goroutines, so another reader can see it or the
// runtime can stop the process with "concurrent map read and map write"
// (misuse only). The snapshot's map is its own, but the values in it (maps,
// slices, pointers stored with Set) are shared with the live session, not
// cloned. Change the session before the handler returns, or Detach.
// A value you pool yourself and store with Set is held as the same pointer: do
// not give it back to your pool while a copy that holds it can still be read.
//
// The copy does not hold the request body, so that an upload is not held
// twice: copy what you need from [Context.Body] (or use [Context.BodyCopy])
// before the handler returns. It holds no form or multipart values either
// (the multipart files are removed when the Context is released).
//
// Call Copy before the handler returns. A Copy taken after that is a call on a
// Context kept past its handler, like any other: in a race or validation build
// it panics, and in other builds it may copy another request's values.
//
// Copy costs nothing unless it is called. A call makes three allocations (the
// copy, the strings, and the headers with the parameters). When values are
// stored it adds the copy's map, and one allocation for each stored string
// (a string stored with Set or SetString, and the request ID). A snapshot of a
// middleware's value adds its own: about 10 allocations and 300 ns for
// middleware/jwt's token and claims, 6 and 200 ns for a session of a few
// entries (darwin/arm64). On HTTP/2 the first call that asks for the
// request's context in a request makes it.
func (c *Context) Copy() *RequestCopy {
	if keptContextCheck {
		c.panicIfKept("Copy")
	}
	clientIP := c.ClientIP()
	scheme := c.Scheme()
	host := c.Host()
	c.stream.MaterializeHeaders()
	hdrs := c.stream.Headers

	// First pass: the size of every string, and how many keys there are.
	n := len(c.method) + len(c.path) + len(c.fullPath) + len(c.rawQuery) +
		len(c.requestID) + len(clientIP) + len(scheme) + len(host)
	for _, h := range hdrs {
		n += len(h[0]) + len(h[1])
	}
	for _, p := range c.params {
		n += len(p.Key) + len(p.Value)
	}
	nkeys := 0
	for k, v := range c.keys {
		n += len(k)
		if s, ok := v.(string); ok {
			n += len(s)
		}
		nkeys++
	}
	for k, v := range c.stringKeys {
		n += len(k) + len(v)
		nkeys++
	}
	if c.requestID != "" {
		n += len(RequestIDKey)
		nkeys++
	}

	// Second pass: copy every string into the one arena. Its capacity is
	// exact, so append never moves it and every string points into it.
	a := copyArena{buf: make([]byte, 0, n)}
	r := &RequestCopy{
		method:    a.put(c.method),
		path:      a.put(c.path),
		fullPath:  a.put(c.fullPath),
		rawQuery:  a.put(c.rawQuery),
		requestID: a.put(c.requestID),
		clientIP:  a.put(clientIP),
		scheme:    a.put(scheme),
		host:      a.put(host),
		ctx:       c.Context(),
	}
	if nh, np := len(hdrs), len(c.params); nh+np > 0 {
		// One slab for the headers and the parameters: a Param is two
		// strings, laid out as a [2]string.
		slab := make([][2]string, nh+np)
		for i, h := range hdrs {
			slab[i] = [2]string{a.put(h[0]), a.put(h[1])}
		}
		if nh > 0 {
			r.headers = slab[:nh:nh]
		}
		if np > 0 {
			ps := unsafe.Slice((*Param)(unsafe.Pointer(&slab[nh])), np)
			for i, p := range c.params {
				ps[i] = Param{Key: a.put(p.Key), Value: a.put(p.Value)}
			}
			r.params = ps
		}
	}
	if nkeys > 0 {
		// The same precedence as Context.Get and Context.Keys: Set, then
		// SetString, then SetRequestID.
		r.keys = make(map[string]any, nkeys)
		for k, v := range c.keys {
			if s, ok := v.(string); ok {
				v = a.put(s)
			} else if snap, keep := ctxkit.CopySnapshot(v); keep {
				// A value a middleware recycles when the request ends is
				// held as its snapshot (ctxkit.RegisterCopySnapshot).
				v = snap
			} else {
				continue
			}
			r.keys[a.put(k)] = v
		}
		for k, v := range c.stringKeys {
			if _, clash := c.keys[k]; !clash {
				r.keys[a.put(k)] = a.put(v)
			}
		}
		if c.requestID != "" {
			_, inKeys := c.keys[RequestIDKey]
			_, inStrings := c.stringKeys[RequestIDKey]
			if !inKeys && !inStrings {
				r.keys[a.put(RequestIDKey)] = r.requestID
			}
		}
	}
	return r
}

// copyArena copies strings into one byte slice whose capacity was sized for
// all of them; the slice is never written again after a string is taken from
// it.
type copyArena struct{ buf []byte }

func (a *copyArena) put(s string) string {
	if s == "" {
		return ""
	}
	start := len(a.buf)
	a.buf = append(a.buf, s...)
	return unsafe.String(&a.buf[start], len(s))
}

// Method returns the request method.
func (r *RequestCopy) Method() string { return r.method }

// Path returns the request path without the query string.
func (r *RequestCopy) Path() string { return r.path }

// FullPath returns the matched route pattern, as [Context.FullPath] did.
func (r *RequestCopy) FullPath() string { return r.fullPath }

// RawQuery returns the raw query string without the leading '?'.
func (r *RequestCopy) RawQuery() string { return r.rawQuery }

// Query returns the value of the named query parameter, the first when it
// repeats, as [Context.Query] does.
func (r *RequestCopy) Query(key string) string {
	if r.rawQuery == "" {
		return ""
	}
	return queryLookupSingle(r.rawQuery, key)
}

// QueryValues returns every value of the named query parameter, or nil. The
// query is parsed on the first call, as [Context.QueryValues] reads it: a pair
// that does not decode is dropped.
func (r *RequestCopy) QueryValues(key string) []string {
	if r.rawQuery == "" {
		return nil
	}
	r.queryOnce.Do(func() { r.query, _ = url.ParseQuery(r.rawQuery) })
	return slices.Clone(r.query[key])
}

// Param returns the value of the named route parameter.
func (r *RequestCopy) Param(key string) string {
	v, _ := r.params.Get(key)
	return v
}

// Params returns the route parameters, in the order of the route pattern.
func (r *RequestCopy) Params() Params { return slices.Clone(r.params) }

// Header returns the value of the named request header, the first when it
// repeats, as [Context.Header] does. The name is not case-sensitive.
func (r *RequestCopy) Header(key string) string {
	key = asciiLower(key)
	for _, h := range r.headers {
		if h[0] == key {
			return h[1]
		}
	}
	return ""
}

// Headers returns every request header as name and value pairs, in the order
// they arrived, as [Context.RequestHeaders] does.
func (r *RequestCopy) Headers() [][2]string { return slices.Clone(r.headers) }

// Cookie returns the value of the named cookie from the copied Cookie header,
// or [ErrNoCookie], as [Context.Cookie] does.
func (r *RequestCopy) Cookie(name string) (string, error) {
	if v, ok := cookieLookup(r.Header("cookie"), name); ok {
		return v, nil
	}
	return "", ErrNoCookie
}

// Get returns the value stored under key with [Context.Set],
// [Context.SetString] or [Context.SetRequestID] before the copy was made. A
// value that is not a string is the one the handler stored, valid only for as
// long as whoever stored it keeps it (see [Context.Copy]).
func (r *RequestCopy) Get(key string) (any, bool) {
	v, ok := r.keys[key]
	return v, ok
}

// Keys returns the values stored on the Context before the copy was made, as
// [Context.Keys] does, or nil when there are none. The map is the caller's
// own; a value that is not a string is the one the handler stored, valid only
// for as long as whoever stored it keeps it (see [Context.Copy]).
func (r *RequestCopy) Keys() map[string]any {
	if len(r.keys) == 0 {
		return nil
	}
	return maps.Clone(r.keys)
}

// Context returns the request's [context.Context], as [Context.Context]
// returned it when the copy was made. On HTTP/2 it is cancelled when the
// stream ends.
func (r *RequestCopy) Context() context.Context { return r.ctx }

// RequestID returns [Context.RequestID] as it was when the copy was made.
func (r *RequestCopy) RequestID() string { return r.requestID }

// ClientIP returns [Context.ClientIP] as it was when the copy was made.
func (r *RequestCopy) ClientIP() string { return r.clientIP }

// Scheme returns [Context.Scheme] as it was when the copy was made.
func (r *RequestCopy) Scheme() string { return r.scheme }

// Host returns [Context.Host] as it was when the copy was made.
func (r *RequestCopy) Host() string { return r.host }

// cookieLookup returns the value of the first cookie named name in raw, a
// Cookie header, read as [Context.Cookie] reads it.
func cookieLookup(raw, name string) (string, bool) {
	for len(raw) > 0 {
		i := 0
		for i < len(raw) && (raw[i] == ' ' || raw[i] == ';') {
			i++
		}
		raw = raw[i:]
		if raw == "" {
			break
		}
		var pair string
		if end := strings.IndexByte(raw, ';'); end < 0 {
			pair, raw = raw, ""
		} else {
			pair, raw = raw[:end], raw[end+1:]
		}
		if eq := strings.IndexByte(pair, '='); eq >= 0 && pair[:eq] == name {
			return pair[eq+1:], true
		}
	}
	return "", false
}
