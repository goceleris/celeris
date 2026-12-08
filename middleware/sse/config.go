package sse

import (
	"time"

	"github.com/goceleris/celeris"
)

const (
	// DefaultHeartbeatInterval is the default interval between the
	// ": heartbeat" comment lines that keep proxies and NATs from idling
	// the stream out. On the std engine a heartbeat write is also how a
	// dead peer is noticed (Send returns the broken-pipe error); on
	// epoll/io_uring the engine cancels Client.Context() directly when
	// the peer goes away, regardless of this setting (celeris#494).
	DefaultHeartbeatInterval = 15 * time.Second
)

// ClientPolicy selects what the middleware does when a per-client
// outbound queue is full at Send time. Used together with
// [Config.MaxQueueDepth] and [Config.OnSlowClient]. Naming mirrors
// [BrokerPolicy] and websocket.HubPolicy — same verbs, same semantics.
//
// Block is sse-Client-specific (it gates Send, not a fan-out
// dispatch); the rest of the {Drop, Close} pair is shared.
type ClientPolicy uint8

const (
	// ClientPolicyDrop silently discards the Event and increments
	// [Client.DroppedEvents]. Send returns nil.
	ClientPolicyDrop ClientPolicy = iota

	// ClientPolicyClose cancels the client's context, causing the
	// handler goroutine to exit. Send returns [ErrClientClosed].
	ClientPolicyClose

	// ClientPolicyBlock falls back to the legacy blocking semantics:
	// Send waits for queue space until the context is cancelled.
	// Provided so opt-in users who want backpressure on a single
	// subscriber without disabling the queue infrastructure for the
	// rest can do so.
	//
	// The queue fills only when the drain goroutine is held up by the
	// client. On std a write blocks until the client reads, so it fills. On
	// epoll, io_uring and Adaptive over HTTP/1.1 a write queues and returns;
	// with [Config.OnSlowClient] set (it is, to return this policy) the drain
	// waits instead, while more than 4 MiB of the response are unsent, until
	// the client has read it down to 1 MiB, so the queue fills and Send waits
	// for room, bounded by [Client.Context] and by the server's WriteTimeout
	// (60 s unless set; with -1 a client that stays connected and reads
	// nothing holds Send until it leaves or the context ends). The stream is
	// then not cut at 64 MiB unsent ([celeris.ErrStreamRefused]). On an event
	// loop thread, which a handler the engine runs inline on another route
	// is, a full queue under this policy returns [celeris.ErrWaitOnLoop] at
	// once instead of waiting. Before the stream has written its headers (a
	// Send from [Config.OnConnect], or from any goroutine before the start)
	// nothing drains the queue and the start cannot come while OnConnect runs:
	// a full queue then returns [celeris.ErrWaitBeforeDetach] at once, the
	// event not taken and not counted (celeris#1595).
	ClientPolicyBlock
)

// Config defines the SSE middleware configuration.
type Config struct {
	// Handler is the SSE handler function called for each connected client.
	// Required; panics at init if nil.
	Handler Handler

	// HeartbeatInterval is the interval between ": heartbeat" comment
	// lines that keep proxies and NATs from idling the stream out. On the
	// std engine a heartbeat write additionally surfaces a broken pipe
	// through Send, which is how std notices a dead peer; on epoll/io_uring
	// client disconnects are reported by the engine to Client.Context()
	// regardless of this setting (celeris#494). Set to a negative value to
	// disable. Default: 15s.
	HeartbeatInterval time.Duration

	// RetryInterval is the reconnection time (in milliseconds) sent to the
	// client in the initial "retry:" field. Zero means no retry field is sent
	// (client uses its default, typically ~3s).
	RetryInterval int

	// MaxQueueDepth bounds the per-client outbound queue. Zero means
	// unbounded — the legacy blocking Send semantics are preserved exactly.
	// When set, Send enqueues and returns immediately; a per-client drain
	// goroutine writes to the wire. If the queue is full at Send time,
	// OnSlowClient is invoked; if OnSlowClient is nil, [ClientPolicyDrop]
	// is the default.
	MaxQueueDepth int

	// OnSlowClient decides what to do when [MaxQueueDepth] is exceeded.
	// Only consulted when MaxQueueDepth > 0. The hook may inspect c (via
	// DroppedEvents/QueueDepth) and the dropped Event to drive
	// observability or escalating policies. Default: [ClientPolicyDrop].
	//
	// Setting it also makes the drain goroutine wait for the client on epoll,
	// io_uring and Adaptive over HTTP/1.1, where a write queues and returns:
	// while more than 4 MiB of the response are unsent it waits until the client
	// has read that down to 1 MiB, so a client that reads more slowly than
	// events are sent fills the queue and the policy runs. Without the hook the
	// drain does not wait, and such a client is cut by the engine at 64 MiB
	// unsent. std needs no wait: its writes block until the client reads (see
	// the package documentation, "Slow clients").
	//
	// With a slow-client policy set, a client that falls more than 4 MiB
	// behind is now handed to the policy; in v1.5.x the policy did not run for
	// such a client and the stream was cut at 64 MiB unsent. With
	// [ClientPolicyClose] and a small queue that can be a client reading about
	// 100 KB/s from a producer that writes faster.
	OnSlowClient func(c *Client, e Event) ClientPolicy

	// ReplayStore persists events for Last-Event-ID resume. When nil
	// (default), Client.LastEventID() returns the header but replay is
	// the user's problem — matches today's behavior. When set, the
	// middleware:
	//   - on connect with a Last-Event-ID, reads Since(lastID) and
	//     writes the missed events to the wire BEFORE invoking Handler;
	//   - wraps Send so each call also Appends to the store, rewriting
	//     the wire id: field with the canonical store-assigned ID;
	//   - on Since returning [ErrLastIDUnknown], silently falls
	//     through and still invokes Handler — the original header
	//     value remains visible via [Client.LastEventID] so the
	//     user's resumption logic can react.
	//
	// Performance note: synchronous Append runs INSIDE the per-Client
	// write lock so wire order matches store order. A slow store
	// (e.g. Redis over a degraded network) directly stalls Send and
	// any concurrent heartbeat or SendComment. For low-latency
	// publishing against a remote KV, prefer
	// [NewKVReplayStore] with [KVReplayStoreConfig.AsyncAppend] = true
	// so Append returns immediately and the actual KV.Set fires in
	// the background.
	//
	// A Send holds that lock across Append, so a Send, SendComment or
	// WritePreparedEvent made from a handler running on an event loop thread
	// spins for the latency of the store, and [Client.Close] waits for it. That is
	// not a wait for the client, and it was so before Send learned to wait (see
	// the package documentation, "Slow clients").
	ReplayStore ReplayStore

	// OnConnect is called when a new SSE client connects, before Handler.
	// The celeris.Context is available for extracting request metadata.
	// Return a non-nil error to reject the connection.
	//
	// OnConnect runs before the middleware detaches the stream, so a string
	// read here (c.Param, c.Query, c.Header, a user ID for a hub key) is, on
	// epoll and io_uring, a view of the connection's receive buffer, which
	// the engine keeps receiving into for the life of the stream: copy it
	// with strings.Clone before the Client, a closure or a map keeps it
	// (celeris#740). OnDisconnect runs after the detach, and the strings it
	// reads from the Context are copies.
	//
	// The Client can be written to from OnConnect, and subscribed to a [Broker]
	// there, on every engine: nothing reaches the connection before the
	// stream's status line and headers (celeris#1595). Until the stream has
	// written them, which is after OnConnect returns, the Client is the slowest
	// client its policy allows for: what it is given (from OnConnect or from any
	// goroutine) waits as it would for a client that reads nothing, within the
	// same bound, and past the bound the same policy acts, with the same
	// counters and callbacks. Nothing waits before the start, which cannot come
	// while OnConnect runs: where the policy would make a sender wait, the
	// sender fails at once with [celeris.ErrWaitBeforeDetach] instead (the
	// event is not taken and not counted, as when [celeris.ErrWaitOnLoop]
	// refuses a wait on an event loop thread). By kind:
	//
	//   - a [Broker]'s events: the subscriber's drain waits for the start, so
	//     its queue ([BrokerConfig.SubscriberBuffer]) fills and
	//     [BrokerConfig.OnSlowSubscriber] runs (by default Drop, counted in
	//     [Broker.DroppedEvents]). What the queue holds is written after the
	//     headers, in publish order.
	//   - [Client.Send] with [Config.MaxQueueDepth]: the event goes to the
	//     queue, which is drained only from the start, so [Config.OnSlowClient]
	//     runs as for a client that reads nothing (by default Drop, counted in
	//     [Client.DroppedEvents]); [ClientPolicyBlock] fails as said above.
	//   - [Client.Send] in blocking mode: the event is held, and Send returns
	//     nil, until more than 4 MiB are held (the mark at which a blocking Send
	//     waits for its client on epoll, io_uring and adaptive, applied here on
	//     every engine); then Send fails as said above.
	//   - [Client.SendComment] and [Client.WritePreparedEvent], which never wait
	//     for the client: they have no bound of their own, so they are held up
	//     to the 64 MiB at which the epoll and io_uring engines cut a response.
	//     The write that would pass it returns [celeris.ErrStreamRefused] and
	//     ends the stream (the Client is closed).
	//
	// What is held or queued is written right after the headers: after the
	// retry line and the events replayed for Last-Event-ID, then what direct
	// writes held, in the order given, then the queues. An event a Send gave is
	// appended to [Config.ReplayStore] when it is written, so its ID follows
	// the replayed ones. Nothing is written if the stream does not start
	// (OnConnect rejects the request, or the Client is closed first; a Client
	// closed in OnConnect gets the headers and the end of the response, and
	// Handler does not run). A HEAD response has no body: what was held is
	// dropped. What is held is kept as the bytes to send, in one buffer, and
	// counted as such (a Send held for the ReplayStore also counts the event it
	// keeps): the memory it takes is at most about twice what is counted, so a
	// Client holds at most about 128 MiB at the 64 MiB bound and 8 MiB at the
	// 4 MiB one. When [Config.ReplayStore] cannot say what the client missed
	// (Since fails with an error other than [ErrLastIDUnknown]), the stream ends
	// after the headers and the retry line, with nothing more written: what was
	// held or queued for the store is appended to it, so the reconnect, from the
	// same Last-Event-ID, gets it after the events it missed, and the rest is
	// dropped. Before v1.6.0 such a write reached the connection ahead of the
	// headers: on epoll, io_uring and adaptive as a body chunk before the
	// status line, on std after net/http's own status line with content-type
	// text/plain.
	OnConnect func(c *celeris.Context, client *Client) error

	// OnDisconnect is called after the SSE stream closes. For a GET it runs on
	// the stream's goroutine; for a HEAD request it runs inline on the thread
	// that runs the route, which on the native engines can be an event loop
	// thread, so it must not wait.
	OnDisconnect func(c *celeris.Context, client *Client)

	// Skip defines a function to skip this middleware for certain requests.
	Skip func(c *celeris.Context) bool

	// SkipPaths lists paths to skip from SSE handling (exact match).
	SkipPaths []string
}

var defaultConfig = Config{
	HeartbeatInterval: DefaultHeartbeatInterval,
}

func applyDefaults(cfg Config) Config {
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = DefaultHeartbeatInterval
	}
	return cfg
}

func (cfg Config) validate() {
	if cfg.Handler == nil {
		panic("sse: Handler must not be nil")
	}
}
