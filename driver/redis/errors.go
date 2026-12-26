package redis

import (
	"errors"
	"fmt"
	"net"

	"github.com/goceleris/celeris/driver/internal/async"
	"github.com/goceleris/celeris/driver/internal/eventloop"
)

// ErrNil is returned by commands whose reply is a null bulk — e.g. GET on a
// missing key, LPOP on an empty list, or HGET on a missing field.
var ErrNil = errors.New("celeris-redis: nil")

// ErrClosed is returned when a command is issued against a closed Client or
// PubSub.
var ErrClosed = errors.New("celeris-redis: client closed")

// ErrProtocol is returned when the server reply cannot be decoded.
var ErrProtocol = errors.New("celeris-redis: protocol error")

// ErrMoved is returned when the server responds with a -MOVED redirect.
// When using [ClusterClient], MOVED redirects are handled transparently; this
// sentinel is still useful for errors.Is checks on single-node [Client].
var ErrMoved = errors.New("celeris-redis: MOVED redirect")

// ErrAsk is returned when the server responds with an -ASK redirect during
// a cluster slot migration.
var ErrAsk = errors.New("celeris-redis: ASK redirect")

// ErrWrongType matches the server's WRONGTYPE error reply for operations
// against a key of the wrong data type.
var ErrWrongType = errors.New("celeris-redis: WRONGTYPE operation against a key holding the wrong kind of value")

// ErrPoolExhausted is returned when no connection is available and none can
// be dialed within MaxOpen.
var ErrPoolExhausted = errors.New("celeris-redis: pool exhausted")

// ErrTxAborted is returned from each typed *Cmd.Result() after a MULTI/EXEC
// transaction aborts — e.g. because a WATCHed key was modified between the
// WATCH call and EXEC, or the server rejected the transaction with
// -EXECABORT.
var ErrTxAborted = errors.New("celeris-redis: transaction aborted")

// ErrCrossSlot is returned by [ClusterTx] and [ClusterClient.Watch] when the
// queued commands (or watched keys) span multiple hash slots. Redis Cluster
// requires all keys in a MULTI/EXEC transaction to reside in the same slot.
// It is also returned by [ClusterClient.SSubscribe] and by [PubSub.SSubscribe]
// on the PubSub of a [ClusterClient] when the channels of one call span slots.
// Use hash tags (e.g. "{tag}") to colocate related keys.
var ErrCrossSlot = errors.New("celeris-redis: CROSSSLOT keys in request don't hash to the same slot; use hash tags {}")

// RedisError wraps a server-side error reply. The Prefix (e.g. "WRONGTYPE",
// "ERR", "MOVED") distinguishes categories; the Msg holds the full text.
type RedisError struct {
	Prefix string
	Msg    string
}

// Error implements the error interface.
func (e *RedisError) Error() string {
	if e.Prefix == "" {
		return "celeris-redis: " + e.Msg
	}
	return fmt.Sprintf("celeris-redis: %s %s", e.Prefix, e.Msg)
}

// Is supports errors.Is for well-known prefixes.
func (e *RedisError) Is(target error) bool {
	switch target {
	case ErrMoved:
		return e.Prefix == "MOVED"
	case ErrAsk:
		return e.Prefix == "ASK"
	case ErrWrongType:
		return e.Prefix == "WRONGTYPE"
	}
	return false
}

// acquireRefused reports whether err is innerAcquireErr's translation: the pool
// of the Client a command ran on was closed, or its dial met the event loop
// that Client released. The refusal comes before anything is written, so the
// command was never sent. A ClusterClient or SentinelClient that is still open
// meets it when it closed that inner Client itself under the command: a
// topology refresh closes the Clients of the nodes that left the topology
// (applyTopology), and a failover closes the old master's Client
// (handleSwitchMaster). A bare ErrClosed (a conn closed under a command that
// may have been sent) is not a refusal.
func acquireRefused(err error) bool {
	return errors.Is(err, ErrClosed) && (errors.Is(err, async.ErrPoolClosed) || errors.Is(err, eventloop.ErrLoopClosed))
}

// dialError is the error of a failed dial of a pool connection: the TCP connect,
// or the handshake (HELLO, AUTH, SELECT) on the new connection. A command that
// meets it was never written, because a command is written only on a
// connection the pool has handed out. A ClusterClient retries a command on the
// slot's new primary only after an error that proves this (sentNothing).
// Error and Unwrap are those of the dial's own error, so errors.Is and
// errors.As see the cause as before. A dialError is not a net.Error: its cause
// is not one either (a server reply in the handshake such as -WRONGPASS, or a
// handshake timeout), and a caller's err.(net.Error) answers as it did for the
// cause. A cause that is a net.Error is wrapped in netDialError instead.
type dialError struct{ err error }

func (e *dialError) Error() string { return e.err.Error() }

func (e *dialError) Unwrap() error { return e.err }

// dialFailure marks a failed dial (dialFailureMark).
func (e *dialError) dialFailure() {}

// MarkerCause returns the dial's own error. It declares a dialError a marker
// that only says where its cause failed, so that middleware/otel records the
// cause's type as exception.type, as it did before dial errors were marked
// (celeris#1619). The method is exported because an interface with an
// unexported method cannot be met by a type of another package; the type
// itself stays unexported.
func (e *dialError) MarkerCause() error { return e.err }

// netDialError is a dialError whose cause is a net.Error (a failed TCP
// connect, a dial cut by its context). It is a net.Error with the cause's
// Timeout and Temporary, so a caller's err.(net.Error) answers as it did for
// the cause.
type netDialError struct {
	dialError
	ne net.Error
}

// Timeout reports the cause's Timeout.
func (e *netDialError) Timeout() bool { return e.ne.Timeout() }

// Temporary reports the cause's Temporary (net.Error.Temporary is deprecated;
// it is forwarded so that the wrapper answers as the cause did).
func (e *netDialError) Temporary() bool {
	return e.ne.(interface{ Temporary() bool }).Temporary()
}

var _ net.Error = (*netDialError)(nil)

// dialFailureMark is the method set of both dial error types.
type dialFailureMark interface{ dialFailure() }

// dialFailed marks err as the error of a dial: a netDialError when err is a
// net.Error, a dialError otherwise, so that err.(net.Error) answers as it does
// for err. It is out of line and called only on the error branch of a pool's
// dial.
//
//go:noinline
func dialFailed(err error) error {
	if ne, ok := err.(net.Error); ok {
		return &netDialError{dialError: dialError{err: err}, ne: ne}
	}
	return &dialError{err: err}
}

// isDialFailure reports whether err is, or wraps, the error of a failed dial
// (dialFailed).
func isDialFailure(err error) bool {
	var m dialFailureMark
	return errors.As(err, &m)
}

// sentNothing reports whether err proves that the command it ended was never
// written: a refusal before the write (acquireRefused), or a failed dial of a
// new connection (dialError). Any other error that is not a server reply,
// such as a connection closed or a timeout after the command was written,
// proves nothing: the server may have applied the command (see "Errors from
// writes" in the package documentation). It is out of line and called only on
// error branches.
//
//go:noinline
func sentNothing(err error) bool {
	if acquireRefused(err) {
		return true
	}
	return isDialFailure(err)
}

// refusedCause is the error an open ClusterClient or SentinelClient returns for
// an acquireRefused error it does not retry: the inner pool's or event loop's
// own error, without the ErrClosed wrap. ErrClosed means that the client the
// caller holds was closed, and that client is open.
func refusedCause(err error) error {
	if errors.Is(err, async.ErrPoolClosed) {
		return async.ErrPoolClosed
	}
	return eventloop.ErrLoopClosed
}

// parseError splits a RESP simple/blob error body ("PREFIX message...") into
// prefix and message. The prefix is the first whitespace-delimited token.
func parseError(body []byte) *RedisError {
	s := string(body)
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			return &RedisError{Prefix: s[:i], Msg: s[i+1:]}
		}
	}
	return &RedisError{Msg: s}
}
