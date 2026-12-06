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
// queued for it, so the slow-subscriber policy does not apply to the catch-up;
// Drop after the client is live stays lossy by contract, and [BrokerPolicyClose]
// is the policy whose client reconnects and is caught up). The catch-up reads the
// store in pieces, so a reconnect wave holds a piece per client, not what the
// store retains; a store that fails during it ends the stream, and the client's
// reconnect is caught up. A stream resumes from at most one Broker with a store,
// subscribed once per connection. A per-client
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
// it as a whole on any engine and neither does WriteTimeout (celeris#855): it
// stays open for as long as the client keeps reading, without setting
// WriteTimeout to -1. A client that stays connected and stops reading is dealt
// with per engine:
//
//   - std: each write of the stream is bounded by WriteTimeout. A write that
//     has not finished within WriteTimeout fails, so [Client.Send] returns an
//     error and the stream ends (WriteTimeout -1 sets no such bound). A write
//     blocks only once the kernel's send buffer for the connection is full (it
//     grows on its own up to the maximum of net.ipv4.tcp_wmem, 4 MiB by
//     default, and [celeris.Config.SocketSendBuf] does not apply to std), so
//     for an SSE event, which is small, a client that reads nothing is first
//     noticed when that buffer is full. Until the write fails, the handler, or
//     the queue's drain goroutine, is parked in that write, so returning or
//     [ClientPolicyClose] cannot end the stream sooner. When Shutdown's budget
//     runs out, the writes of the streams still running fail too.
//   - epoll, io_uring and adaptive: [Client.Send] does not wait for a client
//     that reads nothing, so a write error is not what ends the stream of such
//     a client, and [ClientPolicyClose] ends it only earlier, when the queue
//     overflows (a drain goroutine that lags behind the producer).
//     WriteTimeout is the bound when it does not, as "no progress for
//     WriteTimeout": a client that takes none of the bytes the engine has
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
//     has not. A client that keeps reading, however slowly (there is no
//     minimum rate), is not disconnected, and neither is one with nothing
//     queued for it (WriteTimeout -1 sets no such bound). A handler that
//     returns (its own bound, or its context) ends the stream sooner, and so
//     does Shutdown. Once the clock runs, the disconnect comes between about
//     3/4 and 5/4 of WriteTimeout after the client last took a byte (its
//     progress is sampled every quarter of WriteTimeout; on io_uring a send
//     completion that took bytes restarts the clock at once), plus the
//     engine's sweep interval (up to about 0.1 s on epoll, up to 2 s on
//     io_uring; a WriteTimeout shorter than that can double). This is for
//     HTTP/1.1 streams. An h2c stream is not detached and this bound does not
//     apply to it; what ends one whose client reads nothing is HTTP/2 flow
//     control (see HTTP/2 below).
//
// Over HTTP/2 (h2c) on epoll, io_uring and Adaptive, register the SSE route with
// [celeris.Route.Async]. HTTP/2 has no hook that hands a stream to a goroutine,
// so the stream runs in the goroutine that runs the handler, for as long as it
// lasts, and on a route that is not async that goroutine is the event loop: the
// loop would hold every other connection it owns until the stream ended, and the
// client would see neither the response headers nor any event before then. The
// middleware therefore refuses such a stream before anything of it is written:
// the client gets a 500 whose body says to mark the route .Async(), and the
// server logs one warning per route (not per request) with the same sentence.
// The server's AsyncHandlers setting does not make a route work for HTTP/2: a
// route that is not marked is refused every time, with AsyncHandlers on or off,
// except while the adaptive classifier has promoted it (only with AsyncHandlers
// on; a promotion lasts a few seconds, and a refusal that takes over 2 ms is
// itself a slow run that promotes the route) or while the connection is over its
// outbound budget; in both cases the stream runs on the worker pool and works.
// The first stream after a promotion has expired is refused again. On an async
// route the stream runs on the worker pool, the headers and each event go out
// as the handler writes them, and the loop is free. HTTP/1.1 and the std engine
// are not affected and need no mark. A hand-over of an HTTP/2 stream to a goroutine, so
// that no mark is needed, is planned (celeris#1505). (Measured on epoll and
// Adaptive with a 3 s stream: the first event reached the client after 1 ms on
// an async route and, before the refusal existed, after 3.06 s on an inline
// one; std streams either way.)
// [celeris.StreamWriter.Flush] is no delivery guarantee on HTTP/2, and an
// async route does not need one: its headers and events are not waiting for a
// flush.
//
// The native engines do not exempt an HTTP/2 stream from ReadTimeout and
// IdleTimeout, as they do a detached HTTP/1.1 one. Their sweep applies both to
// an HTTP/2 connection whatever streams it has open (internal/engine/epoll
// loop.go and the io_uring worker, measured from the last frame the client
// sent), so a connection whose client sends no frame for the smaller of the
// two (60 s and 10 min by default) is closed, an SSE stream's with it. Measured
// on epoll and Adaptive with ReadTimeout 1 s and an async route, the stream was
// closed 1.0 s after the request, which is after the client's last frame; the
// IdleTimeout case is from the code and not measured, and io_uring is not
// measured. std is not affected. This is a defect of the engines, found while
// probing celeris#889 item 34 and tracked there; no release is promised for it.
//
// A client of an async-route stream that stays connected and reads nothing more
// than the headers is disconnected as well. With the default flow-control
// window a write from the worker pool waits for the peer's window for at most
// WriteTimeout and then resets the stream, which cancels [Client.Context] and
// runs [Config.OnDisconnect]. Measured on epoll with WriteTimeout 1 s, the
// disconnect came 1.4 s after connect with the default 64 KiB window, and 1.7 s
// with a window of 1 GiB, which the stream does not fill: what ends that one is
// not confirmed. io_uring is not measured.
//
// A HEAD request to an SSE route (answered by its GET route) gets the stream's
// response headers and no body. [Config.OnConnect] runs for it, and a rejection
// is handled as for GET; when it accepts, [Config.OnDisconnect] runs right
// after the headers are sent, and [Config.Handler] does not run.
//
// # Documentation
//
// Full guides and examples: https://goceleris.dev/docs/sse
package sse
