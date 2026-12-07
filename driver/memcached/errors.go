package memcached

import (
	"errors"
	"fmt"
)

// ErrCacheMiss is returned when a command that reads or changes an existing
// key finds it missing: Get, GetBytes, Gets, Touch, Delete, Incr, Decr, CAS and
// CASBytes. It matches the "NOT_FOUND\r\n" text reply and the StatusKeyNotFound
// binary status of those commands. Replace, Append and Prepend on a missing key
// return [ErrNotStored] instead, on both protocols, although the binary protocol
// answers a REPLACE of a missing key with the same StatusKeyNotFound.
var ErrCacheMiss = errors.New("celeris-memcached: cache miss")

// ErrNotStored is returned by Add/Replace/Append/Prepend when the server
// declines to store the value — Add finds the key already present, Replace /
// Append / Prepend find it missing, or the Append/Prepend target is a counter
// rather than a string.
var ErrNotStored = errors.New("celeris-memcached: item not stored")

// ErrCASConflict is returned by CAS when the server's stored CAS token no
// longer matches the caller-supplied one (concurrent modification).
var ErrCASConflict = errors.New("celeris-memcached: CAS conflict")

// ErrClosed is returned when a command is issued against a closed [Client], or
// is in flight on the event-loop path when [Client.Close] runs.
var ErrClosed = errors.New("celeris-memcached: client closed")

// ErrProtocol is returned when the server reply cannot be decoded.
var ErrProtocol = errors.New("celeris-memcached: protocol error")

// ErrPoolExhausted is returned when no connection is available and none can
// be dialed within MaxOpen.
var ErrPoolExhausted = errors.New("celeris-memcached: pool exhausted")

// ErrMalformedKey is returned before wire contact when a key violates the
// text-protocol constraints (empty, too long, or contains whitespace/control
// bytes). The binary protocol has no such restrictions, but the client
// rejects the same set uniformly so a caller can switch dialects without
// changing their key-hygiene assumptions.
var ErrMalformedKey = errors.New("celeris-memcached: malformed key")

// ErrNoNodes is returned when a [ClusterClient] has no live nodes configured
// (typically because every ClusterConfig.Addrs entry was empty or all seed
// dials failed).
var ErrNoNodes = errors.New("celeris-memcached: cluster has no nodes")

// ErrInvalidCAS is returned by [Client.CAS] when casID=0 is passed.
// Memcached treats a CAS value of 0 as "don't check", which would
// silently turn the CAS call into an unconditional Set. A legitimate
// CAS token returned by Gets is never 0, so casID=0 always indicates
// a caller bug (forgot to call Gets first, copied the token wrong,
// etc.). Fail loudly rather than silently degrade.
var ErrInvalidCAS = errors.New("celeris-memcached: CAS token must be non-zero (did you call Gets first?)")

// MemcachedError wraps a server-side error reply.
//
// For text protocol it carries the Kind tag ("ERROR", "CLIENT_ERROR",
// "SERVER_ERROR") and the accompanying message. For binary protocol it
// carries the raw Status code and the response body (usually a human
// message).
type MemcachedError struct {
	Kind   string
	Status uint16
	Msg    string
}

// Error implements the error interface.
func (e *MemcachedError) Error() string {
	if e.Kind != "" {
		if e.Msg == "" {
			return fmt.Sprintf("celeris-memcached: %s", e.Kind)
		}
		return fmt.Sprintf("celeris-memcached: %s %s", e.Kind, e.Msg)
	}
	return fmt.Sprintf("celeris-memcached: status=0x%04x %s", e.Status, e.Msg)
}
