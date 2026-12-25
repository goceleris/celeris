// Package sse provides Server-Sent Events (SSE) middleware for celeris.
//
// SSE enables unidirectional server-to-client streaming over HTTP. Use [New]
// with a [Config] to attach an SSE handler to any route. The [Config.Handler]
// field receives a [*Client] per connection; call [Client.Send] or
// [Client.SendData] to push [Event] values, and watch [Client.Context] for
// disconnect.
//
// For fan-out to many subscribers, use [NewBroker] ([BrokerConfig]): call
// [Broker.Subscribe] in each handler and [Broker.Publish] from any goroutine.
// [Broker.Publish] formats each event once via [PreparedEvent] and never
// blocks on a slow subscriber.
//
// Backpressure is controlled per-client via [Config.MaxQueueDepth] and
// [Config.OnSlowClient] (drop/close policy), and per-broker-subscriber via
// [BrokerConfig.SubscriberBuffer].
//
// Reconnection replay is configured on the Broker: set
// [BrokerConfig.ReplayStore] to [NewRingBuffer] (in process) or
// [NewKVReplayStore] (backed by a KV store). [Broker.Publish] then records each
// event under an id of the store's, and [Broker.Subscribe] sends a client that
// reconnects with a Last-Event-ID the events it missed, once and in order,
// ahead of the live ones, however many clients are connected and however many
// events are published while it catches up (they are read from the store, not
// queued for it, so the slow-subscriber policy does not apply to the catch-up,
// except to a catch-up that cannot go live: 32 reads of the store past the
// backlog (and past as many reads as the backlog took), or a queue that
// overflows eight times in a row in its last read, go to the policy, which closes the client by default, and the client's reconnect
// is caught up again; while the publish rate times the store's read time stays
// above SubscriberBuffer, each reconnect ends the same way).
// After the client is live, a Broker with a store closes a slow subscriber by
// default ([BrokerPolicyClose]): the client reconnects and is caught up, and
// loses nothing within the store's retention once it has received an event. A
// callback that returns [BrokerPolicyDrop] keeps Drop, which stays lossy. The
// catch-up reads the store in pieces, so a reconnect wave holds a piece per
// client, not what the store retains; a store that fails during it ends the
// stream, and the client's reconnect is caught up. A stream resumes from at most
// one Broker with a store, subscribed once per connection. A per-client
// [Client.Send] is never recorded, and a client is never sent another client's
// events on a replay. The middleware itself does not replay: a route without a
// Broker store reads [Client.LastEventID] and sends the missed events from its
// own source. Resume for a private per-client stream is planned for v1.6.1.
//
// Heartbeat comments are sent every [DefaultHeartbeatInterval] (15 s) by
// default; configure with [Config.HeartbeatInterval]. The middleware works
// with all celeris engines and handles stream lifecycle internally.
//
// An SSE stream is a detached stream, so the server's ReadTimeout does not end
// it as a whole on any engine (HTTP/1) and neither does WriteTimeout
// (celeris#855): it stays open for as long as the client reads as data arrives,
// without setting WriteTimeout to -1. A client that stays connected and stops
// reading is dealt with per engine:
//
//   - std: each write of the stream is bounded by WriteTimeout. A write that
//     has not finished within WriteTimeout fails, so [Client.Send] returns an
//     error and the stream ends (WriteTimeout -1 sets no such bound). A write
//     blocks only once the kernel's send buffer for the connection is full (it
//     grows on its own up to the maximum of net.ipv4.tcp_wmem, 4 MiB by
//     default, and [celeris.Config.SocketSendBuf] does not apply to std), so
//     for an SSE event, which is small, a client that reads nothing is first
//     noticed when that buffer is full. Until the write fails, the handler, or
//     the queue's drain goroutine, is parked in that write, so over HTTP/1.1
//     returning or [ClientPolicyClose] cannot end the stream sooner
//     (celeris#1760). Over HTTP/2 a close can, as described below. When
//     Shutdown's budget runs out, the writes of the streams still running fail
//     too.
//   - epoll, io_uring and adaptive: a write queues and returns, so a client
//     that reads nothing does not make one fail, and a few events never wait
//     for it: [Client.Send] in blocking mode, and the queue's drain goroutine
//     when [Config.OnSlowClient] is set, wait for the client only once more
//     than 4 MiB of the response are unsent (see "Slow clients" below). Until
//     then a write error is not what ends the stream of such a client, and
//     [ClientPolicyClose] ends it only earlier, when the queue overflows (a
//     drain goroutine that lags behind the producer).
//     WriteTimeout is the bound when it does not, as "no progress for
//     WriteTimeout": a client that acknowledges none of the bytes the engine has
//     queued for it for WriteTimeout is disconnected, which cancels
//     [Client.Context], and [Config.OnDisconnect] runs. The engine queues only
//     what the kernel's send buffer for the connection did not take, so that
//     clock starts once the buffer is full, not when the client stops
//     reading: until then the kernel takes every write, and the server cannot
//     tell a client that reads nothing from a slow one. The buffer grows on
//     its own up to the maximum of net.ipv4.tcp_wmem (4 MiB by default), so
//     for a stream that sends a few events a minute that can take hours.
//     Setting [celeris.Config.SocketSendBuf] fixes the size of the buffer and
//     so shortens it; or end streams yourself: return from the handler after a
//     maximum age (the browser's EventSource reconnects, and a handler that
//     subscribes to a [Broker] with a [BrokerConfig.ReplayStore] resumes from its
//     Last-Event-ID), or have the
//     page send a request now and then and close the stream of a client that
//     has not. The bound watches what the client's TCP stack
//     acknowledges, not what the client reads. A client that reads as data
//     arrives is not disconnected (there is no minimum rate). A client whose
//     receive buffer has filled acknowledges nothing until it has read enough
//     for its kernel to reopen its TCP receive window, so one that keeps reading in smaller
//     pieces is disconnected like one that has stopped. A client with nothing
//     queued for it is not disconnected. WriteTimeout -1 sets no such bound. A handler that
//     returns (its own bound, or its context) ends the stream sooner, and so
//     does Shutdown. Once the clock runs, the disconnect comes between about
//     3/4 and 5/4 of WriteTimeout after the client last acknowledged a byte (its
//     progress is sampled every quarter of WriteTimeout; on io_uring a send
//     completion that took bytes restarts the clock at once), plus the
//     engine's sweep interval (up to about 0.1 s on epoll, up to 2 s on
//     io_uring; a WriteTimeout shorter than that can double). This is for
//     HTTP/1.1 streams. An h2c stream is not detached and this bound does not
//     apply to it: what ends one whose client reads nothing is described
//     below.
//
// Over HTTP/2 (h2c) on epoll, io_uring and Adaptive the stream runs on the h2
// worker pool, on a route whose handler is the one [New] returned: the headers
// and each event go out as the handler writes them, and the event loop is free.
// The route needs no mark, with AsyncHandlers on or off. HTTP/2 has no hook
// that hands a stream to a goroutine, so the stream runs in the goroutine that
// runs the handler for as long as it lasts, and the router gives such a route a
// pool goroutine for its HTTP/2 requests only: its HTTP/1.1 requests and every
// other route are dispatched as before. The router sees the last handler passed
// to the registration, so keep [New]'s handler there:
//
//	s.GET("/events", auth, sse.New(cfg))          // streams over HTTP/2
//	events := sse.New(cfg)
//	s.GET("/events", func(c *celeris.Context) error { return events(c) }) // refused
//
// Where the stream would run on the event loop instead (the handler is called
// from a function of your own, the middleware is mounted with Use, or the route
// or its group is marked Sync), the loop would hold every other connection it
// owns until the stream ended, and the client would see neither the response
// headers nor any event before then. The middleware therefore refuses such a
// stream before anything of it is written: the client gets a 500 whose body
// says to mark the route .Async(), and the server logs one warning per route
// (not per request) with the same sentence. [celeris.Route.Async] on the route
// makes a wrapped or Use-mounted handler stream. With AsyncHandlers on, a
// refused route that is not marked Sync may be promoted by the adaptive
// classifier (a refusal that takes over 2 ms is a slow run), and then streams
// until the promotion expires. A Pre middleware that rewrites the path or the
// method does so after the dispatch was decided, so it is the path the client
// sent that has to name the SSE route, or the route that has to be marked
// .Async() under that path. HTTP/1.1 and the std engine are not affected.
// [celeris.StreamWriter.Flush] is no delivery guarantee on HTTP/2, and a
// stream on the worker pool does not need one: its headers and events are not
// waiting for a flush.
//
// The native engines do not end an HTTP/2 stream at ReadTimeout or IdleTimeout
// while the stream's request is whole, as an SSE GET is (celeris#889, #1134;
// the rules are in [celeris.Config.ReadTimeout]). Measured with an event every
// 3 s and a client that sent no frame after its request, with ReadTimeout 2 s
// on epoll, io_uring and Adaptive and with IdleTimeout 2 s on epoll and
// io_uring: the stream ran the whole 8 s probe. Before #1134 the same probe
// closed it at 2.0 s. std is not affected.
//
// A client of an async-route stream that stays connected and reads nothing
// more than the headers is disconnected as well, which cancels
// [Client.Context] and runs [Config.OnDisconnect]. What ends it depends on
// what runs out first. If the stream's flow-control window does, the HTTP/2
// minimum rate in [celeris.Config.WriteTimeout] resets the stream. If the TCP
// buffers fill first, as with a window of 1 GiB, which the stream does not
// fill, the server's write timeout ends it. Measured that way with
// WriteTimeout 1 s, the stream ended after about 1.6 s on epoll and
// Adaptive, and after about 1.1 s on io_uring, where the connection is
// closed about max(5s, WriteTimeout) after the stream ends.
//
// A close ([ClientPolicyClose], [BrokerPolicyClose] or [Client.Close]) ends an
// HTTP/2 stream on every engine, at every WriteTimeout, -1 included. A client
// that still reads gets the end of the stream instead of a reset, as over
// HTTP/1.1. After [ClientPolicyClose] it first gets the events still in the
// Client's queue. After [Client.Close] or [BrokerPolicyClose] those events are
// dropped. A client that grants no window for 2 s after the close is reset,
// with CANCEL on epoll, io_uring and Adaptive. On std the stream is reset with
// INTERNAL_ERROR, and a single write that stays in flight for 2 s after the
// close is cut even if the client reads (celeris#1759).
//
// A HEAD request to an SSE route (answered by its GET route) gets the stream's
// response headers and no body. [Config.OnConnect] runs for it, and a rejection
// is handled as for GET; when it accepts, [Config.OnDisconnect] runs right
// after the headers are sent, and [Config.Handler] does not run.
//
// # Slow clients
//
// What a producer that is faster than its client meets depends on the engine
// and the protocol.
//
//   - std: a write blocks in the kernel until the client has read, so
//     [Client.Send] in blocking mode waits for the client, and with
//     [Config.MaxQueueDepth] the drain goroutine waits, the queue fills and
//     the policy of [Config.OnSlowClient] runs ([ClientPolicyBlock] makes
//     Send wait for room). Each write is bounded by WriteTimeout. Nothing
//     here is paced by the middleware.
//   - epoll, io_uring and adaptive over HTTP/1.1: a write queues and returns,
//     and the engine cuts a response when 64 MiB of it are unsent
//     ([celeris.ErrStreamRefused], the stream ends). The middleware paces the
//     stream against the client in two cases. [Client.Send] in blocking mode
//     waits, before it takes an event, while more than 4 MiB of the response
//     are unsent, until the client has read that down to 1 MiB. With
//     MaxQueueDepth and OnSlowClient set the drain goroutine waits the same
//     way, so the queue fills when the client is slow and the policy runs:
//     [ClientPolicyBlock] makes Send wait for room, [ClientPolicyDrop]
//     discards the event, [ClientPolicyClose] ends the stream. A wait ends
//     when [Client.Context] is done (the client left, the handler returned,
//     [Client.Close]), when the connection ends (the peer closed it, the
//     server is shutting down, or WriteTimeout, 60 s by default, closed a
//     peer that took nothing for that long) or when the engine cut the
//     response, and Send then returns that error and the event was not
//     taken. With WriteTimeout -1 that stall check is off: a client that
//     stays connected and reads nothing holds a blocked Send until it leaves
//     or the context ends. Without OnSlowClient the drain does not wait, a
//     full queue means drop, and a client that reads more slowly than the
//     producer writes is cut at 64 MiB unsent. A Send made before the stream
//     has written its headers (from [Config.OnConnect]) does not wait and does not write: the Client is the slowest client its
//     policy allows for, a waiting policy fails with
//     [celeris.ErrWaitBeforeDetach], and what is taken is written right after
//     the headers (see [Config.OnConnect]). On an event loop
//     thread (a handler the engine runs inline, on another route) nothing
//     waits either: a Send or SendComment writes as before, and returns
//     [celeris.ErrWaitOnLoop] at once when another Send of the Client holds the
//     stream waiting, or, under [ClientPolicyBlock], when the queue is full,
//     instead of parking the loop. [Client.WritePreparedEvent] does the same as
//     Send for the lock, the unsubscribe function of [Broker.Subscribe]
//     does not wait for its drain goroutine on a loop thread, and a
//     [Broker.Publish] that has a slow subscriber and an OnSlowSubscriber
//     policy hands the callbacks to a goroutine and returns (a removed or
//     closed subscriber may be registered for a moment longer; see
//     [Broker.PublishPrepared]). The stream's own goroutine, which runs
//     [Config.Handler], is not on a loop thread.
//   - [Broker] subscribers on epoll, io_uring and adaptive over HTTP/1.1: the
//     subscriber's own drain goroutine waits for a client that is behind. It
//     looks at the client's backlog once per megabyte it writes, not per
//     event, and when more than 4 MiB of the response are unsent it waits
//     until the client has read that down to 1 MiB. The subscriber's queue
//     then fills and the [BrokerConfig.OnSlowSubscriber] policy runs
//     ([BrokerPolicyDrop], [BrokerPolicyRemove], [BrokerPolicyClose]), so the
//     engine holds a few MiB for a slow client and not the 64 MiB at which it
//     cuts a stream. With no callback a Broker with a [BrokerConfig.ReplayStore]
//     closes such a client, which reconnects and is caught up from the store
//     (a client cut before its first event has no Last-Event-ID, see
//     celeris#1733), and [Broker.ClosedSubscribers] counts it. Without a store
//     the default is Drop, which discards the events of such a client, and
//     [Broker.DroppedEvents] counts them. The wait is in the drain: a [Broker]
//     has no block policy, and [Broker.Publish] does not wait for a drain or a
//     client, except that off an event loop thread it waits for the
//     OnSlowSubscriber callbacks, and a callback that writes to its Client
//     waits for the drain's wait. The wait ends as the waits of [Client.Send] do
//     (the context, the connection, the engine's cut), and a subscriber the
//     policy Remove took out, or a closed [Broker], writes out what is queued at
//     the client's pace, as on std: the handler's unsubscribe, off a loop
//     thread, joins that, and can last until the client has read the queue,
//     until WriteTimeout ends it, or without end with WriteTimeout -1. While the
//     drain waits it holds the Client's lock: off a loop thread a
//     [Client.Send], [Client.SendComment], [Client.WritePreparedEvent] or
//     heartbeat write of that Client queues behind it; on one they return
//     [celeris.ErrWaitOnLoop]. On std and over HTTP/2 the drain does not add a
//     wait.
//   - HTTP/2 (h2c) on epoll, io_uring and adaptive: an event written from the
//     worker pool, the route marked Async, waits for the peer's flow-control
//     window in the write itself, bounded by WriteTimeout, and the middleware
//     adds no wait. After a close, the wait also ends when the client grants no
//     window for 2 s, as described above.
//
// # Documentation
//
// Full guides and examples: https://goceleris.dev/docs/sse
package sse
