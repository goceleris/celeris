package redis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/goceleris/celeris/driver/internal/async"
	"github.com/goceleris/celeris/internal/engine"
)

// spinIterations is the number of spin loops the caller performs before
// parking on doneCh. The mix of tight spins and Gosched yields is tuned so
// the first few checks happen immediately (catching ultra-fast in-memory
// Redis responses without any scheduler overhead) before falling back to
// cooperative yields that let the epoll worker goroutine run.
const spinIterations = 64

// syncRoundTripper is the optional interface that the Linux event-loop worker
// implements. The Redis conn caches it at dial time to avoid repeated type
// assertions on the hot path.
type syncRoundTripper interface {
	WriteAndPoll(fd int, data []byte, rbuf []byte, onRecv func([]byte)) (ok bool, err error)
}

// syncBusyRoundTripper is the no-yield variant of syncRoundTripper. Drivers
// opened WithEngine(srv) — where the caller is the celeris HTTP engine's
// LockOSThread'd worker goroutine — use this path. Its Phase B skips
// runtime.Gosched() to avoid the stoplockedm+startlockedm futex storm
// that locked Ms incur on every Gosched.
type syncBusyRoundTripper interface {
	WriteAndPollBusy(fd int, data []byte, rbuf []byte, onRecv func([]byte)) (ok bool, err error)
}

// syncMultiRoundTripper extends syncRoundTripper for pipeline workloads.
// WriteAndPollMulti writes data, then repeatedly polls until isDone returns
// true. beforeRearm runs under recvMu before EPOLLIN is re-armed, allowing
// the driver to transition dispatch state atomically. Used by execManyInto
// to eliminate event-loop hops for bulk responses.
type syncMultiRoundTripper interface {
	WriteAndPollMulti(fd int, data []byte, rbuf []byte, onRecv func([]byte), isDone func() bool, beforeRearm func()) (ok bool, err error)
}

// redisConn is a single connection driven by a celeris event loop. It owns a
// redisState decoder and exposes helper methods for encoding commands and
// awaiting replies.
//
// Two I/O modes coexist. useDirect discriminates; fields for the unused
// mode are zero.
//
//   - Engine-integrated (cfg.Engine != nil, !AsyncHandlers): fd + loop +
//     sync round-trips via WriteAndPoll / WriteAndPollBusy. Driver FDs
//     share the celeris HTTP engine's LockOSThread'd worker. Direct
//     net.Conn.Read on that locked M would futex-storm.
//   - Direct (AsyncHandlers=true, or the WithEngine fallback for an engine
//     without a sync round-trip, cmd pool only): tcp holds the live
//     *net.TCPConn; exec() writes and reads directly on the caller's
//     goroutine, parked in Go's netpoll or, for a slow pipeline or Tx reply
//     on linux, waiting in poll(2) on its thread (celeris#854, see
//     direct_wait.go). Pub/sub conns still use the mini-loop path —
//     unsolicited server-push messages need event-loop delivery.
type redisConn struct {
	useDirect bool

	// Direct-mode fields.
	tcp *net.TCPConn
	// tcpFd caches the raw fd for MSG_DONTWAIT peeks before falling
	// through to tcp.Read (which parks the G via Go's netpoll; a slow
	// pipeline or Tx reply may wait in poll(2) first, see direct_wait.go). A
	// single non-blocking peek catches loopback-fast responses without
	// paying the netpoll wakeup round-trip. Zero when unavailable.
	tcpFd sockFD

	// Engine-integrated fields.
	fd       int
	loop     engine.WorkerLoop
	workerID int
	// file pins the *os.File that wraps fd. Without this reference the File
	// becomes GC-eligible after dial and its finalizer closes fd, producing
	// sporadic "bad file descriptor" errors on subsequent writes.
	file *os.File

	// sync is non-nil when the worker supports synchronous round-trip
	// (write+poll on the caller's goroutine). Cached at dial time.
	// When useBusy is true, we prefer syncBusy and fall back to sync.
	sync syncRoundTripper
	// syncBusy is non-nil when the worker supports the no-yield busy-poll
	// variant. Drivers opened WithEngine dispatch through this to skip
	// the locked-M futex storm. Cached at dial time.
	syncBusy syncBusyRoundTripper
	// useBusy routes exec through syncBusy when set — true when the driver
	// was opened WithEngine (caller is a LockOSThread'd engine worker).
	useBusy bool
	// syncMulti is non-nil when the worker supports multi-response poll.
	// Used by execManyInto for pipeline workloads. Cached at dial time.
	syncMulti syncMultiRoundTripper
	// syncBuf is the per-conn read buffer used by the sync round-trip path.
	// Allocated lazily on first use.
	syncBuf []byte

	// onRecvFn / onCloseFn cache the method-value closures bound to this
	// redisConn. Hot sync paths (WriteAndPoll on every command, every
	// pipeline) would otherwise re-create `c.onRecv` per call, which Go's
	// compiler heap-allocates whenever the receiver escapes into a func
	// argument.
	onRecvFn  func([]byte)
	onCloseFn func(error)

	// pollIsDoneFn / pollBeforeRearmFn are cached method values used by
	// execManyCore's WriteAndPollMulti call. They read per-call state
	// from c.state (multiPollLastReq, syncPipeReqs, syncPipeIdx) instead
	// of capturing local variables, so they can be created once at dial
	// time and re-used per pipeline batch — saving two closure allocations
	// per Exec call.
	pollIsDoneFn      func() bool
	pollBeforeRearmFn func()

	state *redisState
	cfg   Config

	// perConnWriter protects Writer + Write path serialization.
	writerMu sync.Mutex

	createdAt  time.Time
	lastUsedAt atomic.Int64

	maxLifetime time.Duration
	maxIdleTime time.Duration

	closeOnce sync.Once
	// unregOnce makes unregister (and so Close) call the loop's
	// UnregisterConn for this conn's number at most once.
	unregOnce sync.Once
	closed    atomic.Bool
	closeErr  atomic.Pointer[errBox]

	// dirty marks the conn as potentially inside a MULTI. Set by commands.go
	// when the caller issues MULTI; cleared on EXEC/DISCARD; consulted by
	// [resetSession] to send DISCARD only when needed.
	dirty atomic.Bool

	// pinned tracks how many callers acquired this conn via pinnedConnKey.
	// releaseCmd is a no-op while pinned > 0; the original acquirer handles
	// the real release.
	pinned atomic.Int32

	// onPubSubCloseMu guards onPubSubClose. Registered by [PubSub] so a
	// transport-level close can wake the PubSub's reconnect goroutine.
	onPubSubCloseMu sync.Mutex
	onPubSubClose   func(error)

	// directWaitEWMA is the moving average, in ns, of the first-chunk wait of
	// this conn's pipeline Execs, and directBlockOn the wait it selects: true
	// means poll(2) rather than Go's netpoll (celeris#854, see direct_wait.go).
	// Both are read and written under writerMu. They sit at the end of the
	// struct so that every other field keeps its offset.
	directWaitEWMA int64
	directBlockOn  bool
	// netpollByDefault makes an unset CELERIS_REDIS_DIRECT_WAIT mean netpoll on
	// this conn: set by the pool for the configurations the auto default was
	// not measured on (see newDirectCmdPool). An explicit auto or block ignores it.
	netpollByDefault bool
	// wake is the watcher of a direct conn on the cancel of the context of a
	// blocking command (wake.go). Used under writerMu.
	wake wakeState
}

// errBox wraps an error for atomic.Pointer — atomic.Value panics on type
// mismatch (io.EOF, *net.OpError, *errors.errorString all hit the driver's
// close path), so we normalize through a pointer-friendly wrapper.
type errBox struct{ err error }

// setPubSubCloseHook registers fn to be invoked once when the conn closes
// while in pubsub mode. Pass nil to clear.
func (c *redisConn) setPubSubCloseHook(fn func(error)) {
	c.onPubSubCloseMu.Lock()
	c.onPubSubClose = fn
	c.onPubSubCloseMu.Unlock()
}

// notifyPubSubClose invokes the registered pubsub close hook, if any.
func (c *redisConn) notifyPubSubClose(err error) {
	c.onPubSubCloseMu.Lock()
	fn := c.onPubSubClose
	c.onPubSubClose = nil
	c.onPubSubCloseMu.Unlock()
	if fn != nil {
		go fn(err)
	}
}

// aLongTimeAgo is a deadline in the past: it ends a read in progress.
var aLongTimeAgo = time.Unix(1, 0)

// directHooks are the seams of the direct-mode cancel, set by tests
// (celeris#1250). Nil in production; a field left nil is not called.
type directHooks struct {
	// beforeDeadline runs in execDirectBuf and execManyDirect before the socket
	// deadline is set from ctx's.
	beforeDeadline func(c *redisConn)
	// interrupted runs after the cancel hook has set the past deadline.
	interrupted func(c *redisConn)
	// afterHandshake runs when the handshake's commands have returned, before
	// the cancel hook is stopped.
	afterHandshake func(c *redisConn)
}

var testHookDirect atomic.Pointer[directHooks]

// interruptDirect ends the read in progress on tcp, which belongs to c: a
// deadline in the past, not a close (see handshake).
func (c *redisConn) interruptDirect(tcp *net.TCPConn) {
	_ = tcp.SetDeadline(aLongTimeAgo)
	if h := testHookDirect.Load(); h != nil && h.interrupted != nil {
		h.interrupted(c)
	}
}

// dialDirectRedisConn dials a TCP connection in direct mode: no mini-loop
// registration, no fd extraction. The conn keeps the live *net.TCPConn
// and does Write/Read on the caller's goroutine via Go's netpoll.
func dialDirectRedisConn(ctx context.Context, cfg Config) (*redisConn, error) {
	timeout := cfg.DialTimeout
	if timeout <= 0 {
		timeout = defaultDialTimeout
	}
	dialer := net.Dialer{Timeout: timeout}
	raw, err := dialer.DialContext(ctx, "tcp", cfg.Addr)
	if err != nil {
		return nil, err
	}
	tcp, ok := raw.(*net.TCPConn)
	if !ok {
		_ = raw.Close()
		return nil, fmt.Errorf("celeris-redis: expected *net.TCPConn, got %T", raw)
	}
	_ = tcp.SetNoDelay(true)
	var rawFd sockFD
	if sc, scErr := tcp.SyscallConn(); scErr == nil {
		_ = sc.Control(func(fd uintptr) { rawFd = peekFD(fd) })
	}
	c := &redisConn{
		useDirect: true,
		tcp:       tcp,
		tcpFd:     rawFd,
		state:     newRedisState(),
		cfg:       cfg,
		createdAt: time.Now(),
	}
	c.lastUsedAt.Store(time.Now().UnixNano())
	// The handshake interrupts its own reads when ctx ends (see handshake).
	err = c.handshake(ctx)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// onRecv runs on the worker goroutine.
func (c *redisConn) onRecv(data []byte) {
	if err := c.state.processRedis(data); err != nil {
		c.closeErr.Store(&errBox{err: err})
		c.closed.Store(true)
		c.state.drainWithError(err)
		c.state.failSyncPipe(err)
		c.notifyPubSubClose(err)
	}
}

// onClose runs on the worker goroutine when the FD closes.
func (c *redisConn) onClose(err error) {
	if err == nil {
		err = io.EOF
	}
	c.closeErr.Store(&errBox{err: err})
	c.closed.Store(true)
	c.state.drainWithError(err)
	c.notifyPubSubClose(err)
}

// pollIsDone is the eventloop.WriteAndPollMulti predicate. Bound as a
// cached method value (pollIsDoneFn) at dial time so repeated Pipeline
// calls can reuse it without allocating a closure each invocation.
func (c *redisConn) pollIsDone() bool {
	last := c.state.multiPollLastReq
	return last != nil && last.finished.Load()
}

// pollBeforeRearm is the eventloop.WriteAndPollMulti pre-rearm callback.
// It runs under recvMu, with EPOLLIN still masked, and transitions any
// un-dispatched requests from sync-pipeline (direct-index) dispatch to
// bridge (queue) dispatch so the event loop can deliver any remaining
// responses cleanly. Bound once at dial time.
func (c *redisConn) pollBeforeRearm() {
	dispatched := c.state.syncPipeIdx
	reqs := c.state.syncPipeReqs
	c.state.syncPipeReqs = nil
	c.state.syncPipeIdx = 0
	c.state.multiPollLastReq = nil
	for i := dispatched; i < len(reqs); i++ {
		c.state.bridge.Enqueue(reqs[i])
	}
}

// unlockWriterLoop ends a use of c.state.writer's buffer on a path that hands
// it to an event loop, and releases writerMu. The buffer is no longer needed
// once the write has returned (the loops copy it), so a buffer that a big
// command grew past protocol.MaxRetainedBuf is dropped here, not kept by an
// idle conn for its whole life. The driver's own loop, where a client lands
// today, took no command of 4 MiB or more before #1362 (it refused it), so a
// client there has no repeated big command to slow down. The direct path (a net.Conn) does not come here: it takes such
// commands as it always did and keeps its buffer, so repeating one costs what
// it did. It costs one capacity compare per command on the loop paths.
func (c *redisConn) unlockWriterLoop() {
	c.state.writer.Release()
	c.writerMu.Unlock()
}

// writeCommand encodes and sends one command. The writer's internal buffer
// is passed directly to loop.Write — all current engine implementations
// either copy the bytes (iouring / epoll / linux eventloop drivers append
// into their own send buffer) or write synchronously (std eventloop), so the
// slice is safe to reuse once Write returns. writerMu serializes access so
// two concurrent writes on the same conn can't clobber each other's buffer.
//
//nolint:unparam // returned buffer retained for async callers that reuse it
func (c *redisConn) writeCommand(args ...string) ([]byte, error) {
	c.writerMu.Lock()
	defer c.unlockWriterLoop()
	// A closed conn's number may name another socket by now (celeris#929):
	// refuse instead of writing to it. This is an early refusal, not a
	// guard against a Close that lands after the check; a caller that can
	// race Close (PubSub) must keep Close from releasing the number while
	// its write is in flight (see PubSub.ctlMu).
	if c.closed.Load() {
		return nil, ErrClosed
	}
	buf := c.state.writer.WriteCommand(args...)
	if err := c.loop.Write(c.fd, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// sendRaw writes a pre-serialized byte slice.
func (c *redisConn) sendRaw(data []byte) error {
	if c.useDirect {
		c.writerMu.Lock()
		_, err := c.tcp.Write(data)
		c.writerMu.Unlock()
		return err
	}
	return c.loop.Write(c.fd, data)
}

// execDirect is the direct-mode exec path. Writes the encoded command on
// the caller's goroutine via net.TCPConn.Write, then drives net.TCPConn.Read
// until onRecv finishes the request. Go's netpoll parks the goroutine on
// EPOLLIN transparently.
func (c *redisConn) execDirect(ctx context.Context, req *redisRequest, args ...string) (*redisRequest, error) {
	c.writerMu.Lock()
	buf := c.state.writer.WriteCommand(args...)
	// A command that blocks on the server is also ended by the cancel of a context
	// that can be canceled and has no deadline (wake.go); for any other command, for a
	// context that cannot end and for one with a deadline (the socket's deadline ends
	// the wait) nothing is watched. The command is looked at first: asking an ordinary
	// command's context for its Done channel would allocate it (a stdlib cancelCtx
	// makes the channel on the first call), which v1.5.11 never did there.
	watch := isBlockingCommand(args) && ctx.Done() != nil
	if watch {
		_, hasDeadline := ctx.Deadline()
		watch = !hasDeadline
	}
	return c.execDirectBuf(ctx, req, buf, watch)
}

// execDirectBuf is the buffer-taking core of execDirect. The caller MUST hold
// c.writerMu on entry; execDirectBuf releases it (it holds the lock for the
// whole write+read round trip so concurrent writes can't clobber the buffer).
// Shared by execDirect / exec2 / exec3.
func (c *redisConn) execDirectBuf(ctx context.Context, req *redisRequest, buf []byte, watch bool) (*redisRequest, error) {
	defer c.writerMu.Unlock()
	if c.syncBuf == nil {
		c.syncBuf = make([]byte, 16<<10)
	}
	if dl, ok := ctx.Deadline(); ok {
		tcp := c.tcp
		if h := testHookDirect.Load(); h != nil && h.beforeDeadline != nil {
			h.beforeDeadline(c)
		}
		_ = tcp.SetDeadline(dl)
		defer func() {
			if c.tcp != nil {
				_ = c.tcp.SetDeadline(time.Time{})
			}
		}()
		// A cancel that set a past deadline before the line above is not lost.
		if err := ctx.Err(); err != nil {
			_ = c.closeWithErr(err)
			return req, err
		}
	}
	// A blocking command waits for the server for as long as it is told to, so the
	// cancel of its context ends the wait as well (wake.go); the deadline of a
	// context is the socket deadline above, with nothing registered.
	if watch {
		c.armWake(ctx)
		defer c.disarmWake()
		if err := ctx.Err(); err != nil {
			_ = c.closeWithErr(err)
			return req, err
		}
	}
	if _, err := c.tcp.Write(buf); err != nil {
		err = ctxIOError(ctx, err)
		_ = c.closeWithErr(err)
		return req, err
	}
	for !req.finished.Load() {
		// One non-blocking peek before paying netpoll wakeup. For tiny
		// Redis replies (10-byte GET, +PONG\r\n, etc.) the response is
		// usually already in the kernel recv buffer by the time the
		// server has echoed it back on loopback. Peek catches that
		// common case in a single syscall — tcp.Read's G-park adds
		// ~1-2µs per read and costs measurable RPS at 90k+.
		if c.tcpFd > 0 {
			if n, _, perr := syscall.Recvfrom(c.tcpFd, c.syncBuf, msgDontWait); n > 0 {
				c.onRecv(c.syncBuf[:n])
				continue
			} else if perr != nil && perr != syscall.EAGAIN && perr != syscall.EWOULDBLOCK {
				_ = c.closeWithErr(perr)
				return req, perr
			}
		}
		n, err := c.tcp.Read(c.syncBuf)
		if n > 0 {
			c.onRecv(c.syncBuf[:n])
		}
		if err != nil {
			err = ctxIOError(ctx, err)
			_ = c.closeWithErr(err)
			return req, err
		}
	}
	return req, req.resultErr
}

// execManyDirect is the direct-mode pipeline path. Writes `data` once,
// enqueues all reqs into the bridge, reads until the last req fires.
func (c *redisConn) execManyDirect(ctx context.Context, data []byte, reqs []*redisRequest) ([]*redisRequest, error) {
	n := len(reqs)
	last := reqs[n-1]
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	// Reset the copy slab so this batch's typed replies reuse the backing
	// array of the previous Exec instead of appending to it (celeris#854).
	// The previous Exec's results were re-homed into the Pipeline's own slab
	// before it returned, and the direct path never hands out slab-backed
	// Values (copyFallback), so nothing aliases the bytes overwritten here.
	c.state.copySlab = c.state.copySlab[:0]
	for i := 0; i < n; i++ {
		c.state.bridge.Enqueue(reqs[i])
	}
	if c.syncBuf == nil {
		c.syncBuf = make([]byte, 64<<10)
	}
	if dl, ok := ctx.Deadline(); ok {
		tcp := c.tcp
		if h := testHookDirect.Load(); h != nil && h.beforeDeadline != nil {
			h.beforeDeadline(c)
		}
		_ = tcp.SetDeadline(dl)
		defer func() {
			if c.tcp != nil {
				_ = c.tcp.SetDeadline(time.Time{})
			}
		}()
		// A cancel that set a past deadline before the line above is not lost.
		if err := ctx.Err(); err != nil {
			_ = c.closeWithErr(err)
			return reqs, err
		}
	}
	if _, err := c.tcp.Write(data); err != nil {
		err = ctxIOError(ctx, err)
		_ = c.closeWithErr(err)
		return reqs, err
	}
	// Auto (the default on linux, for the pools it was measured on) and block
	// mode (celeris#854) wait for the reply elsewhere; netpoll mode
	// (CELERIS_REDIS_DIRECT_WAIT=netpoll) runs the loop below unchanged, with
	// nothing added but this one load of the mode. Never off linux.
	if directBlockSupported {
		if mode := c.directWait(); mode != directWaitNetpoll {
			return reqs, c.awaitDirectReplies(ctx, mode, last)
		}
	}
	for !last.finished.Load() {
		if c.tcpFd > 0 {
			if rn, _, perr := syscall.Recvfrom(c.tcpFd, c.syncBuf, msgDontWait); rn > 0 {
				c.onRecv(c.syncBuf[:rn])
				continue
			} else if perr != nil && perr != syscall.EAGAIN && perr != syscall.EWOULDBLOCK {
				_ = c.closeWithErr(perr)
				return reqs, perr
			}
		}
		rn, err := c.tcp.Read(c.syncBuf)
		if rn > 0 {
			c.onRecv(c.syncBuf[:rn])
		}
		if err != nil {
			err = ctxIOError(ctx, err)
			_ = c.closeWithErr(err)
			return reqs, err
		}
	}
	return reqs, nil
}

// exec sends a command and waits for the reply. The caller receives an
// alias'd Value — it must copy out before returning control.
func (c *redisConn) exec(ctx context.Context, args ...string) (*redisRequest, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	req := getRequest(ctx)
	c.state.bridge.Enqueue(req)

	// Direct-mode path: net.TCPConn.Write + Read on the caller's goroutine.
	// Go's netpoll handles EPOLLIN parking. Used when no engine was
	// supplied or when the engine dispatches handlers asynchronously.
	if c.useDirect {
		return c.execDirect(ctx, req, args...)
	}

	// Sync fast path: write the command and poll for the response on the
	// calling goroutine. Eliminates the event-loop context switch and the
	// doneCh futex park/wake for single-command round trips.
	if c.sync != nil {
		c.writerMu.Lock()
		buf := c.state.writer.WriteCommand(args...)
		return c.execSyncBuf(ctx, req, buf)
	}

	// Async path.
	if _, err := c.writeCommand(args...); err != nil {
		_ = c.closeWithErr(err)
		return nil, err
	}
	return req, c.wait(ctx, req)
}

// exec2 is the fixed-arity sibling of [redisConn.exec] for 2-arg commands
// (e.g. GET key). It encodes via [protocol.Writer.WriteCommand2], avoiding
// the per-call []string{...} argument slice that the variadic exec heap-
// allocates. Wire bytes are byte-identical to exec("GET", key).
func (c *redisConn) exec2(ctx context.Context, a0, a1 string) (*redisRequest, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	req := getRequest(ctx)
	c.state.bridge.Enqueue(req)

	if c.useDirect {
		c.writerMu.Lock()
		buf := c.state.writer.WriteCommand2(a0, a1)
		return c.execDirectBuf(ctx, req, buf, false)
	}
	if c.sync != nil {
		c.writerMu.Lock()
		buf := c.state.writer.WriteCommand2(a0, a1)
		return c.execSyncBuf(ctx, req, buf)
	}
	c.writerMu.Lock()
	buf := c.state.writer.WriteCommand2(a0, a1)
	err := c.loop.Write(c.fd, buf)
	c.unlockWriterLoop()
	if err != nil {
		_ = c.closeWithErr(err)
		return nil, err
	}
	return req, c.wait(ctx, req)
}

// exec3 is the fixed-arity sibling of [redisConn.exec] for 3-arg commands
// (e.g. SET key val). Same allocation rationale as [redisConn.exec2].
func (c *redisConn) exec3(ctx context.Context, a0, a1, a2 string) (*redisRequest, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	req := getRequest(ctx)
	c.state.bridge.Enqueue(req)

	if c.useDirect {
		c.writerMu.Lock()
		buf := c.state.writer.WriteCommand3(a0, a1, a2)
		return c.execDirectBuf(ctx, req, buf, false)
	}
	if c.sync != nil {
		c.writerMu.Lock()
		buf := c.state.writer.WriteCommand3(a0, a1, a2)
		return c.execSyncBuf(ctx, req, buf)
	}
	c.writerMu.Lock()
	buf := c.state.writer.WriteCommand3(a0, a1, a2)
	err := c.loop.Write(c.fd, buf)
	c.unlockWriterLoop()
	if err != nil {
		_ = c.closeWithErr(err)
		return nil, err
	}
	return req, c.wait(ctx, req)
}

// execSyncBuf drives the sync fast path given an already-encoded command
// buffer. The caller MUST hold c.writerMu on entry; execSyncBuf releases it.
// Shared by exec / exec2 / exec3 so the fixed-arity paths reuse the exact
// poll logic without re-encoding.
func (c *redisConn) execSyncBuf(ctx context.Context, req *redisRequest, buf []byte) (*redisRequest, error) {
	if c.syncBuf == nil {
		c.syncBuf = make([]byte, 16<<10)
	}
	ok, err := c.pollSync(buf)
	if err != nil {
		_ = c.closeWithErr(err)
		return nil, err
	}
	if ok {
		select {
		case <-req.doneCh:
			return req, req.resultErr
		default:
		}
		// Response processed but doneCh not yet signaled — rare, fall
		// through to normal wait.
	}
	// EAGAIN or partial: fall through to blocking wait.
	return req, c.wait(ctx, req)
}

// errSyncAborted is the close cause of a conn whose sync round trip ended in a
// panic or a runtime.Goexit.
var errSyncAborted = errors.New("celeris-redis: sync round trip aborted by a panic or Goexit")

// pollSync runs the sync round trip for buf and releases c.writerMu, which the
// caller holds on entry, however it ends. The poll runs the caller's onRecv
// path (a RESP3 OnPush handler among it), so it can panic or call
// runtime.Goexit; a recovered panic would otherwise leave writerMu locked, and
// the conn's reader mid-frame, for the next command on a conn the caller still
// holds. When the poll does not return, the conn is closed (closeWithErr, the
// same poisoning every error path here uses) so no command reuses it.
func (c *redisConn) pollSync(buf []byte) (bool, error) {
	returned := false
	defer c.endPoll(&returned)
	var ok bool
	var err error
	if c.useBusy {
		ok, err = c.syncBusy.WriteAndPollBusy(c.fd, buf, c.syncBuf, c.onRecvFn)
	} else {
		ok, err = c.sync.WriteAndPoll(c.fd, buf, c.syncBuf, c.onRecvFn)
	}
	returned = true
	return ok, err
}

// endPoll is the deferred half of pollSync and pollSyncMulti: it releases
// writerMu and, when the poll did not return, closes the conn.
func (c *redisConn) endPoll(returned *bool) {
	c.unlockWriterLoop()
	if !*returned {
		_ = c.closeWithErr(errSyncAborted)
	}
}

// pollSyncMulti is pollSync for the multi-response poll (execManyCore).
func (c *redisConn) pollSyncMulti(data []byte) (bool, error) {
	returned := false
	defer c.endPoll(&returned)
	ok, err := c.syncMulti.WriteAndPollMulti(c.fd, data, c.syncBuf, c.onRecvFn, c.pollIsDoneFn, c.pollBeforeRearmFn)
	returned = true
	return ok, err
}

// execMany writes a pre-serialized multi-command buffer and enqueues n
// sentinel requests. Returns the slice of requests; each fires when its
// reply arrives.
func (c *redisConn) execMany(ctx context.Context, data []byte, n int) ([]*redisRequest, error) {
	return c.execManyInto(ctx, data, make([]*redisRequest, n))
}

// execManyInto is the pooled-slice variant of execMany: the caller supplies
// a []*redisRequest slice (typically reused across calls) sized to n, and
// execManyInto fills it with freshly-acquired requests. Callers MUST pass
// a slice with len == n; any existing contents are overwritten.
func (c *redisConn) execManyInto(ctx context.Context, data []byte, reqs []*redisRequest) ([]*redisRequest, error) {
	if c.closed.Load() {
		return reqs, ErrClosed
	}
	n := len(reqs)
	for i := 0; i < n; i++ {
		reqs[i] = getRequest(ctx)
	}
	return c.execManyCore(ctx, data, reqs)
}

// execManyIntoPrealloc is the pre-allocated variant of execManyInto: the
// caller has already populated reqs via getRequest and may have set
// per-request fields (e.g. expect kind). This avoids double-allocation
// when the caller needs to tag requests before dispatch.
func (c *redisConn) execManyIntoPrealloc(ctx context.Context, data []byte, reqs []*redisRequest) ([]*redisRequest, error) {
	if c.closed.Load() {
		return reqs, ErrClosed
	}
	return c.execManyCore(ctx, data, reqs)
}

// execManyCore is the shared implementation for execManyInto and
// execManyIntoPrealloc. reqs must be pre-populated with valid requests.
func (c *redisConn) execManyCore(ctx context.Context, data []byte, reqs []*redisRequest) ([]*redisRequest, error) {
	n := len(reqs)
	last := reqs[n-1].doneCh

	// Direct-mode pipeline: one write, loop reads until last req fires.
	if c.useDirect {
		return c.execManyDirect(ctx, data, reqs)
	}

	// Sync multi fast path: write all commands and poll for all N responses
	// on the calling goroutine. Uses direct-index dispatch (syncPipeReqs) to
	// skip the bridge queue, eliminating 2N mutex operations. The beforeRearm
	// callback transitions to bridge dispatch under recvMu, so the event loop
	// sees a consistent state when EPOLLIN is re-armed.
	if c.syncMulti != nil {
		c.writerMu.Lock()
		if c.syncBuf == nil {
			c.syncBuf = make([]byte, 64<<10)
		}
		// Install sync pipeline dispatch. Reset the copy slab so this
		// batch's string copies are contiguous in one allocation.
		c.state.copySlab = c.state.copySlab[:0]
		c.state.syncPipeReqs = reqs
		c.state.syncPipeIdx = 0
		c.state.multiPollLastReq = reqs[n-1]
		// pollIsDoneFn / pollBeforeRearmFn are bound once at dial time and
		// read per-call state (multiPollLastReq, syncPipeReqs, syncPipeIdx)
		// from c.state. Passing them here avoids the two closure allocations
		// that capturing lastReq/n/reqs/dispatched inline used to incur on
		// every Pipeline.Exec.
		ok, err := c.pollSyncMulti(data)
		if err != nil {
			_ = c.closeWithErr(err)
			return reqs, err
		}
		if ok {
			// All responses parsed synchronously. Sync pipeline dispatch
			// uses atomic Store (no channel send) for all requests, so
			// there is nothing to drain.
			return reqs, nil
		}
		// Partial or EAGAIN: fall through to spin-wait for the rest.
		// Bridge was populated in beforeRearm, event loop will deliver.
	} else {
		// Async path: enqueue all into bridge, write, spin-wait. Reset the
		// copy slab first, as the sync and direct branches do, so this
		// batch's typed replies reuse the previous Exec's backing array
		// instead of appending to it (celeris#1266). Nothing that outlives an
		// Exec aliases the slab (see redisState.copySlab).
		c.writerMu.Lock()
		c.state.copySlab = c.state.copySlab[:0]
		for i := 0; i < n; i++ {
			c.state.bridge.Enqueue(reqs[i])
		}
		err := c.sendRaw(data)
		c.writerMu.Unlock()
		if err != nil {
			_ = c.closeWithErr(err)
			return reqs, err
		}
	}

	// Spin-wait before parking — pipeline responses often arrive within the
	// spin window because the entire batch was written atomically and Redis
	// processes commands sequentially.
	for i := 0; i < spinIterations/2; i++ {
		select {
		case <-last:
			return reqs, nil
		default:
		}
	}
	for i := 0; i < spinIterations/2; i++ {
		runtime.Gosched()
		select {
		case <-last:
			return reqs, nil
		default:
		}
	}
	// Park.
	select {
	case <-last:
	case <-ctx.Done():
		cerr := ctx.Err()
		for _, r := range reqs {
			if r.finished.Load() {
				continue
			}
			r.resultErr = cerr
			r.finish()
		}
		_ = c.closeWithErr(cerr)
		return reqs, cerr
	}
	return reqs, nil
}

// closeWithErr records err as the close cause and closes the conn. Safe to
// call multiple times.
func (c *redisConn) closeWithErr(err error) error {
	c.closeErr.Store(&errBox{err: err})
	cerr := c.Close()
	// A drain on another goroutine (onClose, the parse-error drain in onRecv)
	// may still be notifying requests it took before this Close drained: wait
	// for it, so that a caller that releases its request when this returns is
	// not written to afterwards (celeris#887).
	c.state.bridge.WaitDrained()
	return cerr
}

// wait blocks until doneCh fires or ctx is canceled. Before parking on the
// channel, it performs a brief spin: the first half are tight non-blocking
// checks (sub-nanosecond each), the second half yield via Gosched to let the
// epoll worker goroutine deliver the response. Redis replies to simple
// commands typically arrive within microseconds on loopback, so the spin
// window catches most responses without the ~2-5 us futex park/wake overhead.
func (c *redisConn) wait(ctx context.Context, req *redisRequest) error {
	// Phase 1: tight spin (no yield). Catches responses that arrived while
	// we were encoding/writing.
	for i := 0; i < spinIterations/2; i++ {
		select {
		case <-req.doneCh:
			return req.resultErr
		default:
		}
	}
	// Phase 2: yield-assisted spin. Lets the worker goroutine run.
	for i := 0; i < spinIterations/2; i++ {
		runtime.Gosched()
		select {
		case <-req.doneCh:
			return req.resultErr
		default:
		}
	}
	select {
	case <-req.doneCh:
		return req.resultErr
	case <-ctx.Done():
		// The pending request is still on the bridge. The next server
		// response will dispatch to this orphaned request instead of the
		// caller's next command, silently returning wrong data. The conn
		// is poisoned — close it so the pool discards it.
		_ = c.closeWithErr(ctx.Err())
		return ctx.Err()
	}
}

// releaseResult releases the request's pooled result back to the Reader,
// then returns the redisRequest itself to reqPool. Callers MUST NOT retain
// req after this call.
func (c *redisConn) releaseResult(req *redisRequest) {
	if req == nil {
		return
	}
	if req.owned {
		c.state.reader.Release(req.result)
	}
	putRequest(req)
}

// testHookHandshakeRelease, when non-nil, runs for every request handshake gives
// back to the pool. It is nil in production (handshake runs once per conn, so
// the check is off every hot path); a test sets it to see that a handshake that
// failed for any reason but a server error reply gives nothing back (the reader
// may still be filling the request in), and resets it to nil when it is done.
var testHookHandshakeRelease atomic.Pointer[func(req *redisRequest)]

// releaseHandshakeReq is releaseResult for handshake's requests.
func (c *redisConn) releaseHandshakeReq(req *redisRequest) {
	if h := testHookHandshakeRelease.Load(); h != nil {
		(*h)(req)
	}
	c.releaseResult(req)
}

// testHookDefaultHandshakeTimeout, when non-nil, replaces defaultDialTimeout as
// the handshake bound of a conn whose Config.DialTimeout is unset. It is nil in
// production; a test sets it to see that the default is applied without waiting
// 5 s, and resets it to nil when it is done.
var testHookDefaultHandshakeTimeout atomic.Pointer[time.Duration]

// handshake runs HELLO (with optional fallback to AUTH+SELECT) to negotiate
// protocol version and authentication. The whole exchange is bounded by
// Config.DialTimeout (default 5 s), on top of whatever deadline ctx carries: the
// dialer's timeout covers only the TCP connect (connect and handshake are two
// budgets, each DialTimeout), and a node that accepts and
// never answers HELLO would otherwise hold the dial until ctx ends, which is
// never under context.Background (celeris#1205). The three dial paths
// (dialRedisConn on unix and on the net.Conn loop, dialDirectRedisConn) all end
// here, so the pool's command and pub/sub dials are bounded alike.
func (c *redisConn) handshake(ctx context.Context) error {
	timeout := c.cfg.DialTimeout
	if timeout <= 0 {
		timeout = defaultDialTimeout
		if h := testHookDefaultHandshakeTimeout.Load(); h != nil {
			timeout = *h
		}
	}
	// Is the caller's own deadline the earlier one? Then it ends the handshake
	// and is reported as the caller's.
	callerFirst := false
	if dl, ok := ctx.Deadline(); ok && !dl.After(time.Now().Add(timeout)) {
		callerFirst = true
	}
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Direct mode: a past deadline ends the read when hctx ends. The hook is a child
	// of hctx, so it runs only after hctx.Err() is set, which execDirectBuf checks
	// after its own SetDeadline: the past deadline is never lost.
	var stop func() bool
	if c.useDirect && c.tcp != nil {
		tcp := c.tcp
		stop = context.AfterFunc(hctx, func() { c.interruptDirect(tcp) })
	}
	err := c.runHandshake(hctx)
	if h := testHookDirect.Load(); h != nil && h.afterHandshake != nil {
		h.afterHandshake(c)
	}
	if stop != nil && !stop() {
		if ctx.Err() != nil {
			return ctx.Err() // the caller's ctx ended during the handshake
		}
		if err == nil {
			err = hctx.Err() // DialTimeout hit as the reply came: the deadline is past
		}
	}
	if err != nil && !callerFirst && ctx.Err() == nil {
		// The direct path reports the socket's deadline (it can fire a hair
		// before hctx's timer), the others the context's.
		var rerr *RedisError
		if (hctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded)) && !errors.As(err, &rerr) {
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("celeris-redis: handshake timed out after %v: %w", timeout, err)
			}
			return fmt.Errorf("celeris-redis: handshake timed out after %v: %w: %w", timeout, context.DeadlineExceeded, err)
		}
	}
	return err
}

// runHandshake is handshake without the bound.
func (c *redisConn) runHandshake(ctx context.Context) error {
	if c.cfg.ForceRESP2 {
		return c.legacyAuth(ctx)
	}
	targetProto := c.cfg.Proto
	if targetProto != 2 && targetProto != 3 {
		targetProto = 3
	}
	// HELLO <proto> [AUTH user pass]
	var helloArgs []string
	helloArgs = append(helloArgs, "HELLO")
	helloArgs = append(helloArgs, fmt.Sprintf("%d", targetProto))
	if c.cfg.Password != "" {
		user := c.cfg.Username
		if user == "" {
			user = "default"
		}
		helloArgs = append(helloArgs, "AUTH", user, c.cfg.Password)
	}
	req, err := c.exec(ctx, helloArgs...)
	if err == nil {
		defer c.releaseHandshakeReq(req)
		c.state.proto.Store(int32(targetProto))
		// After HELLO OK, select db.
		if c.cfg.DB != 0 {
			if err := c.selectDB(ctx, c.cfg.DB); err != nil {
				return err
			}
		}
		return nil
	}
	// If HELLO was rejected, fall back to legacy auth + select.
	var rerr *RedisError
	if errors.As(err, &rerr) {
		// The server's error reply was dispatched: dispatch is done with req.
		// Any other error (the caller's context ended, the conn closed) leaves
		// the request to the garbage collector, as every other caller of exec
		// does: the reader goroutine may still be filling it in, and a request
		// given back to the pool now could be reused by another conn and
		// woken by that late finish with a reply that is not its own. Nothing
		// leaks: req.owned is never set in production code, so releaseResult
		// only skips a sync.Pool reuse here.
		c.releaseHandshakeReq(req)
		c.state.proto.Store(2)
		return c.legacyAuth(ctx)
	}
	return err
}

// legacyAuth runs AUTH and SELECT explicitly.
func (c *redisConn) legacyAuth(ctx context.Context) error {
	c.state.proto.Store(2)
	if c.cfg.Password != "" {
		var args []string
		if c.cfg.Username != "" {
			args = []string{"AUTH", c.cfg.Username, c.cfg.Password}
		} else {
			args = []string{"AUTH", c.cfg.Password}
		}
		req, err := c.exec(ctx, args...)
		if err != nil {
			return err
		}
		c.releaseResult(req)
	}
	if c.cfg.DB != 0 {
		return c.selectDB(ctx, c.cfg.DB)
	}
	return nil
}

func (c *redisConn) selectDB(ctx context.Context, db int) error {
	req, err := c.exec(ctx, "SELECT", fmt.Sprintf("%d", db))
	if err != nil {
		return err
	}
	c.releaseResult(req)
	return nil
}

// touch records a use.
func (c *redisConn) touch() {
	c.lastUsedAt.Store(time.Now().UnixNano())
}

// resetSession clears per-conn dirty state before the conn is returned to
// the pool. When the [redisConn.dirty] flag is set — i.e. a MULTI was
// issued on this conn via [Client.Do] without a matching EXEC/DISCARD —
// a best-effort DISCARD is sent so the next acquirer sees a clean state.
// The DISCARD reply (server error outside of MULTI, or simple "+OK") is
// consumed and dropped. A short timeout bounds the wait.
func (c *redisConn) resetSession() {
	if c.closed.Load() {
		return
	}
	if c.state.currentMode() != modeCmd {
		return
	}
	if !c.dirty.Load() {
		return
	}
	c.dirty.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	req, err := c.exec(ctx, "DISCARD")
	if err != nil {
		return
	}
	c.releaseResult(req)
}

// ---------- async.Conn ----------

// Ping satisfies async.Conn.
func (c *redisConn) Ping(ctx context.Context) error {
	if c.closed.Load() {
		return ErrClosed
	}
	req, err := c.exec(ctx, "PING")
	if err != nil {
		return err
	}
	defer c.releaseResult(req)
	return nil
}

// unregister removes the conn's number from its worker's interest set, once.
// The number is still the conn's own until Close closes the file, so a
// caller may run unregister before it knows no writer is left: a write that
// is in flight then fails or is dropped by the loop instead of going on
// blocked, and it cannot reach another socket (celeris#929). Close runs it
// too, as the first step of its teardown.
func (c *redisConn) unregister() {
	c.unregOnce.Do(func() {
		if c.loop != nil && !c.useDirect {
			_ = c.loop.UnregisterConn(c.fd)
		}
	})
}

// Close satisfies async.Conn.
func (c *redisConn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		if c.useDirect {
			if c.tcp != nil {
				_ = c.tcp.Close()
				c.tcp = nil
			}
			drainErr := ErrClosed
			if box := c.closeErr.Load(); box != nil && box.err != nil {
				drainErr = box.err
			}
			c.state.drainWithError(drainErr)
			c.notifyPubSubClose(drainErr)
			return
		}
		c.unregister()
		// Close via the pinned *os.File so the underlying fd is closed
		// exactly once. Falling back to syscall.Close would race with the
		// File's finalizer (double-close on an fd that may have been reused
		// by the runtime).
		if c.file != nil {
			_ = c.file.Close()
			c.file = nil
		} else if c.fd > 0 {
			closeRawFD(c.fd)
		}
		// Surface the most-specific cause to pending requests if one has
		// been recorded (e.g. write error from exec/execMany); otherwise
		// fall back to the generic ErrClosed.
		drainErr := ErrClosed
		if box := c.closeErr.Load(); box != nil && box.err != nil {
			drainErr = box.err
		}
		c.state.drainWithError(drainErr)
		// Notify any registered PubSub so it can reconnect.
		c.notifyPubSubClose(drainErr)
	})
	return nil
}

// Worker satisfies async.Conn.
func (c *redisConn) Worker() int { return c.workerID }

// IsExpired satisfies async.Conn.
func (c *redisConn) IsExpired(now time.Time) bool {
	if c.maxLifetime <= 0 {
		return false
	}
	return now.Sub(c.createdAt) >= c.maxLifetime
}

// IsIdleTooLong satisfies async.Conn.
func (c *redisConn) IsIdleTooLong(now time.Time) bool {
	if c.maxIdleTime <= 0 {
		return false
	}
	last := time.Unix(0, c.lastUsedAt.Load())
	return now.Sub(last) >= c.maxIdleTime
}

// Compile-time check.
var _ async.Conn = (*redisConn)(nil)
