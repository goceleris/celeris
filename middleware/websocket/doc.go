// Package websocket provides a zero-dependency native WebSocket middleware
// for celeris, implementing RFC 6455.
//
// Register the middleware on a route with [New] and a [Config] whose
// [Config.Handler] runs once per upgraded connection. The handler receives
// a [*Conn] and should block until the connection is done; it is closed
// automatically when the handler returns. Non-WebSocket requests pass
// through to the next handler, and HTTP/2 requests get 426 Upgrade Required
// (hijacking is impossible over multiplexed streams).
//
//	server.GET("/ws", websocket.New(websocket.Config{
//	    Handler: func(c *websocket.Conn) {
//	        for {
//	            mt, msg, err := c.ReadMessage()
//	            if err != nil {
//	                break
//	            }
//	            c.WriteMessage(mt, msg)
//	        }
//	    },
//	}))
//
// On [Conn], [Conn.ReadMessage] / [Conn.WriteMessage] (plus the
// [Conn.WriteText], [Conn.WriteBinary], [Conn.ReadJSON], and [Conn.WriteJSON]
// helpers) cover the common case. [Conn.ReadMessageReuse] returns a buffer
// valid only until the next read for zero-alloc echo/proxy loops, while
// [Conn.NextReader] and [Conn.NextWriter] stream large messages without
// buffering them whole. [Conn.WriteControl], [Conn.WritePing], and the
// [Conn.SetPingHandler] / [Conn.SetPongHandler] / [Conn.SetCloseHandler]
// hooks handle keepalive and shutdown.
//
// Any number of goroutines may call the write methods ([Conn.WriteMessage],
// [Conn.WriteText], [Conn.WriteBinary], [Conn.WriteJSON],
// [Conn.WritePreparedMessage], [Conn.WritePing], [Conn.WriteControl], and
// the [Hub] broadcasts) at the same time, because each message or control
// frame is written whole under a per-connection lock, so frames never
// interleave; the order between goroutines is not defined. One goroutine may
// read while others write. The exception is [Conn.NextWriter], which builds
// one message from several writes: only one writer may be open at a time
// (a second NextWriter returns an error), and while it is open
// [Conn.WriteMessage] and [Conn.WritePreparedMessage] return an error and
// only control frames go out. Reading is not safe for multiple goroutines:
// use one reader. [Conn.GracefulClose] reads until the peer's close frame, so
// it is a reader: call it from the reading goroutine, or from a writer
// goroutine send [Conn.WriteControl] with [OpClose] and let the reader see the
// peer's close.
//
// [Config] options control origin checking ([Config.CheckOrigin], default
// same-origin), subprotocol negotiation ([Config.Subprotocols]),
// permessage-deflate compression ([Config.EnableCompression], RFC 7692),
// idle timeouts, and backpressure tuning for the native-engine path. Route
// params, query values, and headers captured at upgrade time are available
// via [Conn.Param], [Conn.Query], and [Conn.Header].
//
// The same Handler works on every engine. On the std engine the connection
// is hijacked for direct I/O; on native engines (epoll, io_uring) it stays
// in the event loop with TCP-level backpressure. [Conn.BackpressureDropped]
// returns 0 in healthy operation. On the native engines, an event loop that
// has just handed a small message to a connection's reader gives up its
// processor once before it waits for the next event, so the reader runs at
// once. It does so only for a read that completes a message small enough to
// arrive in one read buffer; the reads of a larger message, and a read that
// completes no message, do not, and a connection whose handler runs on a
// dispatch goroutine (an async route) is not affected. The loop times it:
// when giving up the processor took long, because many goroutines were
// waiting to run, the loop stops doing it for a growing number of batches
// and then tries once more. It has no setting.
//
// For broadcasting one message to many connections, register each [*Conn]
// with a [Hub] and publish via [Hub.Broadcast], [Hub.BroadcastFilter], or
// [Hub.BroadcastPrepared] with a [PreparedMessage] (encoded once, reused
// across subscribers). Slow connections are handled by [HubConfig.OnSlowConn]
// returning a [HubPolicy]. Authorization must happen before [Hub.Register].
//
// # Large messages and the garbage collector
//
// Echoing or proxying large messages allocates on every message, and a GC
// cycle that starts while the engine loops are busy can delay the handlers.
// In a cluster measurement of a large-message echo (celeris#756, amd64,
// GOGC=400 set through the environment), a larger GC target cut the p99 tail
// markedly at high load, at the price of noticeably higher peak memory: see
// celeris.Config.GCPercent, which is off by default and sets the process GC
// target (the GOGC knob) when you opt in. Consider pairing it with a soft
// ceiling, celeris.Config.MemoryLimitBytes or GOMEMLIMIT; that pairing was
// not measured, and a ceiling near the live heap undoes the gain. Both
// settings are process-global; set them only in a binary that celeris owns.
// This package does not change them itself.
//
// # Status
//
// WebSocket (middleware/websocket, including the Hub) is in beta: it is
// tested and usable, and its API or behaviour may still change in a minor
// release; the release notes list every such change.
//
// # Documentation
//
// Full guides and examples: https://goceleris.dev/docs/websocket
package websocket
