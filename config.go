package celeris

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
	"github.com/goceleris/celeris/observe"
)

// Protocol represents the HTTP protocol version.
type Protocol engine.Protocol

const (
	// Auto enables automatic protocol detection between HTTP/1.1 and H2C (default).
	Auto Protocol = Protocol(engine.Auto)
	// HTTP1 selects HTTP/1.1 only.
	HTTP1 Protocol = Protocol(engine.HTTP1)
	// H2C selects HTTP/2 cleartext (h2c) only.
	H2C Protocol = Protocol(engine.H2C)
)

// String returns the protocol name.
func (p Protocol) String() string { return engine.Protocol(p).String() }

// EngineType identifies which I/O engine implementation is in use.
type EngineType engine.EngineType

const (
	// Adaptive runs on Epoll or IOUring and can switch between them (default on
	// Linux). Where io_uring can run, a server that starts on epoll switches to
	// it when connections build up on each event loop: 12 per loop for a small
	// request and response, 1.9 for a request that reads at least 2 KiB per
	// request (a body) and 2 for a connection per request (from 1000 requests
	// a second), 24 below that. Only the connections a switch can move are
	// counted: WebSocket and SSE streams and HTTP/2 (h2c) connections stay on
	// epoll, so they do not count, and a server that holds only such
	// connections never switches up. It
	// goes back to epoll only when the server has been idle for the last 60
	// seconds: at most one request and 16 KiB a second on average over that time
	// (a health check every few seconds counts as idle), with fewer than 12
	// connections open on each event loop. Traffic of any kind, including
	// WebSocket and HTTP/2 pings, counts as activity: a server whose open
	// connections send nothing goes back to epoll after 60 seconds, and one
	// whose clients keep pinging (more than one ping a second in all) stays on io_uring. A short gap or load that is
	// still running does not send it back. Traffic that averages 8 KiB or more
	// per request does not cause the switch to
	// io_uring. A server that starts on io_uring, or whose Protocol is H2C,
	// does not switch for load. When io_uring fails at a high rate, Adaptive
	// goes back to epoll.
	// With [Config.MaxConns] set, a switch driven by load waits while the limit
	// is reached (including when idle connections have reached it and no client
	// is waiting) and happens once a slot is free: the engine it leaves cannot
	// take the clients waiting in its accept queue past the limit, and would
	// reset them. A switch driven by a fault (the fall back from io_uring to
	// epoll when io_uring is erroring) does not wait and can reset clients queued
	// for a slot, and a switch that begins below the limit can still reset them
	// if the limit is reached while the engine it leaves lingers in its pause.
	Adaptive EngineType = EngineType(engine.Adaptive)
	// Epoll uses Linux edge-triggered epoll for I/O (Linux only).
	Epoll EngineType = EngineType(engine.Epoll)
	// IOUring uses Linux io_uring for asynchronous I/O (Linux 5.19+ required;
	// on an older kernel the engine fails to start, celeris#682).
	IOUring EngineType = EngineType(engine.IOUring)
	// Std uses Go's net/http standard library server (all platforms).
	Std EngineType = EngineType(engine.Std)
)

// String returns the engine type name.
func (t EngineType) String() string { return engine.EngineType(t).String() }

// WorkloadHint tells the Adaptive engine how many connections to expect. It
// only chooses the engine Adaptive starts on. The zero value and
// WorkloadLowConcurrency start on epoll. WorkloadHighConcurrency starts on
// io_uring when the kernel and RLIMIT_MEMLOCK allow it and Protocol is not
// H2C. The environment variable CELERIS_ADAPTIVE_START, set to epoll or
// iouring, overrides the hint. [Adaptive] says when a running server switches.
type WorkloadHint resource.WorkloadHint

const (
	// WorkloadUnspecified (the default) starts on epoll.
	WorkloadUnspecified WorkloadHint = WorkloadHint(resource.WorkloadUnspecified)
	// WorkloadLowConcurrency starts on epoll, like the default.
	WorkloadLowConcurrency WorkloadHint = WorkloadHint(resource.WorkloadLowConcurrency)
	// WorkloadHighConcurrency starts on io_uring when the kernel and
	// RLIMIT_MEMLOCK allow it and Protocol is not H2C.
	WorkloadHighConcurrency WorkloadHint = WorkloadHint(resource.WorkloadHighConcurrency)
)

// DeriveMemoryLimit returns a generous soft heap ceiling for a server with
// `workers` I/O workers — max(256 MiB, workers*32 MiB) — for use as
// [Config.MemoryLimitBytes]. Sized HIGH on purpose: the goal is to clip the
// connection-ramp balloon, not to run the heap tight. Never applied
// implicitly; pass it explicitly.
func DeriveMemoryLimit(workers int) int64 {
	return resource.DeriveMemoryLimit(workers)
}

// Config holds the public server configuration.
//
// # Response memory
//
// A response is held whole in memory until it is sent, except for a stream
// after [Context.Detach] (see [Context.StreamWriter]), and a single handler
// can stage a large one: a [Context.Blob] of any size, a [Context.File] of up
// to 100 MB. The limits below apply on the native engines (epoll, io_uring,
// adaptive) to what a slow client can leave unsent across requests and
// writes, not to one response. An HTTP/2 connection queues up to 64 MiB of
// unsent response data, past which a write is refused. An HTTP/1.1 request is
// not served while more than 4 MiB of responses on its connection are unsent,
// and the connection is closed once they have gone out; the 4 MiB is checked
// when the next request arrives, not per write, so it does not cut a response
// short. A detached connection (WebSocket, SSE) may queue 64 MiB, and over
// HTTP/1.1 a StreamWriter that is not detached is cut at 64 MiB.
//
// A [Context.File] response is limited to 100 MB. It is sent with sendfile(2),
// and not read into memory, only on epoll (not io_uring, std or HTTP/2), for
// an HTTP/1.1 response of at least 16 KiB, on a server with no async handlers
// (neither [Config.AsyncHandlers] nor a route marked [Route.Async]), and when
// no middleware buffers or captures the response ([Context.BufferResponse],
// [Context.CaptureResponse]). Any other File response is read whole into
// memory, as is one that a response pipelined behind it makes the engine copy
// into the write buffer, with no cap of its own. The std engine leaves
// response buffering to net/http.
type Config struct {
	// Addr is the TCP address to listen on (e.g. ":8080"). A port of 0 asks
	// for an ephemeral port, as in [net.Listen]: the engine picks it once and
	// every worker serves on that one port, which [Server.Addr] reports. The
	// epoll and io_uring engines keep the port bound, to a socket that never
	// listens, while accepting is paused and until they stop, so it stays the
	// same across a pause and resume of accepting. Adaptive (the default on
	// Linux) holds the port of any address, not only port 0, from when it is
	// built until its Listen returns or the server begins to shut down, a
	// pause of accepting included. That includes a moment in which an
	// engine switch leaves no sub-engine listening, which can only happen
	// where the switch gives up waiting for the incoming engine's listener
	// (with [Config.DisableDeferAccept] the outgoing engine's listen sockets
	// close at once). It takes no hold for a listener handed to
	// [Server.StartWithListener]. While sockets that an earlier listener left
	// on the port have no SO_REUSEPORT (a net/http server's TIME_WAIT ends,
	// say), the hold it can take is the weaker one: it keeps out the sockets
	// that do not set SO_REUSEADDR, not those that do (net.Listen's do).
	//
	// On the epoll, io_uring and adaptive engines a server refuses to start on
	// an address another socket already listens on, as the std engine
	// (net.Listen) does: Start returns an error that names the address and
	// matches [ErrAddrInUse]. An address that only overlaps (0.0.0.0:8080
	// beside a listener on 127.0.0.1:8080, or a dual-stack [::]:8080) counts,
	// as it does for net.Listen. The connections a stopped server left in
	// TIME_WAIT do not: a server restarted at once on its port starts. Set
	// [Config.ReusePort] to share the address on purpose.
	Addr string
	// Protocol is the HTTP protocol version (default Auto — auto-detect H1/H2).
	Protocol Protocol
	// Engine is the I/O engine (default Adaptive on Linux, Std elsewhere).
	Engine EngineType

	// Workers is the number of I/O worker goroutines (the loops of the native
	// engines). Default: GOMAXPROCS, one loop per CPU: with Workers unset the
	// native engines (epoll, io_uring, adaptive) start GOMAXPROCS loops, fewer
	// on a big.LITTLE host (see below) and under an io_uring RLIMIT_MEMLOCK
	// cap. A Workers you set is honoured as asked (on a big.LITTLE host a
	// Workers above the non-little CPUs wraps loops over them). The minimum of
	// a Workers you set is 2: a 1 is refused when the server starts (Start
	// returns a config validation error, "workers must be >= 2 if set, got 1",
	// on every engine), while Workers unset starts 2 loops on a host with one
	// CPU. What follows the loop count follows the loops started:
	// Metrics.Workers and a driver pool
	// sized from the engine's NumWorkers (a PostgreSQL pool opened with
	// WithEngine, whose default is 4*NumWorkers). A pool sized from
	// GOMAXPROCS or the standalone driver loop (Redis commands, Memcached with
	// the native engines) is unchanged.
	//
	// On Linux the native engines (epoll, io_uring) pin each loop to one CPU
	// the process is allowed to use. On a host whose allowed CPUs differ in
	// capacity (arm64 big.LITTLE) the default is at most one loop per CPU that
	// is not little, min(GOMAXPROCS, non-little CPUs): 8 loops on a 12-CPU host
	// with 4 little CPUs, which is fewer than GOMAXPROCS. Every one is pinned:
	// a loop left unpinned drifted onto the little CPUs and a loop pinned to
	// one stalled its connections. A Workers set above the non-little CPU
	// count is honoured and never left unpinned: the extra loops wrap
	// round-robin over the non-little CPUs, each pinned, so the CPUs that get a
	// second loop (4 of 8 for Workers 12) take about twice the connections of
	// the others, which get one. With Workers not set, new connections are
	// also shared among those loops in proportion to the capacity of each
	// loop's CPU, where the kernel alone would spread them evenly: a classic
	// BPF program on the address's SO_REUSEPORT group (SO_ATTACH_REUSEPORT_CBPF,
	// no privilege needed, Linux 4.6 or later) picks loop i with probability
	// w_i / sum(w), w_i being the capacity of loop i's CPU divided by the loops
	// on that CPU. It is not attached on a host whose CPUs are alike or that
	// exports no capacity, with a Workers you set, or with [Config.ReusePort]
	// (the group may then hold another process's listeners); when it cannot
	// be attached the even spread stays and the engine logs one line saying
	// why. On io_uring a count is still capped by
	// RLIMIT_MEMLOCK. The loops started are Metrics.Workers of
	// [Server.EngineInfo] (on the adaptive engine, the sum over its two
	// engines), and the engine logs one line saying how many it started and
	// why. [Config.MaxConns] is server-wide and does not follow the count.
	// On hosts with fast and slow cores the default can serve fewer requests
	// than one loop per core.
	// https://goceleris.dev/docs/cpu-pinning#hosts-with-big-and-little-cores
	// has the figures.
	//
	// With Workers unset on that kind of host, and a default count of at least one
	// loop for each non-little CPU (a lower GOMAXPROCS, such as the default under
	// a Kubernetes CPU limit, is planned as above: 7 default loops are 0, 1, 6, 7,
	// 8, 9 and 10, more than the 6 loops of 8), the loops also stay off the
	// non-little CPUs that service the busy interrupt vectors of the NIC port that
	// received the traffic (celeris#1036 item 1): the port that took at least 60%
	// of the packets received since boot, and at least a million, by the physical
	// ports behind the listen address, as read from /sys/class/net and
	// /proc/interrupts when the engine starts (vectors with at least 1000
	// interrupts since boot count as busy). At most a quarter of the non-little
	// CPUs go (2 of 8, so 6 loops), the count is never raised, a CPU that also
	// services a busy vector of another port keeps its loop, and at least one busy
	// vector of a port with at least 10% of the packets pooled over the listener's
	// ports (a choice, not measured) must stay on a CPU that keeps its loop: with
	// one port, or with a data NIC beside a management NIC that carries less, the
	// plan is the one without the rule. Nothing changes either when a file cannot
	// be read, when a port has a million packets and no busy vector, when the load
	// is spread over more CPUs than that quarter, or when a busy vector of another
	// port sits on a CPU that runs no loop. A Workers you set is planned as above,
	// whatever the NIC does. The engine's Info line names the CPUs, the port and
	// its share.
	//
	// Validated on one cluster host (msr1, arm64 big.LITTLE; probatorium runs
	// 39355553598 and 39367858847): the rule planned the loops 0, 1, 7, 9, 10 and
	// 11 by itself and matched the hand-pinned set within 1% requests per second
	// on io256, ad128, ep512 and post4k; against v1.5.11 io256 gained 35%, ad128
	// 5%, io512 45%, with the io512 maximum at 34 ms (v1.5.11: 14.1 s) and post4k
	// p99.99 at 3.4 ms (v1.5.11: 48 ms; throughput within 1% of the hand-pinned
	// set). The cost: ep512 throughput is about 0.845 times that of v1.5.11 (15%
	// lower; the 8 loops alone: 0.948 times). The pre-registered test came out
	// FAIL by its letter on the io256 p99.99 (5.59 times the hand-pinned set at
	// the medians; overlapping ranges, 3.2 to 32.8 ms against 3.6 to 28.3 ms). A
	// re-run of that cell on one commit (probatorium run 39396052154, 8
	// repetitions per arm) had the rule plan the same six loops by itself, with
	// 0.995 times the requests per second and a p99.99 median of 16.8 ms against
	// 6.0 ms for the same loops forced by a knob (2.83 times; 6 of 8 against 3 of
	// 8 repetitions over 10 ms); the one-sided exact Mann-Whitney test does not
	// reject (p=0.080) and the registered outcome is NOISE-ONLY, but at 8
	// repetitions its power is low and a modest p99.99 tail cost at io256 in the
	// 10 to 30 ms range is not excluded. The rule is fitted to that one host after
	// its data was seen; its counts are since boot (a fresh boot steps aside, a
	// wrapped 32-bit interrupt counter can hide a vector), a LAG rehash that moves
	// the traffic leaves the plan until the next start, a wildcard listener pools
	// every physical port that is up, ports that share all their vectors (mlx4)
	// never let the rule act, io_uring's RLIMIT_MEMLOCK cap keeps the first loops
	// of the plan in CPU order and can drop the CPU the rule meant to keep (a
	// memlock of 4 gives 0, 1, 7 and 9), and the adaptive engine's io_uring
	// standby is planned when it first switches, from the counts of that moment,
	// so it can pick another loop set than the primary.
	//
	// On such a host, once its loops have started, the engine also finds the CPUs
	// that service the interrupt vectors of the listener's NIC (the vectors that
	// carry traffic: at least 1000 interrupts and 5% of the NICs' since boot) and
	// logs one Warn when a serviced CPU of the allowed set runs no loop and is
	// either a little CPU or a big one while no vector found has a loop beside
	// it (the premise of the rule above: CPUs 6 and 8 of that host run no loop
	// and are fine while CPU 1 keeps one beside IRQ 167). It only reports: it
	// adds no loop, moves no loop and moves no interrupt, and it does not name
	// the CPUs the rule above left free on purpose. At that host's standing
	// state nothing is logged, with Workers 4 nothing is logged, and with the
	// vector of the other port on little CPU 4, the boot placement (the rule
	// steps aside), the Warn names CPU 4. On one bonded Realtek r8127 arm64
	// big.LITTLE host, with a TX-completion interrupt serviced by a CPU without a
	// celeris loop, whole-port TX silences of about 200 ms were seen, and they
	// were not seen after the interrupt was moved onto a CPU with a loop (one
	// host, one observation); an automatic extra loop on the little CPU was
	// tried and rejected because it raised tail latency on other workloads.
	// Moving the interrupt is the host operator's call (see
	// https://goceleris.dev/docs/cpu-pinning#hosts-with-big-and-little-cores). Hosts whose CPUs are alike
	// read no NIC file.
	Workers int

	// WorkloadHint tells the Adaptive engine how many connections to expect. It
	// only chooses the engine Adaptive starts on: see [WorkloadHint].
	WorkloadHint WorkloadHint

	// ReadTimeout is the max duration for reading the entire request.
	// Zero uses the default (60s). Set to -1 for no timeout. A value below -1
	// is refused when the server starts.
	//
	// On the native engines (epoll, io_uring, adaptive) it is measured from the
	// connection's last read (on io_uring also from the start and the completion
	// of its sends). On epoll a response the kernel did not take whole is
	// bounded by WriteTimeout's minimum rate alone, from the first sweep that
	// finds it parked until it ends (see WriteTimeout): ReadTimeout and
	// IdleTimeout run again from its end, and, where the socket reports no
	// acknowledged bytes, from the last flush that took bytes. A request
	// pipelined behind such a response is bounded by ReadHeaderTimeout for its
	// headers and by ReadTimeout only once the response has been sent; the
	// overrun check of an HTTP/1.1 async handler is suspended the same way.
	//
	// HTTP/2 on the native engines: each request is bounded by ReadTimeout from
	// its HEADERS, absolute, as net/http's is. A request that is not whole by
	// then (its body, or its trailers, still to come) is answered 408 and its
	// stream is reset with RST_STREAM(NO_ERROR); the connection and its other
	// streams go on. A DATA frame, or a PING, does not move the deadline, so an
	// HTTP/2 upload has to fit in ReadTimeout (as on std; there is no per-route
	// override), where an HTTP/1.1 body is bounded by the time since the last
	// read. A request without a body has no deadline.
	//
	// The connection's own clock (the last read) does not close an HTTP/2
	// connection that has a stream open whose request is whole (a response
	// waiting for the client's flow-control window is bounded by WriteTimeout,
	// see there, and no longer takes the exemption away): a stream the server is
	// writing to (an SSE stream) outlives a client that sends no frame. A stream
	// whose handler never answers is exempt for as long as it holds the stream,
	// where an HTTP/1.1 async handler that overruns ReadTimeout is closed. When
	// the last such stream ends the connection is kept for the timeout from the
	// sweep that last saw it. With no stream open, a silent connection is closed
	// at ReadTimeout or IdleTimeout from the client's last frame, and a client
	// that sends only PINGs, SETTINGS or connection WINDOW_UPDATEs is closed at
	// IdleTimeout (alone, as net/http's idle timer) from the last stream
	// activity, which those frames do not move. A response the client does not
	// take, from a client that keeps sending frames, is not bounded by ReadTimeout.
	//
	// The native engines look at ReadTimeout, IdleTimeout and WriteTimeout in a
	// sweep of their connections, so ReadTimeout and IdleTimeout are enforced up to
	// a sweep period after their time. On epoll a kernel timer each worker arms
	// whatever ReadHeaderTimeout and the timeouts are ticks every 25 ms, and the
	// sweep is made at the first tick at or after a deadline (a worker whose
	// connections have nothing due does not walk them at every tick), so within
	// about 30 ms (a 1 s IdleTimeout closed an idle connection at
	// 1.00 to 1.03 s on docker arm64 with 2 CPUs, with ReadHeaderTimeout off as well
	// as set). On io_uring a sweep also works out when the next deadline of a
	// connection falls due, and the worker sweeps then, as well as at the sweeps it
	// made before (about 0.8 s apart on an idle worker, about 1 s with
	// ReadHeaderTimeout off, up to about 2 s on a paused or standby worker, which
	// has no listener). So the ReadTimeout or IdleTimeout of an HTTP/1 connection
	// is met when it falls due, not at the next sweep of that period: the tests
	// bound the close within 200 ms of the due time on a loaded runner (50 ms
	// before it at the earliest), for an idle keep-alive connection, one whose body
	// stalls, and one held by a paused worker. A deadline the sweep cannot see is
	// met by the sweeps made before, within their old period of its due time: a
	// connection inside an async handler, an HTTP/2 deadline set from a pool
	// goroutine, and a WebSocket idle deadline moved by the middleware. An HTTP/2
	// stream whose request never
	// arrives is reset when ReadTimeout falls due, within the same bound; the
	// connection is closed later, and that close is not covered by this bound.
	// WriteTimeout is judged in windows that end at a sweep too: see
	// WriteTimeout. The HTTP/1 header deadline, and the budget of a connection
	// whose protocol is not decided yet, have a timer of their own on io_uring and
	// are not late; the HTTP/2 header-block bound of ReadHeaderTimeout is checked
	// by the sweep and is late by up to a sweep period.
	ReadTimeout time.Duration
	// ReadHeaderTimeout caps the read of just the request line + headers
	// (separately from the request body, which ReadTimeout covers). This
	// is the canonical slow-loris defence: clients that drip headers one
	// byte at a time get killed in seconds instead of holding a worker
	// + listener-backlog slot for the full ReadTimeout window. Zero uses
	// the default (10s); -1 disables. A value below -1 is refused when the
	// server starts.
	//
	// The std engine wires this to http.Server.ReadHeaderTimeout; the
	// iouring/epoll engines enforce the same budget inside their H1
	// header read loop. On both it also counts for a connection whose
	// protocol is not detected yet (Protocol Auto, or H2C with
	// EnableH2Upgrade): a client that sends nothing, a few bytes of a request
	// line, or a dribble of the HTTP/2 preface is closed at the deadline, and
	// detecting the protocol does not start the budget again, so the first
	// request is bounded as a whole. The budget counts from the engine's
	// accept, which with TCP_DEFER_ACCEPT (see DisableDeferAccept) is the
	// connection's first byte or about a second after its SYN, whichever
	// comes first; std counts from the handshake.
	//
	// So the bound on a connection that sends nothing is its connect, plus
	// about one second of deferral on epoll, io_uring and adaptive (measured
	// 1.00 to 1.07 s), plus ReadHeaderTimeout, plus
	// the lateness of the engine's check: about 30 ms on epoll (a 25 ms timer)
	// and on io_uring (a timer of the connection's own), measured on docker
	// arm64 with 2 CPUs. With DisableDeferAccept the deferral is gone: a silent
	// connection is closed at ReadHeaderTimeout from its connect, and a
	// ReadHeaderTimeout of one second closed it at 1.00 to 1.03 s. The HTTP/2
	// header-block bound below is checked by the engine's sweep, not by a timer,
	// and is late by up to a sweep period (see ReadTimeout).
	//
	// On HTTP/2 (epoll, io_uring, adaptive) it also bounds a header block: one
	// that begins with a HEADERS frame without END_HEADERS and is not complete this
	// long after that frame ends the connection with GOAWAY(ENHANCE_YOUR_CALM).
	ReadHeaderTimeout time.Duration
	// WriteTimeout is, on the native engines (epoll, io_uring, adaptive), a
	// bound on how long a queued response may go without progress, not a limit
	// on the whole response (on the std engine it is net/http's deadline for
	// writing the whole response); what counts as progress, and the bound a
	// closing connection gets, differ by engine, as the paragraphs below set
	// out.
	// Zero uses the default (60s). Set to -1 for no timeout. A value below -1
	// is refused when the server starts.
	//
	// A detached stream (see [Context.Detach]; the SSE middleware detaches)
	// is not cut at ReadTimeout or WriteTimeout as a whole on any engine, so
	// an SSE stream stays open for as long as its client reads as data arrives,
	// without setting WriteTimeout to -1. The native engines (epoll, io_uring,
	// adaptive) apply ReadTimeout and IdleTimeout to a detached connection
	// not at all, and WriteTimeout as "no progress for WriteTimeout": a
	// detached connection with bytes queued for its peer, which acknowledges none of
	// them for WriteTimeout, is closed (the stream's context ends and its
	// OnDisconnect runs), whatever the middleware's idle deadline or the last
	// read of the connection. Once the handler has returned and done has been
	// called, the engine sends the queued bytes and closes the connection (see
	// [Context.Detach] for the exceptions). "Queued" means bytes the engine
	// holds because
	// the kernel's send buffer for the connection was full: a write the kernel
	// takes is not queued, so a client that reads nothing is first noticed
	// when that buffer is full, and the buffer grows on its own up to the
	// maximum of net.ipv4.tcp_wmem (4 MiB by default); [Config.SocketSendBuf]
	// fixes its size. The bound watches what the peer's TCP stack
	// acknowledges, not what the peer reads. A peer that reads as data arrives
	// is not closed. A peer whose receive buffer has filled acknowledges
	// nothing until it has read enough for its kernel to reopen its TCP receive
	// window, so one that keeps reading in smaller pieces is closed like one
	// that has stopped. A connection with nothing queued is not closed. There is no
	// minimum rate. WriteTimeout -1 sets no stall bound at all. An HTTP/2 stream
	// whose client lets its flow-control window run out is bounded by the
	// minimum rate described below. Once the clock runs, the close comes between about 3/4
	// and 5/4 of WriteTimeout after the peer last acknowledged a byte (its progress
	// is sampled every quarter of WriteTimeout; on io_uring a send completion
	// that took bytes restarts the clock at once), plus the engine's sweep interval (25 ms on
	// epoll, up to 2 s on io_uring; a WriteTimeout shorter than that can
	// double). An h2c stream is not detached, and this does not apply to it. When
	// its client stops reading, what cuts it depends on what runs out first. If
	// the stream's flow-control window does, the HTTP/2 minimum rate below
	// resets the stream. If the TCP buffers fill first, the rules below for a
	// response that is not detached apply: the minimum rate on epoll (and
	// adaptive while it runs on epoll), and the send clock on io_uring, where
	// the stream ends when the clock runs out and the connection is closed about
	// max(5s, WriteTimeout) later.
	// On the std engine net/http arms WriteTimeout as one deadline for the
	// whole response and Detach clears it for that request (ReadTimeout never
	// cuts a stream there: net/http has stopped it by the time the handler
	// runs).
	//
	// On std, WriteTimeout then bounds a detached stream's writes one at a
	// time: a Write or Flush that has not finished within WriteTimeout fails
	// (for an SSE event, which is small, that means the client has stopped
	// reading: a client that stays connected and reads nothing ends the stream
	// that way, once the kernel's send buffer for the connection is full, as a
	// write the buffer takes does not block, and [Config.SocketSendBuf] does
	// not apply to std; one very large write to a client that reads too slowly
	// for it fails the same; -1 sets no such bound), and when ShutdownTimeout runs
	// out the writes of the streams still running fail. A response that is not detached, such as
	// a large download or a chunked body written with [Context.StreamWriter]
	// without Detach, stays under WriteTimeout as an absolute deadline for the
	// whole response: raise it or set -1 for such routes. On the epoll engine
	// (and adaptive while it runs on epoll) WriteTimeout bounds a response that
	// is not detached differently: it is a minimum rate on the bytes the client
	// acknowledges, with no elapsed-time ceiling. A response the kernel did not
	// accept whole is queued in the engine ("parked"); the engine's sweep reads
	// how many bytes the client has acknowledged (tcp_info) and holds the
	// connection another WriteTimeout if the client acknowledged at least 64 KiB
	// in the last one (a floor of 64 KiB per WriteTimeout: 64 KiB/s at 1s,
	// about 1 KiB/s at the 60s default), and closes it if it did not. A client
	// that reads at or above the floor is never cut, however long the response
	// takes, and one that reads steadily between two EPOLLOUT edges is not
	// mistaken for a stalled one: a download completes whatever IdleTimeout is.
	// A client that takes less, in whatever pieces (nothing, a byte at a time,
	// a half send queue per WriteTimeout), is closed at the end of the first
	// window, between WriteTimeout and WriteTimeout plus two sweeps after the
	// response parked (the first sweep takes the baseline, the window ends at
	// the first sweep a WriteTimeout later); one that stops after a window it
	// passed, within two WriteTimeouts plus two sweeps after its last byte. A
	// client that takes exactly 64 KiB per window holds the connection, and the
	// part of the response not yet sent, for as many windows as the response has
	// 64 KiB (a response of S bytes: S/64 KiB times WriteTimeout, 64 minutes
	// for 4 MiB at 60s; a smaller WriteTimeout raises the floor), so size
	// WriteTimeout with that in mind. WriteTimeout -1 is no write timeout at
	// any rate. What the client sends is not progress: a pipelined request or
	// an HTTP/2 PING does not hold a parked response. The times above are those
	// of HTTP/1 and hold with the epoll sweep at its 25 ms period, which every
	// worker has whatever ReadHeaderTimeout and the other timeouts are; over
	// HTTP/2 the connection is closed one sweep after its stream is reset.
	// On io_uring the sweeps are paced as ReadTimeout says: a parked HTTP/1
	// response is closed at the first sweep after WriteTimeout has passed since its
	// last activity, and a send that starts makes the next look at that time, so
	// the close comes when WriteTimeout falls due, not up to a sweep period after
	// it. For an HTTP/2 response the client does not take, the window is set by the
	// goroutine that writes: only an inline handler's, on the loop, is looked at
	// when it falls due; a pooled handler's (the default) is set on a pool
	// goroutine and is met at the old period, about WriteTimeout plus three sweeps
	// on an idle worker (a client that took 64 KiB of an 8 MiB response, with a 2 s
	// WriteTimeout, was closed at 3.13 to 3.96 s in CI).
	//
	// While the rule has a baseline for a parked response (from the first sweep
	// that finds it parked), it is the only bound on the connection:
	// ReadTimeout and IdleTimeout do not apply, so a client at or above the
	// floor is not cut by either whatever they are next to WriteTimeout (the
	// defaults are 60s, 600s and 60s), and one that stops is closed by the rule
	// within the times above. They apply again from the end of the response. A
	// socket that does not report acknowledged bytes (not TCP, or a TCP stack
	// that leaves bytes_acked at 0) has the flush clock alone, "no flush took
	// bytes for WriteTimeout", and ReadTimeout and IdleTimeout run from the
	// last flush that took bytes there, as before the rule. The rule covers an
	// HTTP/2 response parked on the socket too. A response that waits for the
	// client's HTTP/2 flow-control window is not parked (nothing is queued on
	// the socket); WriteTimeout bounds its stream in its own right, as a
	// minimum rate, on the native engines: in each WriteTimeout window a stream
	// that holds bytes waiting for the window, buffered or still held by a handler
	// on the worker pool that is blocked in its write, must have had at least
	// 64 KiB of them (or all it held, if less) sent, released by the client's
	// WINDOW_UPDATEs, or it is
	// reset with RST_STREAM(INTERNAL_ERROR), as net/http resets a stream at its
	// write deadline. There is no ceiling, where std's deadline is absolute: a
	// stream that releases at least that on average, lagging the rate by no
	// more than four windows' worth (surplus released in one update carries to
	// the next windows, and the bytes in flight when the stream stalled cover its
	// first), is not cut however long its response takes. A PING or a
	// WINDOW_UPDATE of a byte is not progress. A client that updates in big steps
	// (nghttp2 and curl, at half the window) is fine while the gap between its
	// updates stays under about five WriteTimeouts: half the window divided by the
	// rate it reads at. When the connection as a whole releases at least 64 KiB
	// in a window, a stream that takes less (parallel downloads share the
	// client's socket) is held while it takes half its fair share of it, and,
	// when it takes less, for as many windows in a row as the client needs to read
	// what is in flight on the connection at the rate the connection moves (the
	// bytes sent and not yet granted back at the connection level over what the
	// connection released in the window), at least three and at most twelve. The
	// connection counts as moving for four windows after its other streams last
	// released 64 KiB, so a connection whose other streams release a floor only once
	// in four windows keeps its stalled streams for as long as the allowance lasts: a
	// client that returns window in big steps leaves some windows with neither a grant
	// nor a send. Those windows count as idle ones, so the bound below holds. A
	// download queued behind its siblings' bytes in the client's socket is cut where
	// the bytes ahead of it take longer than that to read (N streams of W bytes in
	// flight on a link of L bytes/s: N x W / L over about 16 WriteTimeouts, the cut
	// beginning between 16.8 and 21), so a server whose clients are on slow links
	// should set WriteTimeout to 2s or more, and 5s where the links are slower than a
	// megabyte a second. Measured with Go's HTTP/2 client on epoll and adaptive: 4 x
	// 8 MiB on 1 MB/s and 8 x 8 MiB on 2 MB/s complete at 1s, 2s and 5s, with about one
	// window of headroom; on io_uring the engine's own send clock closes such a
	// connection at 1s, so io_uring is measured from 5s. A stream that is paused, or
	// dribbles one byte at a time, beside siblings that keep the connection moving is
	// held for as long: up to 17 windows in all (13 for the default window), against 8
	// when little is in flight. When the connection itself
	// releases less than 64 KiB while it holds more, for more windows than the
	// bank covers, the verdict is the first window that does not move. The end of a response is given grace: a stream that holds less than
	// 64 KiB, and has had half of it sent in the window, or any stream while the
	// connection as a whole holds less than 64 KiB (the last bytes of the transfer
	// are on the wire, and the grant for them can wait behind its siblings' bytes in
	// the client's socket for more than a window), is held for three windows more
	// and reset in the fourth if nothing moves it. A stream the client never
	// grants is reset after 1+k windows alone, or 4+k with siblings that keep the
	// connection moving and little in flight on it, k being the number of whole
	// 64 KiB in the bytes in flight when it stalled (about the peer's initial
	// window), at most four: 1 and 4
	// WriteTimeouts for the default 64 KiB window, 5 and 8 for a window of 256 KiB or
	// more. When what it has left to send is under 64 KiB (the response is a
	// little longer than the window), the bytes in flight are spent a whole floor a
	// window, and the tail grace above follows: 5 WriteTimeouts for the default
	// window, 6 for 128 KiB, 8 for 256 KiB or more. A one-byte WINDOW_UPDATE
	// dribbler is reset in window max(2, 1+k): the 2nd of the default window, the
	// 3rd of 128 KiB, the 4th of 192 KiB, the 5th of 256 KiB or more. A stream
	// whose own window has room but whose bytes wait for the connection's is
	// credited with what the whole connection released. While such a stream
	// lives, ReadTimeout and IdleTimeout do not close the connection
	// (WriteTimeout is its bound), so a silent client's unread response, and the
	// buffer it pins, lives for up to 8 WriteTimeouts (5, with the default window)
	// where it used to be dropped with the whole connection at ReadTimeout. A
	// handler on the worker pool that blocks in its write for the client's window
	// (a response over the connection's 4 MiB output budget, a StreamWriter's
	// Write) is bounded by the same rule, judged by its own timer from the moment it
	// first blocks, so that parallel downloads on one connection are not lost to a
	// deadline that is absolute (celeris#906 had WriteTimeout in all from the first
	// block): its write returns an error that wraps os.ErrDeadlineExceeded when the
	// stream is reset. While an event loop of the server has been in one batch of
	// events (all the handlers it runs, not one) for half a WriteTimeout (at least
	// 2s, which matters only for a WriteTimeout under 4s: at the 60s default the
	// threshold is 30s; a healthy loop of an overloaded or instrumented host has
	// batches of a second or two), as a synchronous handler that waits for a lock a
	// waiting handler holds across its response write makes it, or any slow blocking
	// call, every such wait that has lasted a WriteTimeout is bounded by WriteTimeout
	// in all, as before: at most max(WriteTimeout/2, 2s) + WriteTimeout from the start
	// of the freeze (1.5 WriteTimeouts for a WriteTimeout of 4s or more), whatever the
	// client reads. The server says so once per episode, in a Warn log line
	// ("the minimum rate of a pool handler's wait for window is suspended"), and
	// logs the reason of each such reset at Debug level (rate, or loop-blocked). A
	// client that stops reading altogether for a WriteTimeout (a pause of 1s at
	// WriteTimeout 1s) loses its connection to the engines' write clock on epoll and
	// io_uring alike, with or without this rule, and on io_uring so does a client that
	// reads at 1 MB/s at WriteTimeout 1s (a send that does not complete for a
	// WriteTimeout); use 2s or more for clients that pause, 5s for io_uring on slow
	// links. A request error read while a
	// response is queued (a malformed request) puts the connection on the
	// closing drain below, which counts each byte the client acknowledges and
	// has no floor: a client that sends one and then takes a few bytes per
	// WriteTimeout holds the connection, a known limit that is not changed here.
	// io_uring is unchanged: it has no rate, and measures WriteTimeout from
	// the last read, the start of a send from an idle connection or a
	// completed send (a client that completes one send per WriteTimeout, or
	// sends another request, restarts it), not from the request's headers as
	// std does. A timeout sweep that finds the connection's bytes still in the
	// engine's own hands (a SEND not yet submitted to the kernel, or queued
	// for want of room in the submission ring) gives back the time the worker
	// stalled in that loop iteration, and only that: a stall of the worker is
	// not the client's, and the clock of a partial send's remainder is not
	// restarted. On io_uring a response whose
	// unsent remainder is under 64 KiB, to a client that stops reading, on an
	// otherwise idle worker, can outlast WriteTimeout (measured with async
	// responses of 96 to 144 KiB; the larger and the sync sizes are closed).
	// On epoll, a response parked behind a handler that holds the connection's
	// dispatch lock for longer than WriteTimeout can be closed at WriteTimeout
	// even though nothing is queued for it (a narrow pipelined-handler case).
	// A response that ends the connection (Connection: close, a request error,
	// a refused write) has a drain of its own on both native engines: the connection is cut
	// once the client has taken no byte for WriteTimeout (epoll) or
	// max(5s, WriteTimeout) (io_uring), and for 5 s on either when WriteTimeout
	// is -1. A byte taken is a flush or send completion that moved the
	// response, or bytes the client acknowledged (tcp_info, sampled about every
	// quarter of that bound). Both signs follow the client's TCP stack, not what
	// the client reads. A client that reads as data arrives is not cut, and
	// holds the connection and the unsent response for as long as it does. A
	// client whose receive buffer has filled acknowledges nothing until it has
	// read enough for its kernel to reopen its TCP receive window, so one that
	// reads in smaller pieces is cut like one that has stopped. Each byte taken
	// restarts that clock: there is no absolute limit on such a connection.
	//
	// With -1, an HTTP/2 response that has to wait for the client's
	// flow-control window has no deadline either on epoll, io_uring and
	// adaptive: a handler that the connection's buffering budget (4 MiB) makes
	// wait stays blocked until the client grants window (WINDOW_UPDATE) or the
	// connection closes, so a stalled HTTP/2 client can hold a stream (and its
	// handler) for as long as it keeps the connection open. A synchronous
	// handler that waits for such a handler, for example one that needs a lock
	// the waiting handler holds across its response write, holds its event
	// loop; if that loop also owns the slow client's connection, it never
	// sees the WINDOW_UPDATE or the close, the wait never ends, and Shutdown
	// cannot stop the server. std recovers once the client closes. Keep
	// WriteTimeout finite when handlers share locks across response writes.
	WriteTimeout time.Duration
	// IdleTimeout is the max duration a keep-alive connection may be idle.
	// Zero uses the default (600s). Set to -1 for no timeout. A value below -1
	// is refused when the server starts. On an HTTP/2
	// connection it runs from the last stream activity while no stream is open
	// (PING, SETTINGS and WINDOW_UPDATE frames do not move it) and is not
	// applied while a stream the server owes an answer for is open; see
	// ReadTimeout. A connection that still has output to send (in its buffers or
	// the kernel's send queue) is not idle while the output goes out: the period
	// restarts, and the connection is closed (GOAWAY with NO_ERROR where it can
	// still be sent, then the close; the end of the output may be lost) at the end
	// of a period in which the peer acknowledged no more than the control frames
	// (PING and SETTINGS acknowledgements, WINDOW_UPDATEs) the server sent it, as a
	// client that has stopped reading and one that pings faster than its round
	// trip leave it; so is one that has acknowledged nothing at all. A client that
	// reads as data arrives acknowledges more. One whose receive buffer has
	// filled acknowledges nothing until it has read enough for its kernel to
	// reopen its TCP receive window. Where the bytes the peer has
	// acknowledged cannot be read (a host whose TCP stack does not report them, a
	// failed getsockopt) the period is always extended. A frame for a stream the server reset moves the period only for a
	// request that expired at ReadTimeout, for the 2 x ReadTimeout its late DATA may
	// take. On epoll, for a response parked on the socket, see WriteTimeout.
	//
	// How closely IdleTimeout is enforced is described under ReadTimeout.
	//
	// TCP keep-alive is separate from all these timeouts and has no field. An
	// accepted connection carries Go's settings on every engine (15 s of
	// silence, then a probe every 15 s, reset after 9 unanswered), so a peer
	// that vanishes without closing is noticed after about 150 s, also on a
	// connection no timeout covers, such as an idle detached stream. It does
	// not act while bytes sent to the peer are unacknowledged (see
	// WriteTimeout). With [Server.StartWithListener], std leaves the setting to
	// the listener; the native engines listen on a socket of their own and set
	// Go's.
	IdleTimeout time.Duration
	// ShutdownTimeout is the deadline of the graceful shutdown that cancelling
	// the context of StartWithContext or StartWithListenerAndContext starts
	// (default 30s): one deadline for the drain of in-flight requests and then
	// the OnShutdown hooks, which run with what is left of it (a context that
	// is already done, when the drain used all of it: the hooks run all the
	// same, and the Start call returns after them).
	//
	// When the timeout runs out with a handler still running, the Start call
	// returns anyway, after the OnShutdown hooks. A handler cannot be stopped:
	// it keeps running.
	//
	// On epoll, io_uring and adaptive, from that return on:
	//   - the server has no listener and creates none: the address can be
	//     bound again at once;
	//   - no connection is accepted;
	//   - the connections the engine holds are shut down, and their clients see
	//     the end of the stream; the exceptions are in docs/shutdown-timeout.md.
	//     A hijacked connection stays the application's.
	//
	// A handler that outlives the timeout keeps its [Context], request and
	// response. What it writes after its connection was shut down is discarded.
	// A worker that was busy at that moment may still start handlers for
	// requests that had already arrived. What the OnShutdown hooks released is
	// gone, so a program that gets the timeout error should exit, not keep
	// serving.
	//
	// A worker stuck in a handler releases its sockets and goroutines only
	// when that handler returns. std leaves the connections of running handlers
	// open, as net/http does.
	//
	// [Server.Shutdown] does the same when its ctx is done (a deadline, or a
	// cancel); a ctx that is never done waits for the handler. Set the timeout
	// above the time the longest request you want to finish needs.
	ShutdownTimeout time.Duration

	// MaxFormSize is the maximum memory used for multipart form parsing
	// (default 32 MB). Set to -1 to disable the limit; a value below -1 is
	// refused when the server starts. It applies to a body
	// the engine has already accepted, so it is also bounded by
	// [Config.MaxRequestBodySize] (default 4 MiB): a multipart body over that
	// is refused before the handler runs.
	MaxFormSize int64

	// MaxRequestBodySize is the maximum allowed request body size in bytes
	// across all protocols (H1, H2, bridge). 0 uses the default (4 MiB; it
	// was 100 MB before v1.6.0). Set to -1 to disable the limit (unlimited); a
	// value below -1 is refused when the server starts.
	//
	// The engine buffers the whole body in memory before the handler runs, so
	// the limit times the number of requests in flight is what clients can
	// make the server hold (each HTTP/2 stream is a request, up to
	// MaxConcurrentStreams per connection). The limit is server-wide: set it
	// to the largest body any route accepts, and cap the other routes lower
	// with the middleware/bodylimit package; treat -1 as a choice to accept
	// the memory. A body over the limit is refused before the handler runs:
	// with 413 on HTTP/1.1 and on HTTP/2 under the std engine, with
	// RST_STREAM on HTTP/2 under the epoll, io_uring and adaptive engines
	// (which currently also end the connection). A multipart or form body is
	// a request body like any other, so with the default the default
	// [Config.MaxFormSize] (32 MB) is never reached; raise both for larger
	// multipart uploads.
	MaxRequestBodySize int64

	// MaxConcurrentStreams limits simultaneous H2 streams per connection (default 100).
	MaxConcurrentStreams uint32
	// MaxFrameSize is the max H2 frame payload size, advertised as
	// SETTINGS_MAX_FRAME_SIZE (default 1 MiB, range 16384-16777215). The
	// HTTP/2 protocol default of 16384 is what a peer that sends no SETTINGS
	// is assumed to use.
	MaxFrameSize uint32
	// InitialWindowSize is the H2 initial stream window size, advertised as
	// SETTINGS_INITIAL_WINDOW_SIZE (default 1 MiB, range 1-2147483647). The
	// HTTP/2 protocol default of 65535 is what a peer that sends no SETTINGS
	// is assumed to use. The native engines (epoll, io_uring, adaptive)
	// advertise the configured value and do not enforce it against clients.
	// The std engine applies the field only from 65535 up: a smaller value is
	// raised to 65535, because std enforces the window it advertises while a
	// client sends its first flight assuming 65535 before it has read
	// SETTINGS, and would reset a larger upload with FLOW_CONTROL_ERROR. On
	// std the connection-level window has no field and stays net/http's
	// default.
	InitialWindowSize uint32
	// MaxHeaderBytes is the max header block size (default 16 MB, min 4096).
	// Only the std engine applies it (net/http's Server.MaxHeaderBytes).
	// The native engines (epoll, io_uring, adaptive) ignore it: they cap an
	// HTTP/1 request head at a fixed 64 KiB, and they refuse an HTTP/2 request
	// whose header list is over a fixed 64 KiB (the sum, over its fields, of
	// len(name) + len(value) + 32, as RFC 9113 section 6.5.2 counts it) with
	// RST_STREAM(ENHANCE_YOUR_CALM) on that stream, where std answers 431.
	MaxHeaderBytes int

	// DisableKeepAlive disables HTTP keep-alive; each request gets its own connection.
	DisableKeepAlive bool
	// DisableDeferAccept turns TCP_DEFER_ACCEPT off on the epoll and io_uring
	// engines' listen sockets. Default false: the option stays on.
	//
	// [Server.PauseAccept] carries a client that has connected but not yet
	// sent its request across the pause either way. With the option on it
	// does so by lingering: it clears the option on each listen socket and
	// keeps it open for about 1.5 s before closing it, so it blocks that
	// long. Set this field for a pause that closes the listen sockets at
	// once.
	//
	// What the option saves: while it is on, the kernel keeps a connection
	// that has completed its handshake but sent no data out of the accept
	// queue, so a client that sends its request at once is accepted with
	// the request already queued, and the engine saves a wakeup per new
	// connection. A client that stays silent is accepted about one second
	// after its SYN and is then subject to ReadHeaderTimeout like any other.
	// Turning the option off gives up that wakeup, a cost on connection
	// churn only; keep-alive traffic, where one accept is amortised over
	// many requests, does not see it.
	DisableDeferAccept bool
	// BufferSize is the per-connection I/O buffer size in bytes (0 = engine default;
	// a negative value is refused when the server starts).
	BufferSize int
	// SocketRecvBuf sets SO_RCVBUF for accepted connections (0 = OS default; a
	// negative value is refused when the server starts).
	// The std engine ignores it, and so do the native engines in the
	// unsupported io_uring fixed-files mode.
	SocketRecvBuf int
	// SocketSendBuf sets SO_SNDBUF for accepted connections (0 = OS default; a
	// negative value is refused when the server starts).
	// With a value set, the kernel stops growing the send buffer of the
	// connection on its own (on Linux it doubles the value, and net.core.wmem_max
	// caps it); with 0 the buffer grows on its own up to the maximum of
	// net.ipv4.tcp_wmem (4 MiB by default). A fixed buffer also bounds how long a
	// stream whose client reads nothing stays open: the engine starts queueing
	// bytes, and WriteTimeout starts, only once the buffer is full (see
	// [Config.WriteTimeout]). The std engine ignores it, and so do the native
	// engines in the unsupported io_uring fixed-files mode.
	SocketSendBuf int
	// SocketBusyPoll turns on SO_BUSY_POLL, the Linux per-socket busy polling
	// of the network device's receive queue (NAPI), for the connections the
	// native engines (epoll, io_uring, adaptive) accept. Default 0: off.
	// Before v1.6.0 the engines set it, to 50 microseconds, on every accepted
	// socket with no way to turn it off; it is opt-in now (celeris#1036), and
	// 50 * time.Microsecond restores the old behaviour.
	//
	// What it does here: with the option set, a read that finds a socket
	// empty first runs one pass of the device's receive polling on the
	// calling CPU, and only then reports that there is nothing to read. The
	// budget is not a time the engine spins: the kernel uses it as a limit
	// for blocking reads only (as read from the kernel source, not measured),
	// and the engines' sockets are non-blocking, so any positive value
	// behaves alike, 1 microsecond or 50 or 1 millisecond. It is a Duration
	// because it is the kernel option's own value.
	//
	// The value is 0 (off) or at least one microsecond, up to 2147483647
	// microseconds: a negative one, or one under a microsecond (which the
	// kernel would read as 0 and leave off), is a configuration error and the
	// server does not start. A fraction of a microsecond is dropped (1.5
	// microseconds sets 1). It matters only on Linux with the native engines:
	// the std engine serves through net/http and ignores it, as does every
	// other operating system, and so does the io_uring engine in its
	// unsupported fixed-files mode (CELERIS_IOURING_FIXED_FILES). The kernel
	// must be built with CONFIG_NET_RX_BUSY_POLL, and a driver that supports
	// NAPI busy polling gives it an effect. Where the kernel refuses the
	// option, connections are served without it and a Warn is logged once per
	// process; [Config.SocketRecvBuf] and [Config.SocketSendBuf] are still
	// applied, they are set first.
	//
	// The celeris drivers (redis, postgres, memcached) follow it when they are
	// opened with WithEngine(srv): the connections they register on an event
	// loop take this budget, see [Server.SocketBusyPoll] (celeris#1228). Before
	// v1.6.0 those connections were set to 50 microseconds with no way to turn
	// it off. That was never every connection a driver dials: only those
	// registered on an event loop. Redis Pub/Sub and postgres Connector
	// connections always are. The command connections are only when the driver
	// runs on its own loop, which is: redis with no engine; and redis,
	// memcached and the postgres Pool with the engine of a server that does not
	// run async handlers and either has not started yet or is on the std
	// engine. Otherwise they go through Go's netpoll, and were never set and
	// still are not: memcached and the postgres Pool with no engine, and all
	// three with the engine of a started epoll, io_uring or adaptive server or
	// of any server that runs async handlers. A driver without an engine is off
	// by default; redis and postgres (Connector) have an option of their own.
	// The numbers below are for
	// accepted sockets; no driver traffic was measured.
	//
	// When it is set the engine also asks for SO_PREFER_BUSY_POLL, which the
	// kernel gives only to a process with CAP_NET_ADMIN (that combination was
	// never measured: the benchmark runs below were unprivileged). When it is
	// 0 neither option is touched, and the socket keeps what the kernel gave
	// it (net.core.busy_read, 0 by default).
	//
	// What measuring it showed. Run on and off from one binary on every native
	// engine, on an amd64 host (Intel i40e NIC, 16 queues) and on an arm64 host
	// (big.LITTLE, a single-queue Realtek r8127 NIC), the option moved plain
	// GET throughput only a little: a little up on amd64, not up on arm64. It
	// did not help WebSocket echo, and a request that reads from PostgreSQL was
	// slightly slower with it on. An earlier comparison on the arm64 host
	// (512 connections, GET, io_uring, 90 s runs, 32 runs per arm, the "off"
	// arm a build of the same source with the option removed) saw ksoftirqd on
	// the CPU of one loop take over the receive processing in 5 runs with the
	// option on and in none with it off (Fisher p = 0.026), and requests of 1 s
	// or more (the longest 6.7 s) in 4 runs and in none (p = 0.057). The
	// mechanism is inferred, not observed: that a loop polling the device on a
	// CPU already saturated by receive softirq captured the NIC's receive NAPI
	// there. The stall result is indicative, not firm. The gain measured is
	// small and in one place, and one host showed stalls with it on.
	//
	// Busy polling spends CPU: a read that finds a socket empty runs a pass of
	// device polling on the calling CPU instead of returning at once. What that
	// costs was not measured here. Set it only where you have measured a gain
	// for your own traffic and NIC, and keep the NIC's interrupt vectors off the
	// CPUs that run loops when you do.
	SocketBusyPoll time.Duration
	// MaxConns is the largest number of connections the server keeps open at
	// once, across all of its loops and, on the adaptive engine, across both of
	// its engines. 0, the default, is no limit; a negative value is a
	// configuration error refused when the server starts (celeris#1530).
	// Config.MaxConns now limits open connections server-wide; in v1.5.x it was
	// accepted and ignored. On epoll, io_uring and the adaptive engine a
	// limit needs the engine's wake eventfd; if it cannot be created Start
	// returns an error (std has none).
	//
	// What a client sees at the limit: the connection waits in the kernel's
	// accept queue until a slot frees, and when that queue is full the kernel
	// drops the handshake and the client retries its SYN. Nothing is accepted
	// and closed, and no error response is sent, with the exceptions listed below
	// (a connection reset by a pause or by an engine switch, and the io_uring
	// residue).
	//
	// An HTTP/1 or HTTP/2 connection counts once, however many requests or
	// streams it carries. A WebSocket or SSE connection counts for its whole
	// life, a detached connection until it closes, and a hijacked connection
	// until the net.Conn that [Context.Hijack] returned is closed (or, if the
	// handler drops it without closing it, until the garbage collector closes
	// it). Connections made by the driver packages (PostgreSQL, Redis,
	// Memcached) are outgoing and are not counted. A connection the adaptive
	// engine hands from one of its engines to the other keeps its slot.
	//
	// With a limit set the net.Conn that Hijack returns is a wrapper around the
	// connection the engine accepted (a *net.TCPConn; on the std engine behind a
	// TLS listener, a *tls.Conn). It forwards io.ReaderFrom, io.WriterTo,
	// SyscallConn, File, CloseRead, CloseWrite, SetKeepAlive,
	// SetKeepAlivePeriod, SetKeepAliveConfig, SetLinger, SetNoDelay,
	// SetReadBuffer, SetWriteBuffer and MultipathTCP, but a type assertion to
	// *net.TCPConn (or *tls.Conn) on it fails. Its NetConn method returns the
	// wrapped connection (reach it with an assertion to interface{ NetConn()
	// net.Conn }); closing that connection does not give the slot back, closing
	// the wrapper does. With no limit the hijacked connection is the engine's
	// own *net.TCPConn, as before. On the std engine only hijacked connections
	// are wrapped: a TLS listener's connections stay *tls.Conn for net/http.
	//
	// [Server.PauseAccept] at the limit closes the listeners as it does below
	// it: connections still waiting in the accept queue are reset, as the pause
	// cannot take them past the limit. On the adaptive engine a switch between
	// epoll and io_uring pauses the engine it leaves in the same way. A switch
	// driven by load waits while the limit is reached, including when the limit
	// is reached by idle connections and no client is waiting, and happens once
	// a slot is free; a switch driven by a fault (the fall back from io_uring to epoll when
	// io_uring is erroring) does not wait, and can reset the clients queued for a
	// slot. A switch that begins below the limit can still reset them if the
	// limit is reached while the engine it leaves lingers in its pause.
	//
	// On io_uring a connection is accepted one of two ways, by the headroom: the
	// limit minus the connections open. While the headroom is more than the
	// engine's loops times 4096 the multishot accept stays armed and each accept
	// takes its slot after the accept (one compare and swap). At or below that
	// headroom, which is every time when MaxConns is at most the loops times
	// 4096, the engine takes a slot before each accept4 and gives it back when
	// no connection is waiting; it learns that a connection is waiting from a
	// readiness poll on its listener, so each batch of arrivals costs a poll and
	// an accept4 per connection where the multishot accept costs one completion.
	// Only the multishot path can accept a connection that the limit then
	// refuses: a loop that has seen no completion yet does not know the other
	// loops have filled the limit, and a burst larger than the headroom margin
	// can complete accepts before the loop reacts; those connections are closed
	// at once and counted in [observe.EngineMetrics].ConnLimitRejected, which
	// stays 0 on the other path.
	//
	// With MaxConns set close to the number of open connections and connections
	// opening and closing all the time, new-connection throughput on io_uring is
	// about 5 % lower (measured on amd64: 0.951 and 0.950 of the same server with
	// no limit).
	MaxConns int

	// MemoryLimitBytes is an OPTIONAL soft heap ceiling applied via
	// runtime/debug.SetMemoryLimit at Start. 0 = unset: celeris does not
	// touch the process GC, so embedders keep full control. When >0, the GC
	// collects before the heap balloons during a connection-ramp burst
	// (under the default GOGC=100 that ramp spike is the dominant peak-RSS
	// contributor), trading a few extra GC cycles during the ramp for a
	// lower high-water mark; steady RSS sits far below the limit so steady
	// throughput is unaffected. NOTE: SetMemoryLimit is PROCESS-GLOBAL, so
	// this is opt-in only — set it when celeris owns the process (e.g. a
	// dedicated server binary). See [DeriveMemoryLimit] for a sized default.
	// The same stance holds for [Config.GCPercent]: celeris changes no
	// process-global runtime setting unless you opt in by setting the field.
	// Unlike GCPercent, this limit is NOT put back when the server stops.
	MemoryLimitBytes int64

	// GCPercent is an OPTIONAL garbage-collector target, applied via
	// runtime/debug.SetGCPercent when the server starts (the same knob as the
	// GOGC environment variable). 0 = unset: celeris does not touch the
	// process GC, so embedders, GOGC and [Config.MemoryLimitBytes] keep full
	// control; that is the default. A value above 0 is applied at Start,
	// never at init, and it wins over GOGC. A negative value is refused by
	// validation, because it would switch the collector off.
	//
	// Why it exists: a large-message WebSocket echo allocates on every
	// message, and a GC cycle that starts while the loops are busy can hold
	// the free Ps the handlers need, which lifts the p99. A larger target
	// means fewer cycles. In a cluster measurement of that workload (amd64,
	// epoll engine, GOGC=400 set through the environment, not through this
	// field), the p99 tail came much closer to net/http at high load. The
	// cost is memory: peak resident memory was noticeably higher, and p99 at
	// low load was slightly worse. Consider pairing it with a soft ceiling,
	// [Config.MemoryLimitBytes] or GOMEMLIMIT, when memory is bounded; that
	// pairing was not measured, and a ceiling close to the live heap brings
	// the frequent GC cycles back, which undoes the gain.
	//
	// NOTE: SetGCPercent is PROCESS-GLOBAL, so this is opt-in only: set it
	// when celeris owns the process (for example a dedicated server binary).
	// Unlike [Config.MemoryLimitBytes], which is never undone, GCPercent is
	// restored: the target that was in force before the first opted-in server
	// started is put back when the last opted-in server in the process stops
	// (Shutdown, a failed start, or a Start that returns without one), but
	// only if the process target is still the last value celeris wrote;
	// a value set by other code is left alone. While several opted-in servers
	// run in one process, the last value written stays in force, whichever
	// server stops first.
	GCPercent int

	// DisableMetrics disables the built-in metrics collector. When true,
	// [Server.Collector] returns nil and per-request metric recording is skipped.
	// Default false (metrics enabled).
	DisableMetrics bool

	// AsyncHandlers dispatches HTTP handlers to spawned goroutines instead of
	// running them inline on the engine's LockOSThread'd worker. Enabling
	// this is the right choice when handlers do blocking I/O (DB drivers,
	// external HTTP calls, file reads): the worker returns to epoll_wait /
	// io_uring_enter while the handler blocks, so the per-worker serialization
	// ceiling (NumWorkers × 1/RTT) is replaced by goroutine-per-connection
	// parallelism, matching net/http's concurrency model.
	//
	// When AsyncHandlers is set (an unset Engine counts as the engine Start
	// resolves it to), celeris drivers opened WithEngine(srv) auto-select
	// their direct net.Conn path (Go netpoll parks handler Gs on
	// EPOLLIN without blocking an M), validated on MSR1 at celeris-epoll +
	// celerismc jumping from 64k → 105k rps.
	//
	// The cost on pure-CPU handlers is a goroutine spawn per request (~100ns)
	// plus scheduler overhead — measured regression on a static-response
	// bench is ~3–5%. Keep AsyncHandlers false for latency-critical CPU-only
	// workloads; enable it for any workload that touches a DB, cache, or
	// upstream service.
	//
	// A handler that runs inline must not call runtime.Goexit (t.FailNow,
	// t.Fatal and t.SkipNow in a test's handler do, and so do some
	// libraries): on the native engines it runs on the event-loop goroutine,
	// and a Goexit ends that loop for good, leaving its connections and its
	// SO_REUSEPORT listener unserved. The engine logs an Error and cannot
	// recover; see [Route.Sync]. The global middleware and the NotFound or
	// MethodNotAllowed handler of a request no route matches run inline too,
	// at least until a run of them blocks (see below), so they must not call
	// it either. An [Route.Async] route's
	// handler does not run on the loop, so a Goexit there leaves the loop
	// serving: on HTTP/1.1 the native engines close that connection and log an
	// Error; on HTTP/2 the stream gets no answer and nothing is logged (see
	// [Route.Async]).
	//
	// A handler that runs inline runs on a thread the native engines (epoll,
	// io_uring) pinned to one CPU, and a process it starts inherits that pin:
	// os/exec clones the calling thread, the kernel copies its CPU mask into
	// the child, and the mask survives execve and passes to the child's own
	// children. A handler that shells out to ffmpeg, git or an image converter
	// would run it on a single CPU. Go has no per-process CPU field in
	// os/exec's SysProcAttr, so celeris cannot undo it inside the call. Start
	// such a process from a goroutine of its own and wait for it, or mark the
	// route [Route.Async] (or its group, [RouteGroup.Async]): a goroutine
	// never runs on the locked loop thread, so its children get the process's
	// mask, and an Async route's handler runs on one. Setting AsyncHandlers
	// is not enough: a route that only inherits it runs inline, on the loop
	// thread, until a timed run of it blocks, and returns to inline when the
	// promotion expires. A thread that cgo code called from an inline handler
	// creates (pthread_create) inherits the pin the same way. Threads Go
	// starts itself do not. On a host whose CPUs differ in capacity (arm64
	// big.LITTLE) the loops pin to the non-little CPUs only (see
	// https://goceleris.dev/docs/cpu-pinning).
	//
	// AsyncHandlers is the SERVER-LEVEL default. Individual routes and
	// groups can override it per handler with [Route.Async] /
	// [RouteGroup.Async] (most-specific wins: route > group > this
	// default), so a server with mostly CPU routes + a few DB routes can
	// keep this false and mark just the DB routes .Async() / .UsesDriver(),
	// or set this true and mark hot CPU routes .Sync(). On HTTP/2 the
	// override is honored per-stream (sync routes run inline on the event
	// loop, async routes dispatch to the worker pool).
	//
	// A request no route matches (a 404, a 405, the automatic OPTIONS
	// answer) runs the global middleware ([Server.Use]) and any NotFound /
	// MethodNotAllowed handler. With this set, or with at least one route
	// marked [Route.Async] / [Route.UsesDriver], it is dispatched like a route
	// that inherits an async default: inline until a timed run of that chain
	// blocks, then async. All unmatched requests share that one state, and
	// unlike a route's it never settles: every unmatched request is timed
	// (two clock reads), so a chain that blocks for 10 ms or more is caught
	// on its first such run however many fast ones came before it, and one
	// that blocks for less is caught once its slow runs reach a tenth of a
	// loop's time or 8 slow runs come in a row; a chain that blocks less
	// often than that is not caught. On HTTP/2 and on the std engine the
	// runs of all loops count together. The first such request still runs
	// inline and holds its worker until it returns, as does the first after
	// a promotion expires (a few seconds). With this unset and no async
	// route it always runs inline. So a global middleware that can block (a remote session
	// store, an auth upstream, pprof's profile) can hold a worker for
	// unmatched requests; mount it on .Async() routes where that matters.
	//
	// DRIVERS: celeris drivers opened WithEngine(srv) pick their netpoll-park
	// fast path from the server's EFFECTIVE async state — true when this flag
	// is set OR any route is .Async(). So "keep this false + mark DB routes
	// .Async()/.UsesDriver()" selects the fast driver path too, PROVIDED the
	// driver is opened AFTER those routes are registered (the effective state
	// is read at driver construction); otherwise set this true. Setting this
	// true also enables the adaptive safety net that auto-promotes any unmarked
	// handler slower than ~300µs, at a small learning-phase cost that settles to
	// near zero for static routes: a settled route is re-timed for one handler
	// run every adaptiveSettleTTL (celeris#592) — measured at one timed run per
	// concurrently-executing inline handler per tick, ~120 ns each — so a
	// handler whose backend turns slow after it settled is still promoted
	// within that bound instead of blocking an engine worker forever. On the
	// native HTTP/1 engines the classifier never moves a WebSocket or SSE
	// upgrade to a goroutine, as an upgrade's timed run usually measures the
	// thread waiting for a CPU and its connection would keep the goroutine for
	// life: if the code before the upgrade blocks (a database or network call),
	// mark the route .Async(), and know that its connections are then served on
	// a goroutine for life. A detach on a stream that stays on the loop thread
	// (for example HTTP/2) is a blocking run and promotes at once.
	//
	// Default: false.
	AsyncHandlers bool

	// OnExpectContinue is called when an H1 request contains "Expect: 100-continue".
	// If the callback returns false, the server responds with 417 Expectation Failed
	// and skips reading the body. If nil, the server always sends 100 Continue.
	// The method, the path and the header strings are request strings, valid only
	// during the call (on epoll and io_uring, views of the receive buffer; see the
	// package doc): copy one with [strings.Clone] before anything keeps it.
	// Several Cookie lines are one field joined with "; ", as the handler sees
	// them.
	//
	// On the native engines the callback runs on the event-loop goroutine,
	// except on a connection already promoted to async dispatch, where it runs
	// on that connection's goroutine. It must not call runtime.Goexit: on the
	// loop that ends the loop for good, and the engine only logs an Error (see
	// [Route.Sync]).
	OnExpectContinue func(method, path string, headers [][2]string) bool

	// OnConnect is called when a new connection is accepted. The addr is the
	// remote peer address. Must be fast — blocks the event loop.
	//
	// It runs on the event-loop goroutine on the native engines, whether the
	// connection's routes are [Route.Async] or not, so it must not call
	// runtime.Goexit: that ends the loop for good and the engine only logs an
	// Error (see [Route.Sync]). The [Std] engine runs it on a helper goroutine
	// the accept path waits for, so a Goexit there ends only that helper and is
	// logged as an Error: the connection proceeds and the engine keeps
	// accepting.
	OnConnect func(addr string)
	// OnDisconnect is called when a connection is closed. The addr is the
	// remote peer address. Must be fast — blocks the event loop.
	//
	// The same contract as [Config.OnConnect]: it runs on the event-loop
	// goroutine on the native engines and must not call runtime.Goexit.
	//
	// OnDisconnect can run after Start has returned, for a connection abandoned
	// at the ShutdownTimeout, as the driver onClose callbacks already do.
	OnDisconnect func(addr string)

	// TrustedProxies is a list of trusted proxy CIDR ranges (e.g., "10.0.0.0/8",
	// "172.16.0.0/12", "192.168.0.0/16"). When set, ClientIP() reads
	// X-Forwarded-For and X-Real-Ip only if the connection's immediate peer is
	// itself inside these networks (any other peer is reported as the peer
	// address), and then only trusts X-Forwarded-For hops from these networks.
	// When empty (the default), ClientIP() does not trust forwarding headers:
	// it returns the connection's peer address and ignores X-Forwarded-For and
	// X-Real-Ip.
	TrustedProxies []string

	// Logger is the structured logger (default slog.Default()).
	Logger *slog.Logger

	// EnableH2Upgrade controls whether the server honors RFC 7540 §3.2
	// "HTTP/1.1 Upgrade: h2c" requests, promoting an HTTP/1 connection to
	// cleartext HTTP/2 on the original request's handler (dispatched on
	// stream 1). Resolution follows three cases:
	//   - nil (default): inferred from Protocol — enabled for Auto,
	//     disabled for H2C (clients already speak H2 directly) and for
	//     HTTP1 (the connection stays HTTP/1.1 unless true asks for the
	//     upgrade).
	//   - non-nil true: force enabled. Useful to opt into upgrade on
	//     Protocol=H2C or HTTP1 for clients that prefer to negotiate.
	//   - non-nil false: force disabled, even on Protocol=Auto. Useful when
	//     the engine intentionally only serves HTTP/1, or to refuse the
	//     upgrade handshake (a request-smuggling surface behind some
	//     proxies): a request carrying Upgrade: h2c is then served as
	//     plain HTTP/1.1. Prior-knowledge h2c on Auto is not affected.
	//
	// All four engines (Std, Epoll, IOUring, Adaptive) decide whether a
	// well-formed Upgrade: h2c request (Connection lists Upgrade and
	// HTTP2-Settings, Upgrade is exactly h2c, exactly one HTTP2-Settings
	// whose value decodes) is upgraded the same way for every Protocol and
	// every value:
	//
	//	Protocol  nil   &false  &true
	//	Auto      101   no      101
	//	H2C       no    no      101
	//	HTTP1     no    no      101
	//
	// "no" is no upgrade: on Auto and HTTP1 the request is served as plain
	// HTTP/1.1. On H2C the listener is HTTP/2: Epoll, IOUring and Adaptive
	// answer such a request with an HTTP/2 SETTINGS frame, and Std, which
	// also serves plain HTTP/1.1 on an H2C listener, serves it as HTTP/1.1.
	// Prior-knowledge h2c (a connection that opens with the HTTP/2 preface)
	// is served on Auto and H2C whatever this says, and never on HTTP1.
	//
	// The HTTP2-Settings header follows RFC 7540 section 3.2.1 on all four
	// engines: a request with exactly one such header is upgraded when its
	// value is a base64url SETTINGS payload (a whole number of 6-byte
	// entries; an empty value is a payload with none), and a request whose
	// header is missing, repeated or not such a payload is not upgraded: it
	// is served as plain HTTP/1.1, never answered with an error status.
	EnableH2Upgrade *bool

	// DisableAutoHEAD turns off the router's automatic HEAD answer
	// (celeris#421). By default a HEAD request to a path that has a GET route
	// and no HEAD route runs the GET route (RFC 9110 §9.3.2: HEAD is GET
	// without the content; the engine sends the headers and drops the body),
	// and the path's Allow lists HEAD. When true, the router no longer
	// answers HEAD with a GET route: a HEAD request that no HEAD route (or
	// middleware, below) answers is answered like a method the path does not
	// support, 405 Method Not Allowed with an Allow header that does not list
	// HEAD (or 404 if the path has no route), running the
	// [Server.MethodNotAllowed] handler. What still answers HEAD: a route
	// registered with [Server.HEAD] or [Server.Any] (which registers HEAD),
	// and middleware that answers it itself (healthcheck, swagger, static,
	// anything in a [Server.Pre] or [Server.Use] chain that writes the
	// response). Use it to keep a GET handler with a side effect, or a
	// streaming one, from running for HEAD requests. Default: false (HEAD is
	// answered by the GET route).
	DisableAutoHEAD bool

	// DisableAutoOPTIONS turns off the router's automatic OPTIONS answer
	// (celeris#421). By default an OPTIONS request to a path that has routes
	// and no OPTIONS route is answered 200 with an Allow header and
	// Content-Length: 0 (RFC 9110 §9.3.7) after the global middleware
	// ([Server.Use]) has run, and the path's Allow lists OPTIONS. When true,
	// the router no longer answers it: an OPTIONS request that no OPTIONS
	// route (also through [Server.Any]) or middleware, below, answers is
	// answered like a method the path does not support (405 with an Allow
	// header that does not list OPTIONS, or 404 if the path has no route).
	// The global middleware still runs for it, so a CORS middleware
	// installed with [Server.Use] still answers its preflight, and so does
	// any other middleware that answers OPTIONS itself. Default: false.
	//
	// The Allow header of the automatic answer is set before the global
	// middleware runs, so a middleware's own answer to that request (a CORS
	// preflight's 204, an authentication middleware's 401) carries the path's
	// method list too. RFC 9110 §10.2.1 requires Allow on a 405 and allows it
	// on any other response; a 405's Allow, unlike this one, is set at the end
	// of the chain (see [Server.MethodNotAllowed]). An application that must
	// not name a path's methods to a client that has not authenticated sets
	// DisableAutoOPTIONS and answers OPTIONS in its own middleware or routes.
	DisableAutoOPTIONS bool

	// ReusePort lets several servers or processes listen on [Config.Addr]:
	// the kernel shares new connections among them, and each server counts
	// and drains only its own (its metrics, MaxConns and Shutdown see only
	// the connections it accepted). The default, false, makes a server refuse
	// to start on an address another socket already listens on
	// ([ErrAddrInUse], on every engine); with ReusePort set the epoll,
	// io_uring and adaptive engines do not check and bind beside the other
	// listeners as they did before v1.6.0, and the std engine listens with
	// SO_REUSEPORT.
	//
	// Set it on a process that joins a deliberate group: several processes
	// that serve one port side by side, one per core or one per container
	// sharing a network namespace, and the restart of a native server without
	// refusing connections: start the new process on the same address with
	// ReusePort while the old one serves, then stop the old one. New
	// connections are not refused across that restart; a request already on
	// its way on a kept-alive connection when the old process closes it gets
	// no answer and must be sent again, as with any HTTP/1.1 server
	// (celeris#1591; see [Server.Shutdown]). When a listener of the shared
	// port closes, at a restart or when Adaptive switches engines, the kernel
	// can reset a connection that still waits on it. On Linux 5.14 or later,
	// net.ipv4.tcp_migrate_req=1 lets the kernel move it to another listener
	// instead. On the native engines only the process that joins needs the
	// option: their listeners always have SO_REUSEPORT. On the standard engine
	// every process on the address must set it: its listener has SO_REUSEPORT
	// only with the option. A restart that hands the socket over through
	// [InheritListener] and [Server.StartWithListener] (the standard engine's
	// recipe) needs no ReusePort for its first start. The group is a
	// SO_REUSEPORT group, so it forms only among listeners of one user that
	// set SO_REUSEPORT; when the listener on the address does not
	// (net.Listen's, std without the option) the start fails and the error
	// says the option cannot help.
	//
	// The check is made at start: two servers started within milliseconds of
	// each other in different processes can both pass it (within one process
	// the second waits for the first and is refused).
	//
	// Linux only. On macOS, Windows and FreeBSD a server with ReusePort set
	// fails to start with an error that says so: their kernels do not split
	// new connections among the listeners of one port the way Linux does
	// (FreeBSD's SO_REUSEPORT_LB would, and is not used today).
	ReusePort bool
}

// EngineMetrics is a point-in-time snapshot of engine-level performance counters.
type EngineMetrics = observe.EngineMetrics

// EngineInfo provides read-only information about the running engine.
type EngineInfo struct {
	// Type identifies the active I/O engine (IOUring, Epoll, Adaptive, or Std).
	Type EngineType
	// Metrics is a point-in-time snapshot of engine-level performance counters.
	Metrics EngineMetrics
}

// validateOwnFields checks the fields the engines never see, because
// toResourceConfig does not carry them. MaxFormSize is read by the request
// context: -1 is unlimited and 0 the default, and a value below -1 is refused,
// as the timeouts below -1 are by [resource.Config.Validate].
func (c Config) validateOwnFields() []error {
	var errs []error
	if c.MaxFormSize < -1 {
		errs = append(errs, fmt.Errorf("maxFormSize must be >= -1, got %d", c.MaxFormSize))
	}
	return errs
}

func (c Config) toResourceConfig() resource.Config {
	rc := resource.Config{
		Addr:                 c.Addr,
		Protocol:             engine.Protocol(c.Protocol),
		Engine:               engine.EngineType(c.Engine),
		ReadTimeout:          c.ReadTimeout,
		ReadHeaderTimeout:    c.ReadHeaderTimeout,
		WriteTimeout:         c.WriteTimeout,
		IdleTimeout:          c.IdleTimeout,
		MaxHeaderBytes:       c.MaxHeaderBytes,
		MaxConcurrentStreams: c.MaxConcurrentStreams,
		MaxFrameSize:         c.MaxFrameSize,
		InitialWindowSize:    c.InitialWindowSize,
		DisableKeepAlive:     c.DisableKeepAlive,
		DisableDeferAccept:   c.DisableDeferAccept,
		Logger:               c.Logger,
		ReusePort:            c.ReusePort,
	}

	// Not behind a "> 0" guard, so that Validate sees a negative value: a
	// guard dropped it here and the field read as unset (the default).
	rc.Resources.Workers = c.Workers
	rc.Resources.BufferSize = c.BufferSize
	rc.Resources.SocketRecv = c.SocketRecvBuf
	rc.Resources.SocketSend = c.SocketSendBuf
	rc.Resources.SocketBusyPoll = c.SocketBusyPoll
	rc.Resources.MaxConns = c.MaxConns
	rc.Resources.MemoryLimitBytes = c.MemoryLimitBytes
	// Not behind a "> 0" guard, so that Validate sees a negative target.
	rc.Resources.GCPercent = c.GCPercent
	rc.Resources.WorkloadHint = resource.WorkloadHint(c.WorkloadHint)

	rc.MaxRequestBodySize = c.MaxRequestBodySize
	rc.AsyncHandlers = c.AsyncHandlers
	rc.OnExpectContinue = c.OnExpectContinue
	rc.OnConnect = c.OnConnect
	rc.OnDisconnect = c.OnDisconnect

	// h2c upgrade resolution. Nil → protocol-dependent default (Auto → true,
	// HTTP1/H2C → false). Non-nil → user override honored verbatim. The
	// result goes through SetH2Upgrade so resource.Config.WithDefaults, which
	// cannot tell an explicit false from unset, leaves it alone: it used to
	// turn &false back into true on Auto (celeris#964).
	var enableH2Upgrade bool
	if c.EnableH2Upgrade != nil {
		enableH2Upgrade = *c.EnableH2Upgrade
	} else {
		p := engine.Protocol(c.Protocol)
		enableH2Upgrade = p.IsDefault() || p == engine.Auto
	}
	rc.SetH2Upgrade(enableH2Upgrade)

	return rc
}
