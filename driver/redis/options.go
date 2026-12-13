package redis

import (
	"time"
)

const (
	defaultDialTimeout      = 5 * time.Second
	defaultReadTimeout      = 3 * time.Second
	defaultWriteTimeout     = 3 * time.Second
	defaultMaxIdlePerWorker = 2
	defaultMaxLifetime      = 30 * time.Minute
	defaultMaxIdleTime      = 5 * time.Minute
	defaultPubSubChanBuf    = 256
)

// Config controls a Client. Use [Option] functions to set fields; the zero
// value is not directly usable.
type Config struct {
	// Addr is the TCP endpoint in "host:port" form.
	Addr string
	// Password is the AUTH credential; empty for no auth.
	Password string
	// Username is the ACL user (Redis 6+); empty for legacy auth.
	Username string
	// DB is the numeric database index applied via SELECT post-HELLO.
	DB int
	// DialTimeout bounds each new connection's TCP connect and, separately,
	// its handshake (HELLO, then AUTH and SELECT); default 5s. A server that
	// accepts the connection and does not answer the handshake fails the dial
	// after DialTimeout, also when the caller's context has no deadline.
	DialTimeout time.Duration
	// ReadTimeout is unused currently — responses are driven by the event
	// loop and cancellation is via the request context.
	ReadTimeout time.Duration
	// WriteTimeout is unused currently — writes are non-blocking via the
	// event loop's per-FD queue.
	WriteTimeout time.Duration
	// PoolSize is the total connection cap across all workers; defaults to
	// NumWorkers*4.
	PoolSize int
	// MaxIdlePerWorker bounds each worker's idle list. Default (0): the
	// larger of ceil(PoolSize, or its default, / the number of workers) and 2.
	// A negative value sets no per-worker cap: every open connection may stay
	// idle, on any one worker's list, and the pool still never holds more
	// than PoolSize connections in all.
	MaxIdlePerWorker int
	// MaxLifetime is the max age of a pooled conn; default 30m.
	MaxLifetime time.Duration
	// MaxIdleTime is the max idle duration before eviction; default 5m.
	MaxIdleTime time.Duration
	// HealthCheckInterval is the interval at which the pool's background
	// health checker pings idle connections. Default 30s; 0 disables.
	HealthCheckInterval time.Duration
	// Proto selects the negotiation target (2 or 3); default 3 with
	// RESP2 fallback.
	Proto int
	// ForceRESP2 disables the HELLO handshake and speaks RESP2 plus AUTH+
	// SELECT. Useful for ElastiCache compatibility.
	ForceRESP2 bool
	// Engine hooks the driver into a running celeris.Server's event loop.
	// If nil, a standalone loop is resolved on NewClient.
	Engine ServerProvider
	// OnPush is invoked when a RESP3 push frame arrives on a command
	// connection. The channel is the first element of the push array
	// (e.g. "invalidate" for client-tracking invalidations) and data
	// carries the remaining elements. If nil, push frames on command
	// connections are silently dropped. It runs on the event loop, not on
	// the goroutine that issued a command: see [Client.OnPush] for what it
	// must not do.
	OnPush func(channel string, data []Value)
	// SocketBusyPoll is the SO_BUSY_POLL budget (Linux) put on the connections
	// this driver registers on an event loop. Default 0: off, and then no
	// setsockopt call is made. It is opt-in, as celeris.Config.SocketBusyPoll
	// is for the connections a server accepts (celeris#1228). A budget of at
	// least one microsecond sets it, in whole microseconds. Anything else (0, a
	// negative value, less than a microsecond) leaves it unset, and then
	// the connection takes the server's Config.SocketBusyPoll when Engine is
	// set, so one setting decides both; an unset option cannot turn off a
	// server that has it on.
	//
	// Which connections it reaches: every Pub/Sub connection, and the command
	// connections of a Client that runs on an event loop, which is a Client with
	// no Engine and one whose Engine is a server that does not run async
	// handlers and either has not started yet or is on the std engine, which
	// has no event loop of its own (the driver then uses its own loop, not the
	// server's). The command connections of a Client opened with the Engine of
	// a started epoll, io_uring or adaptive server, or of one that runs async
	// handlers (also before it starts), dial through Go's netpoll and are never
	// tuned. A refused setsockopt is ignored, silently; the server
	// logs a warning once. See celeris.Config.SocketBusyPoll for what it does
	// and what was measured.
	SocketBusyPoll time.Duration
}

// Option mutates a Config during NewClient.
type Option func(*Config)

// WithPassword sets the AUTH password.
func WithPassword(s string) Option { return func(c *Config) { c.Password = s } }

// WithUsername sets the AUTH username (Redis 6 ACL).
func WithUsername(s string) Option { return func(c *Config) { c.Username = s } }

// WithDB selects a database index.
func WithDB(db int) Option { return func(c *Config) { c.DB = db } }

// WithDialTimeout sets Config.DialTimeout: the bound of a new connection's TCP
// connect and of its handshake, each.
func WithDialTimeout(d time.Duration) Option { return func(c *Config) { c.DialTimeout = d } }

// WithReadTimeout sets the read timeout (currently advisory).
func WithReadTimeout(d time.Duration) Option { return func(c *Config) { c.ReadTimeout = d } }

// WithWriteTimeout sets the write timeout (currently advisory).
func WithWriteTimeout(d time.Duration) Option { return func(c *Config) { c.WriteTimeout = d } }

// WithPoolSize sets the total connection cap.
func WithPoolSize(n int) Option { return func(c *Config) { c.PoolSize = n } }

// WithMaxIdlePerWorker bounds each worker's idle list.
// A negative n sets no per-worker cap: every open connection may stay idle,
// on any one worker's list, and the pool still never holds more than PoolSize
// connections in all.
func WithMaxIdlePerWorker(n int) Option { return func(c *Config) { c.MaxIdlePerWorker = n } }

// WithMaxLifetime sets the pooled conn lifetime.
func WithMaxLifetime(d time.Duration) Option { return func(c *Config) { c.MaxLifetime = d } }

// WithMaxIdleTime sets the pooled conn idle eviction.
func WithMaxIdleTime(d time.Duration) Option { return func(c *Config) { c.MaxIdleTime = d } }

// WithHealthCheckInterval sets the background health-check sweep interval.
// Default is 30s; pass 0 to disable.
func WithHealthCheckInterval(d time.Duration) Option {
	return func(c *Config) { c.HealthCheckInterval = d }
}

// WithEngine hooks the driver into a celeris.Server's event loop.
//
// The driver takes the server's event loop once, when it is opened: open it after
// srv.Addr() is non-nil to share the server's loops; opened earlier it uses the
// driver's own loop for its whole life.
//
// The command pool dials direct connections when the server runs async handlers
// (the server's Config.AsyncHandlers or an .Async() route; an unset Config.Engine
// counts), whenever it is opened; Pub/Sub stays on the loop.
func WithEngine(sp ServerProvider) Option {
	return func(c *Config) { c.Engine = sp }
}

// WithSocketBusyPoll sets [Config.SocketBusyPoll], the SO_BUSY_POLL budget of
// the driver's connections on an event loop (Linux; off by default, and
// inherited from the server under WithEngine). Only a budget of one
// microsecond or more counts: it wins over the server's.
func WithSocketBusyPoll(d time.Duration) Option { return func(c *Config) { c.SocketBusyPoll = d } }

// WithForceRESP2 forces the RESP2 dialect; skips HELLO.
func WithForceRESP2() Option { return func(c *Config) { c.ForceRESP2 = true } }

// WithProto sets the preferred protocol (2 or 3). Default is 3 with fallback.
func WithProto(p int) Option { return func(c *Config) { c.Proto = p } }

// WithOnPush registers a callback for RESP3 push frames that arrive on
// command connections (e.g. client-tracking invalidation messages). The
// channel is the push kind (first array element) and data carries the
// remaining elements. If unset, push frames on command connections are
// silently dropped. fn runs on the event loop: see [Client.OnPush] for what
// it must not do.
func WithOnPush(fn func(channel string, data []Value)) Option {
	return func(c *Config) { c.OnPush = fn }
}
