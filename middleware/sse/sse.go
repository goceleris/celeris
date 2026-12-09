package sse

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/safefmt"
)

// Handler is the function signature for SSE endpoint handlers.
// The Client is valid for the duration of the call. When Handler returns,
// the SSE stream is closed automatically.
//
// Handler MUST return when client.Context() is done or when Send returns
// an error. On epoll/io_uring the engine cancels client.Context() as soon
// as it detects the peer went away (celeris#494); on std the request
// context does the same and a broken pipe additionally surfaces through
// Send (or the heartbeat). A handler that ignores both keeps its goroutine
// and the detached celeris.Context alive for the life of the process.
type Handler func(client *Client)

// Client provides the API for sending SSE events to a connected client.
// It wraps a [celeris.StreamWriter] and manages event formatting, heartbeat,
// and disconnect detection.
type Client struct {
	sw          *celeris.StreamWriter
	ctx         context.Context
	cancel      context.CancelFunc
	lastEventID string
	buf         []byte
	mu          sync.Mutex
	// state is clientOpen, clientStarting or clientClosed, under mu. It takes
	// the byte the closed flag had: a write tests it against zero (open) as it
	// tested closed, and only a Client that is not open goes further (see
	// holdEvent and Client.open).
	state uint8
	// paced is true for a stream the Client paces against the client's reading
	// (see waitRoom): HTTP/1.1 on the epoll, io_uring and Adaptive engines,
	// where Write queues and returns. Set before OnConnect runs (which can start
	// a Broker's drain goroutine, a reader of it) and never written after, and
	// false everywhere else: std and HTTP/2 wait in Write itself, and before
	// Detach a wait cannot help.
	// It sits beside state, in its padding, so no other field moves.
	paced bool
	// waiting is true while a paced write holds mu and waits for the client
	// (see waitRoom and lockContended). Also in the padding.
	waiting atomic.Bool

	// Queued-send mode (Config.MaxQueueDepth > 0). queue is nil in legacy
	// blocking mode; a non-nil queue selects the asynchronous drain path.
	// queueClosed flips to true the instant the handler defer is about to
	// close c.queue, so a Send racing the defer observes "closed" and
	// returns ErrClientClosed instead of panicking on send-to-closed-chan.
	// starting is true while state is clientStarting (set in acquireClient,
	// cleared by leaveStart), for the readers that do not take mu: a queued
	// Send under ClientPolicyBlock does not wait then (see sendQueued), and a
	// Broker unsubscribe does not join a drain that waits for the start (see
	// Broker.Subscribe). It sits in the padding after queueClosed, so no
	// other field moves.
	queue         chan Event
	queueClosed   atomic.Bool
	starting      atomic.Bool
	drainDone     chan struct{}
	onSlowClient  func(*Client, Event) ClientPolicy
	droppedEvents atomic.Uint64

	// replayStore, when non-nil, captures every Event Send writes so the
	// next reconnect can resume via Last-Event-ID. Set per-handler from
	// [Config.ReplayStore] in [New].
	replayStore ReplayStore

	// brokerRefs counts a [Broker]'s slow-path goroutines that still use
	// this Client. A publisher adds to it while the Client is subscribed
	// (under the broker's lock, so before the handler's unsubscribe can
	// complete), and releaseClient waits for it, so the pooled Client is
	// never handed to another connection while one of them can still
	// close it (celeris#926).
	brokerRefs sync.WaitGroup

	// pre is what the Client keeps while it is clientStarting, under mu: the
	// writes it holds and the signal a Broker drain waits on (preStart). nil
	// once the stream has started. A pointer, allocated when first needed, so
	// a Client that needs none carries 8 bytes for it.
	pre *preStart
}

// preStart is what a Client keeps until its stream has started.
type preStart struct {
	// buf is what direct writes (a blocking Send, SendComment,
	// WritePreparedEvent) gave the Client, formatted, one after the other in
	// the order given: one buffer, so that what the hold keeps in memory is
	// what it counts (celeris#1595). events are the blocking Sends bound for
	// the ReplayStore, formatted only once the store has numbered them at the
	// start; each falls at its offset in buf. All are written right after the
	// stream's headers (Client.open).
	buf    []byte
	events []heldEvent
	// bytes is what the hold counts against its bounds: the length of buf
	// and, for each of events, its entry and the strings it keeps. What the
	// hold takes in memory is at most about twice that (the growth of buf and
	// of events). writes counts the writes held.
	bytes  int
	writes int
	// started is closed when the Client leaves clientStarting (leaveStart): a
	// Broker drain waits on it (awaitStart). Made by the first drain that
	// waits.
	started chan struct{}
}

// holdLimit is the most a Client holds before its stream has started for the
// writes that have no bound of their own (SendComment, WritePreparedEvent): the
// 64 MiB at which the epoll and io_uring engines cut a response whose unsent
// bytes would pass it (celeris.ErrStreamRefused). It counts what the hold keeps
// (preStart.bytes): the held bytes in one buffer, so the memory is the count
// and the buffer's growth, at most about twice it. A variable only so that a
// test can reach it without holding 64 MiB.
var holdLimit atomic.Int64

func init() { holdLimit.Store(64 << 20) }

// The states of a Client (Client.state). The zero value is clientOpen, so a
// Client built without acquireClient writes at once, as before.
const (
	// clientOpen: the stream's headers are written; a write goes to the
	// stream.
	clientOpen uint8 = iota
	// clientClosed: Close ran or the Client was released; a write returns
	// ErrClientClosed.
	clientClosed
	// clientStarting: the stream's headers are not written yet (OnConnect is
	// running, or the stream's goroutine has not written them). Nothing may
	// reach the connection before them (celeris#1595): the Client is the
	// slowest client its policy allows for. A Broker drain waits for the start,
	// so its queue fills; a queued Send goes to the queue, which is drained
	// from the start; a direct write is held (preStart) up to the bound of its
	// kind and written right after the headers, in order.
	clientStarting
)

// heldEvent is a blocking Send's event held for the ReplayStore while the
// Client was clientStarting.
type heldEvent struct {
	// at is the offset in preStart.buf where the event falls.
	at int
	// e is the event, appended to the ReplayStore when the stream starts, so
	// that its ID follows those of the events replayed for Last-Event-ID; its
	// strings are the Client's own copy (ownEvent).
	e Event
}

// Send sends a complete SSE event. Thread-safe (serialized with heartbeat writes).
//
// Return contract:
//   - non-nil error: the event was NOT delivered (closed, context cancelled,
//     or write failed); the caller may retry on a new connection.
//   - nil error in blocking mode (MaxQueueDepth = 0): the event was handed
//     to the connection and flushed (before the stream has written its
//     headers: held, to be written right after them; see [Config.OnConnect]). On the epoll and io_uring engines over
//     HTTP/1.1 that means the engine accepted the bytes for sending, which says
//     nothing about the peer: a write before the engine has noticed a
//     reset still returns nil. Once it has, Send returns an error, either
//     the context error of [Client.Context] (cancelled by the disconnect)
//     or an error wrapping net.ErrClosed from the write itself.
//   - nil error in queued mode (MaxQueueDepth > 0): the event was enqueued
//     OR dropped silently per the [Config.OnSlowClient] policy; check
//     [Client.DroppedEvents] to detect drops.
//   - In every mode, nil means the event was taken, not that the client
//     received it: a stream that ends after Send returned (the client left, or
//     a replay store's read failed at the start) can end before it is written.
//
// When [Config.MaxQueueDepth] is zero (default), Send writes directly to the
// wire, with the historical blocking semantics. On std that write blocks until the
// client has read enough. On epoll, io_uring and Adaptive over HTTP/1.1 a write
// queues and returns, so Send waits itself: before it takes an event it waits,
// while more than 4 MiB of the response are unsent, until the client has read
// that down to 1 MiB ([celeris.StreamWriter.WaitDrain]). The wait ends when
// [Client.Context] is done, when the connection ends (the peer left, the server
// is shutting down, or the server's WriteTimeout, 60 s unless set, closed a
// peer that took nothing for that long) or when the engine cut the response;
// Send then returns that error and the event was not taken. With WriteTimeout
// -1 a client that stays connected and reads nothing holds Send until it leaves
// or the context ends. A producer faster than its client is slowed to the
// client's pace and is not cut at 64 MiB unsent ([celeris.ErrStreamRefused]).
// A Send made before the stream has written its headers (from
// [Config.OnConnect], or from a goroutine before the stream has started) does
// not write and does not wait: in blocking mode the Client holds the event and
// Send returns nil, up to 4 MiB held, past which it returns
// [celeris.ErrWaitBeforeDetach]; in queued mode the event goes to the queue,
// which is drained from the start, and [ClientPolicyBlock] returns
// celeris.ErrWaitBeforeDetach instead of waiting. What is taken is written
// right after the headers, in order (see [Config.OnConnect]). Nor does a Send wait on an event loop thread (a handler the engine runs inline,
// on another route): it writes as before, and when another Send of the Client
// is waiting and holds the stream, it returns [celeris.ErrWaitOnLoop] at once
// instead of queueing behind it, so that Send and SendComment never hold a loop
// for a client. A [Client.Close] or the end of the stream ends a wait at once.
// The lock a Send holds while it waits is also held across [Config.ReplayStore]'s
// Append, so on an event loop thread a Send or SendComment spins for the
// latency of the store, and Close waits for it: that is the store's cost, not a
// wait for the client, and it was the same before the wait existed.
//
// When MaxQueueDepth is positive Send enqueues onto a bounded channel that a per-client goroutine drains; if the
// queue is full Send dispatches the configured [Config.OnSlowClient] policy.
//
// Send must NOT be called after the user's [Handler] has returned. The
// handler defer closes the per-client queue; a Send racing that close
// observes the queueClosed flag and returns [ErrClientClosed] instead of
// panicking, but the contract still belongs to the caller — spawned
// goroutines that publish into a Client must be joined before the handler
// returns. A Send made after the handler returned returns [ErrClientClosed]
// (the Client is not pooled and is closed for good); the race detector still
// reports it, as it is misuse.
//
// e's strings may be another request's strings, as when a handler relays
// c.Param or c.Query to a connected Client. What Send keeps after it returns
// is a copy: the event on the queue in queued mode, and the entry of a
// [NewRingBuffer] replay store (celeris#732). A custom [ReplayStore] is
// handed that copy in queued mode, but e as given in blocking mode; see
// [ReplayStore.Append]. In queued mode the copy is made once the event is
// going to be queued: a Send that finds the queue full under the default
// policy (no [Config.OnSlowClient]) drops the event without copying it, while
// with OnSlowClient set the callback is handed the copy, as it can keep it.
func (c *Client) Send(e Event) error {
	if c.queue != nil {
		return c.sendQueued(e)
	}
	return c.sendBlocking(e)
}

func (c *Client) sendBlocking(e Event) error {
	if !c.mu.TryLock() {
		if err := c.lockContended(); err != nil {
			return err
		}
	}
	defer c.mu.Unlock()

	if c.state != clientOpen {
		return c.holdEvent(e)
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}

	// On the native engines a write does not wait for the client: wait here,
	// before the event is taken, so that an error still means it was not.
	if c.paced {
		if err := c.waitRoom(); err != nil {
			c.cancel()
			return err
		}
	}

	// Append under the same lock that serialises the wire write so the
	// store's monotonic ID order matches the on-wire order even with
	// concurrent Send callers. Failed writes cancel the connection;
	// the appended event is still in the store and will replay on the
	// next reconnect — strictly correct (every appended event is
	// either delivered now OR delivered on reconnect).
	if c.replayStore != nil {
		id, err := c.replayStore.Append(c.ctx, e)
		if err != nil {
			return err
		}
		e.ID = id
	}

	c.buf = formatEvent(c.buf, &e)
	if _, err := c.sw.Write(c.buf); err != nil {
		c.cancel()
		return err
	}
	if err := c.sw.Flush(); err != nil {
		c.cancel()
		return err
	}
	return nil
}

func (c *Client) sendQueued(e Event) (err error) {
	// The handler's teardown closes the queue after it sets queueClosed. A
	// Send that passed that check just before, from a goroutine that outlived
	// the handler, then sends on a closed channel; it gets ErrClientClosed, as
	// Send documents, instead of ending the process. (The race detector still
	// reports such a call: it is misuse, and it returns an error.) The recover
	// also covers a closed-channel panic raised inside the OnSlowClient
	// callback, which becomes the same error.
	defer func() {
		if r := recover(); r != nil {
			if re, ok := r.(runtime.Error); ok && strings.Contains(safefmt.Error(re), "send on closed channel") {
				err = ErrClientClosed
				return
			}
			panic(r)
		}
	}()
	if c.queueClosed.Load() {
		return ErrClientClosed
	}
	if cerr := c.ctx.Err(); cerr != nil {
		return cerr
	}
	// With the default policy a full queue drops the event, which nothing
	// keeps, so a drop costs no copy (celeris#888). The check is a hint: a
	// slot the drain frees right after it only makes this Send drop an
	// event that would just have fit, as a Send that lost the race for
	// that slot would. With OnSlowClient set the callback can keep e, so
	// that case copies below.
	if c.onSlowClient == nil && len(c.queue) == cap(c.queue) {
		c.droppedEvents.Add(1)
		return nil
	}
	// The queue keeps e until the drain writes it, after Send has returned
	// and possibly after the sender's request has ended: keep a copy.
	e = ownEvent(e)
	select {
	case c.queue <- e:
		return nil
	default:
	}

	action := ClientPolicyDrop
	if c.onSlowClient != nil {
		action = c.onSlowClient(c, e)
	}
	switch action {
	case ClientPolicyClose:
		c.droppedEvents.Add(1)
		c.cancel()
		return ErrClientClosed
	case ClientPolicyBlock:
		// Re-check queueClosed inside the select so a defer that fires
		// between the top-of-function check and here doesn't park the
		// caller on a closed-chan send forever.
		if c.queueClosed.Load() {
			return ErrClientClosed
		}
		// Before the stream has started nothing drains the queue, and the
		// start cannot come while OnConnect runs, which may be the caller (or
		// wait for it, through a Broker's OnSlowSubscriber callback): the Send
		// fails at once, as on a loop thread, instead of waiting
		// (celeris#1595). The event was not taken and is not counted.
		if c.starting.Load() {
			return celeris.ErrWaitBeforeDetach
		}
		// An event loop thread must not park on a full queue: the drain that
		// would make room waits for that very thread to send. A handler the
		// engine runs inline gets the error at once, as StreamWriter.WaitDrain
		// gives it, not a stalled loop.
		if conn.OnLoopThread() {
			return celeris.ErrWaitOnLoop
		}
		select {
		case c.queue <- e:
			return nil
		case <-c.ctx.Done():
			return c.ctx.Err()
		}
	default: // ClientPolicyDrop and any unknown value
		c.droppedEvents.Add(1)
		return nil
	}
}

// drain pulls events off the per-client queue and writes them to the wire.
// Started by [New] when Config.MaxQueueDepth > 0. The range exits when the
// queue is closed by the handler defer (graceful close, remaining events
// flushed) or when the closed flag flips after [Client.Close] (unhealthy
// close, remaining events dropped — the connection is already gone).
func (c *Client) drain() {
	defer close(c.drainDone)
	pace := c.paced && c.onSlowClient != nil
	// A store other than the bare ring is told which strings are the queue's own
	// copy (ownedCtx), so a ring behind a wrapper does not copy them again.
	storeCtx, oc := c.ctx, (*ownedCtx)(nil)
	if _, bare := c.replayStore.(*ringStore); c.replayStore != nil && !bare {
		oc = &ownedCtx{Context: c.ctx}
		storeCtx = oc
	}
	for e := range c.queue {
		c.mu.Lock()
		// The drain starts once the Client is open, so not open is closed.
		if c.state != clientOpen {
			c.mu.Unlock()
			return
		}
		// A queue that drains into an engine that does not wait for the
		// client never fills, so the policy that owns a full queue (block,
		// drop, close) would never run: pace the drain, as Send is paced in
		// blocking mode. Only when OnSlowClient is set: without it a full
		// queue means drop and nothing waits (as before).
		if pace {
			if err := c.waitRoom(); err != nil && c.ctx.Err() == nil {
				// The connection ended or the engine cut it: not the
				// handler's return, which cancels c.ctx before it closes the
				// queue and leaves the queued events to be flushed unpaced.
				c.mu.Unlock()
				c.cancel()
				return
			}
		}
		// Append under the wire-write lock so store order matches the
		// on-wire order even when Send + drain race. A failing Append
		// proceeds with the wire-write using the user-supplied e.ID —
		// a transient store hiccup must not kill an otherwise healthy
		// connection. The next successful Send recovers the order.
		if c.replayStore != nil {
			if oc != nil {
				oc.set(&e)
			}
			if id, err := appendQueued(storeCtx, c.replayStore, e); err == nil {
				e.ID = id
			}
		}
		c.buf = formatEvent(c.buf, &e)
		_, err := c.sw.Write(c.buf)
		if err == nil {
			err = c.sw.Flush()
		}
		c.mu.Unlock()
		if err != nil {
			c.cancel()
			return
		}
	}
}

// appendQueued appends an event the drain took off the queue. sendQueued
// copied it before it queued it, so the ring store keeps it without a
// second copy; any other store gets it through Append, with a context that
// tells a ring behind a wrapper which strings are owned (ownedCtx).
func appendQueued(ctx context.Context, s ReplayStore, e Event) (string, error) {
	if r, ok := s.(*ringStore); ok {
		return r.appendOwned(e), nil
	}
	return s.Append(ctx, e)
}

// DroppedEvents returns the cumulative count of events dropped under
// [ClientPolicyDrop] (or [ClientPolicyClose]) since this client connected.
// Always zero when [Config.MaxQueueDepth] is zero.
func (c *Client) DroppedEvents() uint64 {
	return c.droppedEvents.Load()
}

// QueueDepth returns the current outbound-queue length, or zero when the
// client is in legacy blocking mode.
func (c *Client) QueueDepth() int {
	if c.queue == nil {
		return 0
	}
	return len(c.queue)
}

// SendData is a convenience for sending a data-only event.
// Equivalent to Send(Event{Data: data}).
func (c *Client) SendData(data string) error {
	return c.Send(Event{Data: data})
}

// SendComment sends a comment line. Useful for custom keep-alives.
func (c *Client) SendComment(text string) error {
	if !c.mu.TryLock() {
		if err := c.lockContended(); err != nil {
			return err
		}
	}
	defer c.mu.Unlock()

	if c.state != clientOpen {
		return c.holdComment(text)
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}

	c.buf = formatComment(c.buf, text)
	if _, err := c.sw.Write(c.buf); err != nil {
		c.cancel()
		return err
	}
	if err := c.sw.Flush(); err != nil {
		c.cancel()
		return err
	}
	return nil
}

// Close closes the SSE stream. Safe to call multiple times.
func (c *Client) Close() error {
	if !c.mu.TryLock() {
		// A Send or the drain holds the lock, maybe waiting for the client to
		// read (see waitRoom): end that wait before waiting for the lock.
		c.cancel()
		c.mu.Lock()
	}
	defer c.mu.Unlock()
	if c.state == clientClosed {
		return nil
	}
	starting := c.state == clientStarting
	c.leaveStart(clientClosed)
	c.cancel()
	if starting {
		// The stream has not written its headers. The StreamWriter is left to
		// the stream's own goroutine, which writes them and ends the response
		// (see the start in New); what the Client held is dropped.
		return nil
	}
	return c.sw.Close()
}

// leaveStart sets c.state to s, with c.mu held, and when the Client was
// starting drops what it held and wakes the Broker drains waiting for the
// start (awaitStart). Every way out of clientStarting goes through it.
func (c *Client) leaveStart(s uint8) {
	c.state = s
	c.starting.Store(false)
	if p := c.pre; p != nil {
		c.pre = nil
		if p.started != nil {
			close(p.started)
		}
	}
}

// awaitStart is a Broker drain's write to a Client that is not open, with c.mu
// held (and held again when it returns): while the Client is starting the
// drain waits for the start, as for a client that reads nothing, so the
// subscriber's queue fills and the Broker's slow-subscriber policy (Drop by
// default, or the OnSlowSubscriber callback) does what it does for such a
// client, with the Broker's counters (celeris#1595). The drain runs on its own
// goroutine, never on OnConnect's thread or a loop's. It returns nil once the
// Client is open, ErrClientClosed once it is closed, and the context's error
// if that ends first (a rejected OnConnect cancels it).
func (c *Client) awaitStart() error {
	for c.state == clientStarting {
		if c.pre == nil {
			c.pre = &preStart{}
		}
		if c.pre.started == nil {
			c.pre.started = make(chan struct{})
		}
		started := c.pre.started
		c.mu.Unlock()
		select {
		case <-started:
		case <-c.ctx.Done():
		}
		c.mu.Lock()
		if c.state == clientStarting {
			if err := c.ctx.Err(); err != nil {
				return err
			}
		}
	}
	if c.state == clientClosed {
		return ErrClientClosed
	}
	return nil
}

// holdEvent is a blocking-mode Send's event for a Client that is not open, with
// c.mu held. A closed Client returns ErrClientClosed, as before. A starting one
// is the slowest client a blocking Send meets: the Send would wait for it once
// more than 4 MiB (paceHigh) are unsent, and nothing may wait before the start,
// which cannot come while OnConnect, which may be the caller, runs. So up to that
// mark the event is held, to be written right after the stream's headers (see
// Client.open), and Send returns nil; past it the Send fails at once with
// celeris.ErrWaitBeforeDetach and the event is not taken, which is what an error
// from a blocking Send says. With a ReplayStore the event is appended to it at
// the start, not now, so that its ID follows those of the events replayed for
// Last-Event-ID and a replay never sends it twice; until then the hold keeps
// the event itself, and counts its entry and its strings as well as its bytes
// on the wire.
func (c *Client) holdEvent(e Event) error {
	if c.state == clientClosed {
		return ErrClientClosed
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if c.pre != nil && c.pre.bytes > int(paceHigh.Load()) {
		return celeris.ErrWaitBeforeDetach
	}
	c.buf = formatEvent(c.buf, &e)
	if c.replayStore != nil {
		kept := int(unsafe.Sizeof(heldEvent{})) + len(e.ID) + len(e.Event) + len(e.Data)
		if err := c.reserve(max(kept, len(c.buf))); err != nil {
			return err
		}
		c.pre.events = append(c.pre.events, heldEvent{at: len(c.pre.buf), e: ownEvent(e)})
		return nil
	}
	if err := c.reserve(len(c.buf)); err != nil {
		return err
	}
	c.pre.buf = append(c.pre.buf, c.buf...)
	return nil
}

// holdComment is SendComment's line for a Client that is not open. A comment
// never waits for the client, so it has no bound of its own: it is held up to
// holdLimit (see reserve).
func (c *Client) holdComment(text string) error {
	if c.state == clientClosed {
		return ErrClientClosed
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}
	c.buf = formatComment(c.buf, text)
	if err := c.reserve(len(c.buf)); err != nil {
		return err
	}
	c.pre.buf = append(c.pre.buf, c.buf...)
	return nil
}

// holdPrepared is WritePreparedEvent's event for a Client that is not open: as
// holdComment (WritePreparedEvent never waits for the client either). Its bytes
// are copied into the hold, so a caller that reuses a buffer behind a
// PreparedEvent cannot change what was held.
func (c *Client) holdPrepared(pe *PreparedEvent) error {
	if c.state == clientClosed {
		return ErrClientClosed
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if err := c.reserve(len(pe.bytes)); err != nil {
		return err
	}
	c.pre.buf = append(c.pre.buf, pe.bytes...)
	return nil
}

// reserve counts n more bytes held for the start, with c.mu held. A write that
// would take what the Client holds past holdLimit is refused as the engines
// refuse a write past their 64 MiB of unsent bytes: it returns
// celeris.ErrStreamRefused, and the stream is ended, which here means the Client
// is closed (what it held is dropped, its context cancelled, and the start
// writes the headers and the end of the response).
func (c *Client) reserve(n int) error {
	if c.pre == nil {
		c.pre = &preStart{}
	}
	if int64(c.pre.bytes+n) > holdLimit.Load() {
		c.leaveStart(clientClosed)
		c.cancel()
		return celeris.ErrStreamRefused
	}
	c.pre.bytes += n
	c.pre.writes++
	return nil
}

// open writes, with c.mu held and right after the stream's headers (and the
// retry line), the events replayed for the client's Last-Event-ID and then what
// the Client held, in the order it was given, and opens the Client: the Broker
// drains waiting for the start then write what their queues hold, and the
// queue of a queued Client is drained from here (its drain starts after this).
// A held event bound for the ReplayStore is appended now; if Append fails it is
// written with the ID it was given, as the queued drain does. A Client closed
// meanwhile ends the response instead (Close left the StreamWriter alone).
// After a write error the Client is open all the same, so that Close ends the
// stream as it did before the hold existed; the error is returned.
func (c *Client) open(missed []Event) error {
	sw := c.sw
	if c.state == clientClosed {
		return sw.Close()
	}
	p := c.pre
	c.leaveStart(clientOpen)
	for i := range missed {
		c.buf = formatEvent(c.buf, &missed[i])
		if _, err := sw.Write(c.buf); err != nil {
			return err
		}
	}
	if p != nil {
		at := 0
		for _, h := range p.events {
			if h.at > at {
				if _, err := sw.Write(p.buf[at:h.at]); err != nil {
					return err
				}
				at = h.at
			}
			e := h.e
			if id, err := appendQueued(c.ctx, c.replayStore, e); err == nil {
				e.ID = id
			}
			c.buf = formatEvent(c.buf, &e)
			if _, err := sw.Write(c.buf); err != nil {
				return err
			}
		}
		if at < len(p.buf) {
			if _, err := sw.Write(p.buf[at:]); err != nil {
				return err
			}
		}
	}
	return sw.Flush()
}

// abandonStart ends the stream at its start, with c.mu held and after the
// headers and the retry line, when the ReplayStore could not say what the
// client missed (Since failed with an error other than ErrLastIDUnknown).
// Nothing more is written: an event written now would carry an ID past the
// range the client missed, and its reconnect, from the ID it last saw, would
// skip that range for good. So the Sends the Client holds for the store, and
// those in its queue, are appended to the store (the reconnect, from the same
// Last-Event-ID, replays them after the missed events), the rest of the hold
// is dropped, and the Client is closed before it was ever open, so the Broker
// drains write nothing. The response is ended, as before the hold existed.
func (c *Client) abandonStart() error {
	if c.state == clientStarting {
		ctx := context.WithoutCancel(c.ctx)
		c.cancel()
		if p := c.pre; p != nil {
			for _, h := range p.events {
				_, _ = appendQueued(ctx, c.replayStore, h.e)
			}
		}
	drained:
		for c.queue != nil && c.replayStore != nil {
			select {
			case e := <-c.queue:
				_, _ = appendQueued(ctx, c.replayStore, e)
			default:
				break drained
			}
		}
		c.leaveStart(clientClosed)
	}
	return c.sw.Close()
}

// Context returns a context.Context that is cancelled when the client
// disconnects or the stream is closed.
func (c *Client) Context() context.Context {
	return c.ctx
}

// LastEventID returns the value of the Last-Event-ID header sent by the
// client on reconnection. Returns empty string for initial connections.
func (c *Client) LastEventID() string {
	return c.lastEventID
}

// acquireClient makes the Client of one stream. It is not pooled: a goroutine
// that outlived the handler may still hold it (a misuse the documentation
// forbids), and a pooled Client would hand that goroutine the next stream's
// writer. One allocation per stream, nothing per event. The Client starts
// clientStarting: until the stream's headers are written it holds what it is
// given (celeris#1595).
func acquireClient(ctx context.Context, sw *celeris.StreamWriter, cancel context.CancelFunc, lastEventID string) *Client {
	c := &Client{sw: sw, ctx: ctx, cancel: cancel, lastEventID: lastEventID, buf: make([]byte, 0, 256), state: clientStarting}
	c.starting.Store(true)
	return c
}

// releaseClient ends the Client for good: every later call returns
// ErrClientClosed (or the stream's cancelled context error) and touches
// nothing. ctx and cancel stay the stream's own (done, and harmless to call).
// The writes are under mu, as every other writer of closed and sw: a Close or
// a Send that a goroutine still has in flight does not race them.
func releaseClient(c *Client) {
	c.brokerRefs.Wait()
	c.mu.Lock()
	// A Client released without a Close (a rejected OnConnect) is closed too,
	// and what it held is dropped.
	c.leaveStart(clientClosed)
	c.sw = nil
	c.mu.Unlock()
	c.queueClosed.Store(true)
}

// New creates an SSE handler with the given config.
//
// Usage:
//
//	server.GET("/events", sse.New(sse.Config{
//	    Handler: func(client *sse.Client) {
//	        for msg := range messages {
//	            if err := client.Send(sse.Event{Data: msg}); err != nil {
//	                return
//	            }
//	        }
//	    },
//	}))
func New(config ...Config) celeris.HandlerFunc {
	cfg := defaultConfig
	if len(config) > 0 {
		cfg = config[0]
	}
	cfg = applyDefaults(cfg)
	cfg.validate()

	handler := cfg.Handler
	heartbeatInterval := cfg.HeartbeatInterval
	onConnect := cfg.OnConnect
	onDisconnect := cfg.OnDisconnect

	// Pre-format retry line if configured.
	var retryLine []byte
	if cfg.RetryInterval > 0 {
		retryLine = []byte("retry: " + strconv.Itoa(cfg.RetryInterval) + "\n\n")
	}

	var skip celeris.SkipHelper
	skip.Init(cfg.SkipPaths, cfg.Skip)

	// SSE response headers. Shared across handlers; safe because both
	// the H1 and H2 StreamWriter.WriteHeader implementations copy values
	// out of this slice synchronously and do not retain a reference.
	// See TestSSEStreamWriterDoesNotRetainHeaders in sse_test.go for the
	// pinned regression check.
	sseHeaders := [][2]string{
		{"content-type", "text/event-stream"},
		{"cache-control", "no-cache"},
		{"x-accel-buffering", "no"},
	}

	return func(c *celeris.Context) error {
		if skip.ShouldSkip(c) {
			return c.Next()
		}

		// Last-Event-ID is kept in the Client for the whole stream, so it is
		// cloned. On epoll and io_uring c.Header returns a view of the
		// engine's receive buffer: safe to compare while the request is
		// handled, unsafe to keep after it. Context.Detach below clones the
		// stream's header slice, not a string already read out of it, and
		// the engine keeps receiving into that buffer on a detached
		// connection.
		lastEventID := strings.Clone(c.Header("last-event-id"))

		// A stream that cannot be handed to a goroutine (no OnDetach hook:
		// HTTP/2) and is run by an event loop thread would hold that loop, and
		// send nothing, until it ends. It is refused here, before anything of
		// it is written and before OnConnect runs; the check at the end of this
		// function (EngineSupportsAsyncDetach) is the same test that runs the
		// stream inline. A HEAD request is answered at once below and holds
		// nothing. Nothing changes for HTTP/1, the std engine or a route on the
		// h2 worker pool (marked Async).
		if c.Method() != "HEAD" && !c.EngineSupportsAsyncDetach() {
			if err := ctxkit.RefuseLoopStream(c, "SSE stream"); err != nil {
				return err
			}
		}

		sw := c.StreamWriter()
		if sw == nil {
			return celeris.NewHTTPError(500, "SSE requires streaming support")
		}

		// celeris#421: HEAD is answered by the GET route. A HEAD client
		// wants the headers of the stream, not a stream that runs until it
		// goes away (and, detached, keeps its connection from serving the
		// next request). OnConnect still runs, and its rejection (auth) is
		// returned exactly as for GET (what reaches the wire then is
		// celeris#835). When it accepts, the headers are sent, the response
		// ends there and OnDisconnect runs at once; the Handler does not
		// run. The engine sends no body for HEAD.
		if c.Method() == "HEAD" {
			// The client's context is cancelled before this returns.
			ctx, cancel := context.WithCancel(c.Context())
			client := acquireClient(ctx, sw, cancel, lastEventID)
			if onConnect != nil {
				if err := onConnect(c, client); err != nil {
					cancel()
					releaseClient(client)
					return err
				}
			}
			// The headers and the end of the response under the Client's lock,
			// the Client going from starting to closed in one step: a Broker the
			// Client joined in OnConnect writes nothing to a response this
			// thread still owns. A HEAD response has no body, so what the
			// Client held is dropped (celeris#1595).
			client.mu.Lock()
			err := sw.WriteHeader(200, sseHeaders)
			client.leaveStart(clientClosed)
			cancel()
			if cerr := sw.Close(); err == nil {
				err = cerr
			}
			client.mu.Unlock()
			if onDisconnect != nil {
				onDisconnect(c, client)
			}
			releaseClient(client)
			return err
		}

		// Run OnConnect before writing headers so rejection can return
		// a proper HTTP error code to the client.
		ctx, cancel := context.WithCancel(c.Context())
		client := acquireClient(ctx, sw, cancel, lastEventID)
		// The stream is paced against the client's reading when it will have a
		// goroutine of its own (see waitRoom). Decided here, before OnConnect,
		// which can subscribe the Client to a Broker: the drain goroutine that
		// starts then reads the flag, and nothing orders that read with a write
		// made after OnConnect returns. A Send from OnConnect does not wait (the
		// stream is not detached yet).
		client.paced = c.EngineSupportsAsyncDetach()
		// What a Send reads without the stream's goroutine is set here too,
		// before OnConnect, and never written after: OnConnect can hand the
		// Client to other goroutines (a Broker's drain, an OnSlowSubscriber
		// callback that Sends), whose reads of these fields the go statements
		// and the Broker's lock order after these writes (celeris#1595). A
		// queued Send made before the stream has started goes to the queue,
		// which its drain empties only from the start: the queue fills as for
		// a client that reads nothing, and OnSlowClient runs as for one
		// (Client.starting keeps Block from waiting).
		client.replayStore = cfg.ReplayStore
		if cfg.MaxQueueDepth > 0 {
			client.queue = make(chan Event, cfg.MaxQueueDepth)
			client.onSlowClient = cfg.OnSlowClient
		}

		if onConnect != nil {
			if err := onConnect(c, client); err != nil {
				cancel()
				releaseClient(client)
				return err
			}
		}

		// celeris#494: on epoll/io_uring c.Context() is
		// context.Background() for every H1 stream, and a write only
		// fails once the engine has closed the conn (the StreamWriter
		// returns conn.ErrConnClosed then, since celeris#1067; before it
		// the writes were dropped without an error). Until the engine
		// has noticed, a write still returns nil, so a client that goes
		// away is invisible to this middleware unless the engine says
		// so. It already does, through
		// the two detached-conn callbacks the WebSocket middleware relies
		// on: H1State.OnError (recv EOF/ECONNRESET, send EPIPE, parse
		// error — fired before closeConn) and H1State.OnDetachClose
		// (fired inside closeConn/shutdown for every close cause,
		// including EPOLLERR/HUP-only closes, send-cap overflow, the idle
		// deadline and engine shutdown; gated on H1State.WSReady, which
		// the SetWSDetachClose setter itself stores). Route both into the
		// local cancel: client.Context() fires, Send returns ctx.Err(),
		// the heartbeat goroutine exits, the user handler returns and
		// runStream's defer tears down and calls done().
		//
		// Contract: both callbacks run on the engine thread UNDER
		// cs.detachMu and must not block. cancel() takes no celeris lock —
		// in particular not client.mu, which sits above detachMu in the
		// write path (sendBlocking holds client.mu while sw.Write → the
		// guarded writeFn → detachMu.Lock). Capture only the local
		// `cancel`: the Client is pooled and releaseClient nils
		// client.cancel, while the engine keeps OnError installed for the
		// conn's remaining lifetime, so a late fire must be a harmless
		// no-op on a finished ctx. Never call done(), client.Close() or
		// close(client.queue) from here — the defer chain owns teardown.
		//
		// Ordering: installed AFTER OnConnect, so a rejected request
		// leaves no stale hook on a keep-alive conn that keeps serving,
		// and BEFORE Detach, so a peer RST landing in the Detach window
		// is not lost. That is safe because in async mode the dispatch
		// goroutine holds cs.detachMu across ProcessH1 until OnDetach
		// publishes Detached and unlocks, so these writes are serialised
		// against every closeConn/OnError read; sync mode runs on the
		// engine thread itself. SetWSDetachClose goes last because its
		// setter publishes WSReady, whose only other effect is nil-ing
		// PauseRecv/ResumeRecv in closeConn — which SSE never reads.
		// On std SetWSErrorHandler is a no-op and SetWSDetachClose is
		// backed by net/http's request context (internal/engine/std/bridge.go),
		// so a client that goes away cancels the ctx there as well.
		// Both are no-ops on H2 streams (no OnWS* hooks).
		c.SetWSErrorHandler(func(_ error) { cancel() })
		c.SetWSDetachClose(cancel)

		done := c.Detach()

		// Engine asymmetry (celeris#273):
		//
		//   - native engines (epoll, io_uring): the handler runs on the
		//     event-loop thread (sync) or the per-conn dispatch
		//     goroutine (AsyncHandlers=true). A handler that blocks —
		//     and every SSE handler blocks until the client disconnects
		//     — blocks the engine from processing this conn's writes,
		//     so the response headers and every Send sit in the engine
		//     buffer forever. The middleware therefore spawns its own
		//     goroutine to drive the stream and returns from the
		//     request handler immediately, freeing the engine thread.
		//   - std engine: the handler runs in net/http's per-request
		//     goroutine. Returning from the request handler signals
		//     "response complete" and net/http closes the conn. The
		//     middleware must run the stream inline.
		//
		// Pre-v1.4.4 the middleware always ran inline, which manifested
		// as the SSE row of celeris#273's repro matrix
		// (iouring|epoll × any AsyncHandlers → TIMEOUT on /events).
		//
		// Disconnect detection on the native engines is engine-driven
		// via the SetWSErrorHandler/SetWSDetachClose hooks installed
		// above (celeris#494); the heartbeat keeps proxies/NATs from
		// idling the stream out and is how std notices a dead peer, not
		// the primary liveness signal.
		// heartbeatDone is closed by the heartbeat goroutine on exit so the
		// defer can wait for it before returning the Client to the pool.
		// Without this, the goroutine could read client.state after a
		// future test reused the pooled Client (data race).
		var heartbeatDone chan struct{}

		// writeErr captures the first error from sw.WriteHeader /
		// sw.Write / sw.Flush during the bootstrap (pre-handler) phase
		// so the inline std-engine path can surface it as the request
		// handler's return value — preserves the v1.4.3 contract that
		// TestWriteErrorOnHeaders pins. The native-engine goroutine
		// path returns nil from the request handler before bootstrap
		// runs, so it discards writeErr (the engine has already
		// committed to "this conn is detached and the stream owns it").
		var writeErr error

		runStream := func() {
			defer func() {
				// Tear-down ordering — load-bearing:
				//
				//   1. queueClosed.Store(true) — fast-path Send check.
				//   2. cancel() — wakes any Send parked in
				//      ClientPolicyBlock's select on c.ctx.Done(). MUST
				//      precede close(c.queue): a producer that observed
				//      queueClosed==false in the fast path can be in the
				//      select at the moment we close the queue, and would
				//      panic on send-to-closed-chan if ctx was not
				//      already done. With cancel ahead of close, the
				//      ctx.Done() arm of the select wins instead.
				//   3. close(c.queue) — drain goroutine ranges to
				//      completion, flushing in-queue events.
				//   4. <-c.drainDone — join the drain.
				//   5. client.Close() — idempotent; cancel already fired,
				//      so this is just the sw.Close + closed=true bookkeeping.
				if client.queue != nil {
					client.queueClosed.Store(true)
					cancel()
					close(client.queue)
				}
				if client.drainDone != nil {
					<-client.drainDone
				}
				_ = client.Close()
				if heartbeatDone != nil {
					<-heartbeatDone
				}
				if onDisconnect != nil {
					onDisconnect(c, client)
				}
				releaseClient(client)
				// Ask the engine to reap the connection now that the
				// stream is over. After Detach the native engines apply
				// neither ReadTimeout nor IdleTimeout to this conn (checkTimeouts
				// honours only IdleDeadlineNs for them on Detached conns; the
				// write timeout applies as "no progress for WriteTimeout", see
				// the package documentation) and never serve another request on
				// it, so without
				// this a finished SSE conn stays open, holding its fd and
				// connState, until the peer happens to close. This is not
				// what protects the stream from bytes the peer sends on the
				// conn while it is live, or after it: ProcessH1 closes a
				// Detached conn that has no WebSocket sink with
				// errConnectionClose instead of parsing those bytes as a
				// new request on the cached stream/Context (celeris#497,
				// internal/conn/h1.go).
				// A 1 ns deadline makes the next idle sweep run closeConn:
				// OnDetachClose fires our (idempotent, already spent)
				// cancel and the engine sends FIN after the terminal chunk
				// (io_uring defers the fd close until pending sends drain;
				// epoll's guarded fn flushed inline). Atomic store; MUST
				// precede done() because c is returned to the pool once
				// detachDone closes. No-op on std and H2 (no hook).
				c.SetWSIdleDeadline(1)
				done()
			}()

			// The start (celeris#1595). Until the Client is open, a write to it
			// from anywhere (a Send or SendComment from OnConnect, a Broker the
			// Client joined there, a goroutine OnConnect started) is held, not
			// written: nothing reaches the connection before the status line
			// and the headers. The headers and the retry line are written under
			// the Client's lock while it is still starting, so that no held
			// write can be ahead of them; then the store is asked for the
			// events since Last-Event-ID, without the lock, as before; then,
			// under the lock again, Client.open writes those events and what
			// the Client held, in order, and opens it.
			client.mu.Lock()
			if client.state == clientClosed {
				// Closed before its start (Close in OnConnect, or a Broker's
				// Close policy): the response is the headers and its end.
				err := sw.WriteHeader(200, sseHeaders)
				if err == nil {
					err = sw.Close()
				}
				client.mu.Unlock()
				writeErr = err
				return
			}
			if err := sw.WriteHeader(200, sseHeaders); err != nil {
				client.leaveStart(clientOpen) // Close ends the stream, as before
				client.mu.Unlock()
				writeErr = err
				cancel()
				return
			}

			// Flush the SSE response headers immediately so EventSource
			// clients can begin reading. Without this, the std engine
			// buffers headers until the first body byte — fine for
			// handlers that Send right away, but a deadlock for broker
			// patterns that Subscribe and wait for the next Publish.
			// The retry line piggybacks on the same flush when set.
			var err error
			if len(retryLine) > 0 {
				_, err = sw.Write(retryLine)
			}
			if err == nil {
				err = sw.Flush()
			}
			if err != nil {
				client.leaveStart(clientOpen)
				client.mu.Unlock()
				writeErr = err
				return
			}
			client.mu.Unlock()

			// Replay missed events from the previous session, if any.
			// ErrLastIDUnknown is the documented "fresh start" signal:
			// silently fall through and let Handler decide; the user's
			// Handler can still consult client.LastEventID() to react to
			// the unknown cursor itself. Another error ends the stream after
			// the headers and the retry line, with nothing more written
			// (abandonStart): the client reconnects from the same
			// Last-Event-ID, and what the Client held for the store is in it.
			//
			// The Client is still starting while the store is asked, and
			// open writes the replay under the lock it holds through the
			// held writes: that is load-bearing for Last-Event-ID
			// monotonicity. A concurrent Send (e.g. via a Broker.Publish that
			// fires before the handler reaches its Subscribe) is held until
			// the replay is written instead of interleaving a newer event
			// mid-replay (if the client disconnected mid-replay it would
			// record the newer event's ID and skip the replay tail on its
			// next reconnect), and a held Send is appended to the store only
			// after Since, so the replay never includes it.
			var missed []Event
			var replayErr error
			if cfg.ReplayStore != nil && lastEventID != "" {
				missed, replayErr = cfg.ReplayStore.Since(ctx, lastEventID)
				if replayErr != nil {
					missed = nil
					if errors.Is(replayErr, ErrLastIDUnknown) {
						replayErr = nil
					}
				}
			}
			client.mu.Lock()
			if replayErr != nil {
				_ = client.abandonStart()
				client.mu.Unlock()
				return
			}
			wasClosed := client.state == clientClosed
			err = client.open(missed)
			client.mu.Unlock()
			if err != nil || wasClosed {
				return
			}

			// Start per-client drain goroutine when queued-send mode is active.
			// Stays in lockstep with the handler lifecycle: started once the
			// Client is open, so the channel cannot leak events written before
			// the client even saw the response, joined in the defer above. The
			// queue itself was made before OnConnect.
			if client.queue != nil {
				client.drainDone = make(chan struct{})
				go client.drain()
			}

			// Start heartbeat goroutine.
			if heartbeatInterval > 0 {
				heartbeatDone = make(chan struct{})
				go func() {
					defer close(heartbeatDone)
					ticker := time.NewTicker(heartbeatInterval)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							client.mu.Lock()
							if client.state != clientOpen {
								client.mu.Unlock()
								return
							}
							_, err := sw.Write(heartbeatBytes)
							if err == nil {
								err = sw.Flush()
							}
							client.mu.Unlock()
							if err != nil {
								cancel()
								return
							}
						}
					}
				}()
			}

			handler(client)
		}

		if c.EngineSupportsAsyncDetach() {
			// The stream has a goroutine of its own and the engine's write
			// does not wait for the client: it is paced against its reading (see
			// waitRoom; client.paced was set before OnConnect).
			go runStream()
			return nil
		}
		runStream()
		return writeErr
	}
}
