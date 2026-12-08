package sse

// PreparedEvent caches the wire bytes of a single SSE event so the same
// event can be broadcast to N subscribers with one [FormatEvent] call.
// It mirrors the role of websocket.PreparedMessage in the broadcast
// fan-out path.
//
// Once constructed a PreparedEvent is immutable and safe for concurrent
// reads from any number of [Client.WritePreparedEvent] callers.
type PreparedEvent struct {
	bytes []byte
}

// NewPreparedEvent formats e once into the SSE wire format and returns a
// PreparedEvent backed by the formatted bytes.
func NewPreparedEvent(e Event) *PreparedEvent {
	return &PreparedEvent{bytes: formatEvent(nil, &e)}
}

// Len reports the byte length of the formatted wire payload — useful
// for accounting + flow-control without exposing the cached bytes (and
// matching the asymmetric API of websocket.PreparedMessage, which
// also keeps its frame bytes private).
func (pe *PreparedEvent) Len() int { return len(pe.bytes) }

// WritePreparedEvent writes a [PreparedEvent] directly to the underlying
// stream, skipping the per-call [FormatEvent] step that [Client.Send]
// performs. Useful when the same event is fanned out to many clients.
//
// Thread-safe; serialises with concurrent [Client.Send] and the heartbeat
// writer through c.mu. Returns [ErrClientClosed] after the client has been
// closed and the underlying context error after disconnect. As for
// [Client.Send] in blocking mode, a nil error means the bytes were handed to
// the connection and flushed: on the epoll and io_uring engines over
// HTTP/1.1 a write before the engine has noticed a reset still returns nil, and
// one after it returns an error, the context error of [Client.Context] or one
// wrapping net.ErrClosed. Unlike [Client.Send] it does not wait for a slow
// client on those engines: the bytes are queued for the connection whatever is
// already unsent, up to the 64 MiB at which the engine cuts the response
// (celeris.ErrStreamRefused). A [Broker]'s drain, which writes each event the
// way this method does, waits for the client itself on those engines (see
// [Broker]); a caller of its own that must not be cut uses [Client.Send]. It
// takes the Client's lock as every write does, so while a Send of the same
// Client waits for the client (blocking mode, or [Config.OnSlowClient] set), or
// while a [Broker] drain of the Client waits for it, it waits for that Send or
// drain. On an event loop thread (a handler the engine runs
// inline) it does not: it returns celeris.ErrWaitOnLoop at once when the lock is
// held by a Send, or the queued drain, that waits, as [Client.Send] does. Call
// it from a goroutine to fan an event out to Clients that can wait.
//
// Before the stream has written its headers its bytes are copied into the
// Client's hold, up to 64 MiB of held bytes, and written right after them; the
// write that would pass that returns
// [celeris.ErrStreamRefused] and ends the stream (see [Config.OnConnect]).
//
// Always synchronous (writes to the wire under the lock) — bypasses
// [Config.MaxQueueDepth]. The [Broker] is the layer above this method:
// it provides its own per-subscriber queue (sized by
// [BrokerConfig.SubscriberBuffer]) and a drain goroutine per subscriber
// that calls WritePreparedEvent — adding another layer of buffering at
// this level would be redundant.
func (c *Client) WritePreparedEvent(pe *PreparedEvent) error {
	if !c.mu.TryLock() {
		if err := c.lockContended(); err != nil {
			return err
		}
	}
	defer c.mu.Unlock()
	return c.writePreparedHeld(pe)
}

// writePrepared is WritePreparedEvent for the Broker's drain goroutine: the same
// write, with the plain lock, no event loop thread guard and no extra step per
// event (the drain is never on a loop thread, and the fan-out path is held to
// the cost it had before the guard existed).
func (c *Client) writePrepared(pe *PreparedEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state != clientOpen {
		return c.writePreparedAtStart(pe)
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}

	if _, err := c.sw.Write(pe.bytes); err != nil {
		c.cancel()
		return err
	}
	if err := c.sw.Flush(); err != nil {
		c.cancel()
		return err
	}
	return nil
}

// writePreparedAtStart is writePrepared for a Client that is not open, with c.mu
// held: before the start the drain waits for it (awaitStart, celeris#1595) and
// then writes as writePrepared does. Out of line, so that writePrepared's path
// for an open Client stays what it was.
func (c *Client) writePreparedAtStart(pe *PreparedEvent) error {
	if err := c.awaitStart(); err != nil {
		return err
	}
	return c.writePreparedHeld(pe)
}

// writePreparedHeld is the write of WritePreparedEvent, with c.mu held.
func (c *Client) writePreparedHeld(pe *PreparedEvent) error {

	if c.state != clientOpen {
		return c.holdPrepared(pe)
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}

	if _, err := c.sw.Write(pe.bytes); err != nil {
		c.cancel()
		return err
	}
	if err := c.sw.Flush(); err != nil {
		c.cancel()
		return err
	}
	return nil
}
