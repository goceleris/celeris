package redis

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris/driver/internal/async"
	"github.com/goceleris/celeris/internal/driver/redis/protocol"
)

// SentinelConfig configures a Sentinel-managed Redis client.
type SentinelConfig struct {
	// MasterName is the Sentinel master group name (required).
	MasterName string
	// SentinelAddrs is the list of sentinel addresses in "host:port" form.
	// At least one is required.
	SentinelAddrs []string
	// Password is the AUTH credential for the Redis master (not sentinel).
	Password string
	// SentinelPassword is the AUTH credential for sentinel connections (Redis 6+).
	SentinelPassword string
	// Username is the ACL user for the Redis master (Redis 6+).
	Username string
	// DB is the database index applied via SELECT on the master.
	DB int

	PoolSize int
	// MaxIdlePerWorker bounds each worker's idle list on the master's client
	// ([Config].MaxIdlePerWorker). Zero or a negative value leaves the
	// default: unlike [WithMaxIdlePerWorker], a negative value here does not
	// lift the cap.
	MaxIdlePerWorker int
	// DialTimeout bounds each new connection's TCP connect and, separately,
	// its handshake; default 5s. See [Config].DialTimeout. It also bounds the
	// query for the master address that NewSentinelClient makes to each
	// sentinel in turn (connect, handshake and reply together).
	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	Engine       ServerProvider
	// SocketBusyPoll is forwarded to each client the SentinelClient opens: see
	// [Config].SocketBusyPoll.
	SocketBusyPoll time.Duration
}

// sentinelDownGrace is how long watchFailover lets the PubSub of the sentinel
// it follows stay down (see PubSub.downFor) before it gives that sentinel up
// and lets subscribeLoop connect to the next address of SentinelAddrs
// (celeris#887 item 29). A sentinel that restarts within it keeps the
// subscription.
var sentinelDownGrace = 5 * time.Second

// sentinelSwitchBackoffBase is the first pause of handleSwitchMaster between
// two dials of the new master (it doubles, up to 2 s). A variable so a test can
// make the pause end at once.
var sentinelSwitchBackoffBase = 100 * time.Millisecond

// SentinelClient is a Redis client managed by Redis Sentinel. It discovers the
// current primary via Sentinel, connects to it, and automatically reconnects
// to the new primary when a failover is detected.
type SentinelClient struct {
	cfg    SentinelConfig
	client *Client
	mu     sync.RWMutex

	sentinelMu    sync.Mutex
	sentinelConns []*sentinelConn

	closeCh chan struct{}
	closed  atomic.Bool

	// ctx bounds the dials and handshakes the background work makes and is
	// cancelled by Close, so that Close does not wait out DialTimeout for them;
	// nil (a client built without NewSentinelClient) means context.Background.
	// loopDone is closed when subscribeLoop, which runs the failover handling
	// inline, has returned: Close waits for it so that no Client is built or
	// kept after Close returns (celeris#1246); nil means there is none to wait
	// for.
	ctx      context.Context
	cancel   context.CancelFunc
	loopDone chan struct{}
	// closeDone is closed when the Close that won the race has finished, for
	// the Close calls that lost it to wait on; nil as loopDone.
	closeDone chan struct{}

	// downGrace is sentinelDownGrace as of construction; zero (a client built
	// without NewSentinelClient) means the default.
	downGrace time.Duration
}

type sentinelConn struct {
	addr   string
	client *Client
	subPS  *PubSub
}

// NewSentinelClient creates a Sentinel-managed client. It connects to the
// first responsive sentinel, discovers the master address, and dials the
// master. A background goroutine subscribes to +switch-master on sentinel
// connections for automatic failover handling.
//
// The query to each sentinel for the master address, and the dial of the master
// with its ROLE check, are each bound by [SentinelConfig].DialTimeout: a sentinel
// that accepts the connection and does not answer is given up after it and the
// next address is tried, so construction takes at most (N+1) x DialTimeout for N
// sentinels (15 s for two at the default 5 s), and a sentinel that is slower than
// DialTimeout to answer is skipped. When it fails, the error holds the error of
// every sentinel that was tried (see [errors.Join]); one that timed out satisfies
// errors.Is(err, context.DeadlineExceeded).
func NewSentinelClient(cfg SentinelConfig) (*SentinelClient, error) {
	if cfg.MasterName == "" {
		return nil, errors.New("celeris-redis: SentinelConfig.MasterName is required")
	}
	if len(cfg.SentinelAddrs) == 0 {
		return nil, errors.New("celeris-redis: SentinelConfig.SentinelAddrs requires at least one address")
	}
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	s := &SentinelClient{
		cfg:       cfg,
		closeCh:   make(chan struct{}),
		downGrace: sentinelDownGrace,
		loopDone:  make(chan struct{}),
		closeDone: make(chan struct{}),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	masterAddr, err := s.discoverMaster()
	if err != nil {
		s.cancel()
		return nil, fmt.Errorf("celeris-redis: sentinel master discovery failed: %w", err)
	}
	client, err := s.dialMaster(masterAddr)
	if err != nil {
		s.cancel()
		return nil, fmt.Errorf("celeris-redis: dial master %s failed: %w", masterAddr, err)
	}
	s.client = client
	go func() {
		defer close(s.loopDone)
		s.subscribeLoop()
	}()
	return s, nil
}

// baseCtx is the context the dials of the background work derive from.
func (s *SentinelClient) baseCtx() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// testHookClientBuilt, when set, runs in the background work of a SentinelClient
// right after it built a Client, which by then holds its reference to the
// event loop: kind is "sentinel" for the Client of a sentinel connection
// (subscribeLoop) and "master" for a master Client (dialMaster); ctx is the
// context the dial goes on with, cancelled by Close. A test blocks in it to hold
// a late Client open while it calls Close (celeris#1246). Nil in production.
var testHookClientBuilt atomic.Pointer[func(s *SentinelClient, kind string, ctx context.Context)]

// Close tears down the sentinel client and all sentinel connections. It
// returns once the background work (the sentinel subscription and a failover in
// progress) has returned too, so that no Client it was building is left open
// when Close returns: a Client built WithEngine of a server with no event loop
// of its own holds a reference to the driver's standalone loop, which it would
// otherwise keep for as long as it takes the work to notice (celeris#1246).
//
// Close cancels the dials in flight, so it returns as soon as the work has
// closed what it holds: at once for the sentinel subscription, and for a
// failover dial that is connecting or in the handshake of the new master. A
// failover dial that has finished the handshake and waits for the master's
// reply to ROLE ends only when DialTimeout does (5 s by default) if its Client
// is in direct mode, so Close can wait that long for it; with a mini-loop it
// ends at once. A Client is in direct mode, reading a plain net.Conn that
// honours the deadline of the dial and not its cancellation, when Engine is a
// server that runs AsyncHandlers (on any OS), or when its event-loop worker has
// no synchronous round trip: every Engine on darwin and windows, and on Linux a
// started epoll, io_uring or adaptive engine. With no Engine, or on Linux with
// the Engine of a server that is not started or runs on the std engine, without
// AsyncHandlers, the Client is not in direct mode. A Close that comes in while
// another runs waits for it to end, and a later one returns at once.
func (s *SentinelClient) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		if s.closeDone != nil {
			<-s.closeDone
		}
		return nil
	}
	if s.closeDone != nil {
		defer close(s.closeDone)
	}
	close(s.closeCh)
	if s.cancel != nil {
		s.cancel()
	}
	s.sentinelMu.Lock()
	for _, sc := range s.sentinelConns {
		if sc.subPS != nil {
			_ = sc.subPS.Close()
		}
		if sc.client != nil {
			_ = sc.client.Close()
		}
	}
	s.sentinelConns = nil
	s.sentinelMu.Unlock()

	s.mu.Lock()
	c := s.client
	s.client = nil
	s.mu.Unlock()
	var err error
	if c != nil {
		err = c.Close()
	}
	if s.loopDone != nil {
		// Holding no lock: the work takes sentinelMu and mu to close what it built.
		<-s.loopDone
	}
	return err
}

// getClient returns the current master client under read lock.
func (s *SentinelClient) getClient() (*Client, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	s.mu.RLock()
	c := s.client
	s.mu.RUnlock()
	if c == nil {
		return nil, ErrSentinelUnhealthy
	}
	return c, nil
}

// reroute decides what a delegated command does after the master Client c it
// ran on returned err. A failover installs the new master's Client and then
// closes c (handleSwitchMaster), so a command that took c just before finds
// c's pool closed (acquireRefused). Nothing was sent, so the command is retried
// once on the master the SentinelClient has now. reroute returns that Client,
// or nil and the error to return:
//   - err itself when it is not such a refusal;
//   - ErrClosed when the SentinelClient was closed meanwhile;
//   - ErrSentinelUnhealthy when the failover found no master to dial;
//   - the inner pool's own error (refusedCause) when c is still the master,
//     which an open SentinelClient does not reach (Close sets closed before it
//     closes c).
//
// So an open SentinelClient does not return ErrClosed for a Client it closed
// itself. It is out of line and called only on the error branch.
//
//go:noinline
func (s *SentinelClient) reroute(c *Client, err error) (*Client, error) {
	if !acquireRefused(err) {
		return nil, err
	}
	next, gerr := s.getClient()
	if gerr != nil {
		return nil, gerr
	}
	if next == c {
		return nil, refusedCause(err)
	}
	return next, nil
}

// settle is the error of a command retried after reroute. If another failover
// closed that master too, it is the inner pool's own error (refusedCause), not
// ErrClosed, while the SentinelClient is open. It is out of line and called
// only on the retry.
//
//go:noinline
func (s *SentinelClient) settle(err error) error {
	if err != nil && !s.closed.Load() && acquireRefused(err) {
		return refusedCause(err)
	}
	return err
}

// discoverMaster queries sentinels for the master address.
func (s *SentinelClient) discoverMaster() (string, error) {
	var errs []error
	for _, addr := range s.cfg.SentinelAddrs {
		masterAddr, err := s.queryMaster(addr)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		return masterAddr, nil
	}
	return "", fmt.Errorf("no responsive sentinel for master %q: %w", s.cfg.MasterName, errors.Join(errs...))
}

// withCtxErr makes a failure that came with the end of ctx recognizable as it: a
// direct-mode Client reports the deadline of its socket (os.ErrDeadlineExceeded),
// not the context's, and the socket's can fire a hair before the context's timer.
//
// A reply of the server (an error such as WRONGPASS or NOAUTH) is not a timeout,
// whenever ctx ended, and is returned as it is; so is a nil error.
func withCtxErr(ctx context.Context, err error) error {
	var rerr *RedisError
	if err == nil || errors.As(err, &rerr) {
		return err
	}
	if cerr := ctx.Err(); cerr != nil && !errors.Is(err, cerr) {
		return fmt.Errorf("%w: %w", cerr, err)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
	}
	return err
}

// queryMaster connects to a single sentinel and asks for the master address. The
// connect, the handshake and the reply together are bound by DialTimeout, and by
// the SentinelClient's lifecycle context: a sentinel that accepts the connection
// and never answers fails this query after DialTimeout and discoverMaster goes on
// to the next address, keeping the error of each (celeris#1248).
func (s *SentinelClient) queryMaster(sentinelAddr string) (string, error) {
	var opts []Option
	opts = append(opts, WithDialTimeout(s.cfg.DialTimeout))
	if s.cfg.SentinelPassword != "" {
		opts = append(opts, WithPassword(s.cfg.SentinelPassword))
	}
	if s.cfg.Engine != nil {
		opts = append(opts, WithEngine(s.cfg.Engine))
	}
	if s.cfg.SocketBusyPoll > 0 {
		opts = append(opts, WithSocketBusyPoll(s.cfg.SocketBusyPoll))
	}
	opts = append(opts, WithForceRESP2())
	c, err := NewClient(sentinelAddr, opts...)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()

	ctx, cancel := context.WithTimeout(s.baseCtx(), s.cfg.DialTimeout)
	defer cancel()
	v, err := c.Do(ctx, "SENTINEL", "get-master-addr-by-name", s.cfg.MasterName)
	if err != nil {
		return "", fmt.Errorf("sentinel %s: %w", sentinelAddr, withCtxErr(ctx, err))
	}
	if v.Type == protocol.TyNull {
		return "", fmt.Errorf("sentinel %s: master %q not found", sentinelAddr, s.cfg.MasterName)
	}
	if v.Type != protocol.TyArray || len(v.Array) < 2 {
		return "", fmt.Errorf("sentinel %s: unexpected reply type %s", sentinelAddr, v.Type)
	}
	host := string(v.Array[0].Str)
	port := string(v.Array[1].Str)
	return net.JoinHostPort(host, port), nil
}

// dialMaster creates a Client to the given master address, then verifies the
// connection is actually a master using the ROLE command.
func (s *SentinelClient) dialMaster(addr string) (*Client, error) {
	var opts []Option
	if s.cfg.Password != "" {
		opts = append(opts, WithPassword(s.cfg.Password))
	}
	if s.cfg.Username != "" {
		opts = append(opts, WithUsername(s.cfg.Username))
	}
	if s.cfg.DB != 0 {
		opts = append(opts, WithDB(s.cfg.DB))
	}
	if s.cfg.DialTimeout > 0 {
		opts = append(opts, WithDialTimeout(s.cfg.DialTimeout))
	}
	if s.cfg.ReadTimeout > 0 {
		opts = append(opts, WithReadTimeout(s.cfg.ReadTimeout))
	}
	if s.cfg.WriteTimeout > 0 {
		opts = append(opts, WithWriteTimeout(s.cfg.WriteTimeout))
	}
	if s.cfg.PoolSize > 0 {
		opts = append(opts, WithPoolSize(s.cfg.PoolSize))
	}
	if s.cfg.MaxIdlePerWorker > 0 {
		opts = append(opts, WithMaxIdlePerWorker(s.cfg.MaxIdlePerWorker))
	}
	if s.cfg.Engine != nil {
		opts = append(opts, WithEngine(s.cfg.Engine))
	}
	if s.cfg.SocketBusyPoll > 0 {
		opts = append(opts, WithSocketBusyPoll(s.cfg.SocketBusyPoll))
	}
	ctx, cancel := context.WithTimeout(s.baseCtx(), s.cfg.DialTimeout)
	defer cancel()
	c, err := NewClient(addr, opts...)
	if err != nil {
		return nil, err
	}
	if h := testHookClientBuilt.Load(); h != nil {
		(*h)(s, "master", ctx)
	}
	v, err := c.Do(ctx, "ROLE")
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("ROLE failed: %w", withCtxErr(ctx, err))
	}
	if v.Type != protocol.TyArray || len(v.Array) < 1 {
		_ = c.Close()
		return nil, fmt.Errorf("unexpected ROLE reply type %s", v.Type)
	}
	role := string(v.Array[0].Str)
	if role != "master" {
		_ = c.Close()
		return nil, fmt.Errorf("node %s has role %q, expected master", addr, role)
	}
	return c, nil
}

// subscribeLoop subscribes to +switch-master on sentinel connections and
// handles failovers. It reconnects to sentinels with backoff when they
// disconnect.
func (s *SentinelClient) subscribeLoop() {
	bo := async.NewBackoff(100*time.Millisecond, 10*time.Second)
	attempt := 0
	// start is the index of the SentinelAddrs entry connectSentinel tries
	// first: 0, and after a sentinel was given up the one after it, so that a
	// sentinel that accepts and hangs up does not take the subscription back
	// from the next address for ever (celeris#887 item 29).
	start := 0
	for {
		if s.closed.Load() {
			return
		}
		sc, err := s.connectSentinelFrom(start)
		if err != nil {
			delay := bo.Next(attempt)
			attempt++
			select {
			case <-time.After(delay):
			case <-s.closeCh:
				return
			}
			continue
		}
		bo.Reset()
		attempt = 0
		// Replace any stale entries — on a flappy sentinel the
		// previous sc's client is already closed (watchFailover
		// exits on read error and we fall back to reconnect),
		// and append-without-remove would grow sentinelConns
		// unboundedly across reconnects.
		// Cap the history to avoid unbounded growth under flappy
		// sentinels. Keep only the most recent entry and discard
		// the rest; watchFailover for the older ones has already
		// exited on read error (that's what triggered this
		// reconnect iteration).
		s.sentinelMu.Lock()
		if s.closed.Load() {
			// Close ran between the check at the top of the loop and here: its
			// list was already cleared, so it will never close sc. Whoever
			// takes a sentinel out of the list, or declines to put it there,
			// closes it (celeris#887 item 29).
			s.sentinelMu.Unlock()
			s.closeSentinel(sc)
			return
		}
		for _, old := range s.sentinelConns {
			// The PubSub first: its conn is checked out of the client's pool,
			// so closing the client does not stop its reconnect loop.
			if old != nil && old.subPS != nil {
				_ = old.subPS.Close()
			}
			if old != nil && old.client != nil {
				_ = old.client.Close()
			}
		}
		s.sentinelConns = append(s.sentinelConns[:0], sc)
		s.sentinelMu.Unlock()
		if s.watchFailover(sc) {
			start = s.sentinelIndex(sc.addr) + 1
		}
	}
}

// takeSentinel removes sc from sentinelConns and reports whether it was there.
// The caller that gets true owns sc's close.
func (s *SentinelClient) takeSentinel(sc *sentinelConn) bool {
	s.sentinelMu.Lock()
	defer s.sentinelMu.Unlock()
	for i, c := range s.sentinelConns {
		if c == sc {
			s.sentinelConns = append(s.sentinelConns[:i], s.sentinelConns[i+1:]...)
			return true
		}
	}
	return false
}

// closeSentinel closes sc's PubSub and then its client: the PubSub's conn is
// checked out of the client's pool, so closing the client alone does not stop
// its reconnect loop.
func (s *SentinelClient) closeSentinel(sc *sentinelConn) {
	if sc.subPS != nil {
		_ = sc.subPS.Close()
	}
	if sc.client != nil {
		_ = sc.client.Close()
	}
}

// sentinelIndex is the index of addr in SentinelAddrs, or -1.
func (s *SentinelClient) sentinelIndex(addr string) int {
	for i, a := range s.cfg.SentinelAddrs {
		if a == addr {
			return i
		}
	}
	return -1
}

// connectSentinel connects to the first responsive sentinel and subscribes to
// the +switch-master channel.
func (s *SentinelClient) connectSentinel() (*sentinelConn, error) {
	return s.connectSentinelFrom(0)
}

// connectSentinelFrom is connectSentinel trying the addresses of
// SentinelAddrs in order from index start, wrapping around once.
func (s *SentinelClient) connectSentinelFrom(start int) (*sentinelConn, error) {
	n := len(s.cfg.SentinelAddrs)
	for k := 0; k < n; k++ {
		// No Client for a closed SentinelClient: Close waits for this call. (The
		// cancel already fails the dials that follow; this saves building them.)
		if s.closed.Load() {
			break
		}
		addr := s.cfg.SentinelAddrs[((start+k)%n+n)%n]
		var opts []Option
		opts = append(opts, WithDialTimeout(s.cfg.DialTimeout))
		if s.cfg.SentinelPassword != "" {
			opts = append(opts, WithPassword(s.cfg.SentinelPassword))
		}
		if s.cfg.Engine != nil {
			opts = append(opts, WithEngine(s.cfg.Engine))
		}
		if s.cfg.SocketBusyPoll > 0 {
			opts = append(opts, WithSocketBusyPoll(s.cfg.SocketBusyPoll))
		}
		opts = append(opts, WithForceRESP2())
		ctx, cancel := context.WithTimeout(s.baseCtx(), s.cfg.DialTimeout)
		c, err := NewClient(addr, opts...)
		if err != nil {
			cancel()
			continue
		}
		if h := testHookClientBuilt.Load(); h != nil {
			(*h)(s, "sentinel", ctx)
		}
		// Not Client.Subscribe: its constructor keeps the PubSub when the
		// first SUBSCRIBE finds the conn down (ErrPubSubConnDown, the reconnect
		// replays it). For a sentinel that is wrong: the reconnect would retry
		// this one address for ever while watchFailover waits, and no check
		// of the conn after the call can tell a conn that is down but not yet
		// marked closed (the loop forgot the descriptor, ErrUnknownFD) from a
		// live one. So the first SUBSCRIBE is made here and its own error
		// decides: any error, ErrPubSubConnDown included, skips this sentinel
		// as on main (celeris#887 item 12).
		ps, err := c.newPubSub(ctx)
		if err == nil {
			if err = ps.Subscribe(ctx, "+switch-master"); err != nil {
				_ = ps.Close()
			}
		}
		cancel()
		if err != nil {
			_ = c.Close()
			continue
		}
		return &sentinelConn{addr: addr, client: c, subPS: ps}, nil
	}
	return nil, errors.New("no responsive sentinel")
}

// watchFailover reads +switch-master messages and triggers a master swap. It
// returns true when it gave the sentinel up: the sentinel's PubSub reconnects
// to the same address for ever, so a sentinel that went away would otherwise
// keep the subscription and the failovers of the other sentinels would never
// be heard. The sentinel is given up once its PubSub has been without a
// reliable conn for sentinelDownGrace (PubSub.downFor: gone, or accepting and
// hanging up again and again); the PubSub and the client are closed, and
// subscribeLoop moves on to the next address of SentinelAddrs. It returns
// false when the SentinelClient is closed.
func (s *SentinelClient) watchFailover(sc *sentinelConn) (gaveUp bool) {
	ch := sc.subPS.Channel()
	grace := s.downGrace
	if grace <= 0 {
		grace = 5 * time.Second
	}
	tick := time.NewTicker(max(grace/4, 5*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				return !s.closed.Load()
			}
			if msg == nil {
				continue
			}
			// +switch-master payload: "mymaster old-ip old-port new-ip new-port"
			s.handleSwitchMaster(msg.Payload)
		case <-tick.C:
			if sc.subPS.downFor() >= grace {
				// Whoever takes sc out of sentinelConns closes it: if
				// SentinelClient.Close got there first it has closed (or is
				// closing, under sentinelMu) this very client, and a second
				// close would race it.
				if s.takeSentinel(sc) {
					s.closeSentinel(sc)
				}
				return !s.closed.Load()
			}
		case <-s.closeCh:
			return false
		}
	}
}

// ErrSentinelUnhealthy is returned by commands when the sentinel client
// failed to connect to the new master after a failover and is in an
// unhealthy state.
var ErrSentinelUnhealthy = errors.New("celeris-redis: sentinel client unhealthy, failover dial failed")

// handleSwitchMaster parses the sentinel notification and swaps the master client.
// On dial failure, it retries 3 times with exponential backoff. If all retries
// fail, the client is marked unhealthy and returns errors until the next
// successful +switch-master.
//
// It is called only from watchFailover, which subscribeLoop runs inline, so the
// notifications are handled one at a time in the order they were delivered: a
// slow dial of an older failover cannot install its client after a newer one (the
// ordering problem of celeris#1219 does not exist on this path).
func (s *SentinelClient) handleSwitchMaster(payload string) {
	// watchFailover's select between a queued message and closeCh picks at
	// random, so this can run after Close: make no dial for a closed client.
	if s.closed.Load() {
		return
	}
	// Format: "<master-name> <old-ip> <old-port> <new-ip> <new-port>"
	parts := splitFields(payload)
	if len(parts) < 5 {
		return
	}
	if parts[0] != s.cfg.MasterName {
		return
	}
	newAddr := net.JoinHostPort(parts[3], parts[4])

	bo := async.NewBackoff(sentinelSwitchBackoffBase, 2*time.Second)
	const maxRetries = 3
	var newClient *Client
	var lastErr error
	for attempt := range maxRetries {
		var err error
		newClient, err = s.dialMaster(newAddr)
		if err == nil {
			break
		}
		lastErr = err
		newClient = nil
		if attempt < maxRetries-1 {
			delay := bo.Next(attempt)
			select {
			case <-time.After(delay):
			case <-s.closeCh:
				return
			}
			// closeCh wins a tie with the timer: select picks at random when
			// both are ready, and another dial would connect to the master
			// after Close.
			if s.closed.Load() {
				return
			}
		}
	}

	s.mu.Lock()
	// Close sets closed before it takes s.mu to clear s.client, and a dial
	// runs under its own timeout, not closeCh, so a Close can land while
	// dialMaster is in flight. Nothing closes a client installed after it.
	if s.closed.Load() {
		s.mu.Unlock()
		if newClient != nil {
			_ = newClient.Close()
		}
		return
	}
	old := s.client
	if newClient != nil {
		s.client = newClient
	} else {
		// Mark unhealthy: nil out client so subsequent commands fail with
		// a clear error instead of silently using the old (now-replica) conn.
		s.client = nil
		_ = lastErr // recorded for diagnostics; callers get ErrSentinelUnhealthy
	}
	s.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// splitFields splits a string on whitespace.
func splitFields(s string) []string {
	var fields []string
	start := -1
	for i, c := range s {
		if c == ' ' || c == '\t' {
			if start >= 0 {
				fields = append(fields, s[start:i])
				start = -1
			}
		} else {
			if start < 0 {
				start = i
			}
		}
	}
	if start >= 0 {
		fields = append(fields, s[start:])
	}
	return fields
}

// ---------- Delegated Client methods ----------

func (s *SentinelClient) Ping(ctx context.Context) error {
	c, err := s.getClient()
	if err != nil {
		return err
	}
	err = c.Ping(ctx)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			err = s.settle(c.Ping(ctx))
		}
	}
	return err
}

func (s *SentinelClient) Get(ctx context.Context, key string) (string, error) {
	c, err := s.getClient()
	if err != nil {
		return "", err
	}
	v, err := c.Get(ctx, key)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.Get(ctx, key)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) GetBytes(ctx context.Context, key string) ([]byte, error) {
	c, err := s.getClient()
	if err != nil {
		return nil, err
	}
	v, err := c.GetBytes(ctx, key)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.GetBytes(ctx, key)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) Set(ctx context.Context, key string, value any, expiration time.Duration) error {
	c, err := s.getClient()
	if err != nil {
		return err
	}
	err = c.Set(ctx, key, value, expiration)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			err = s.settle(c.Set(ctx, key, value, expiration))
		}
	}
	return err
}

func (s *SentinelClient) SetNX(ctx context.Context, key string, value any, expiration time.Duration) (bool, error) {
	c, err := s.getClient()
	if err != nil {
		return false, err
	}
	v, err := c.SetNX(ctx, key, value, expiration)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.SetNX(ctx, key, value, expiration)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) Del(ctx context.Context, keys ...string) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.Del(ctx, keys...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.Del(ctx, keys...)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) Exists(ctx context.Context, keys ...string) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.Exists(ctx, keys...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.Exists(ctx, keys...)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) Incr(ctx context.Context, key string) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.Incr(ctx, key)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.Incr(ctx, key)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) Decr(ctx context.Context, key string) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.Decr(ctx, key)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.Decr(ctx, key)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) Expire(ctx context.Context, key string, expiration time.Duration) (bool, error) {
	c, err := s.getClient()
	if err != nil {
		return false, err
	}
	v, err := c.Expire(ctx, key, expiration)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.Expire(ctx, key, expiration)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) TTL(ctx context.Context, key string) (time.Duration, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.TTL(ctx, key)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.TTL(ctx, key)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) MGet(ctx context.Context, keys ...string) ([]string, error) {
	c, err := s.getClient()
	if err != nil {
		return nil, err
	}
	v, err := c.MGet(ctx, keys...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.MGet(ctx, keys...)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) MSet(ctx context.Context, pairs ...any) error {
	c, err := s.getClient()
	if err != nil {
		return err
	}
	err = c.MSet(ctx, pairs...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			err = s.settle(c.MSet(ctx, pairs...))
		}
	}
	return err
}

func (s *SentinelClient) HGet(ctx context.Context, key, field string) (string, error) {
	c, err := s.getClient()
	if err != nil {
		return "", err
	}
	v, err := c.HGet(ctx, key, field)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.HGet(ctx, key, field)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) HSet(ctx context.Context, key string, values ...any) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.HSet(ctx, key, values...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.HSet(ctx, key, values...)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) HDel(ctx context.Context, key string, fields ...string) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.HDel(ctx, key, fields...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.HDel(ctx, key, fields...)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	c, err := s.getClient()
	if err != nil {
		return nil, err
	}
	v, err := c.HGetAll(ctx, key)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.HGetAll(ctx, key)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) LPush(ctx context.Context, key string, values ...any) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.LPush(ctx, key, values...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.LPush(ctx, key, values...)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) RPush(ctx context.Context, key string, values ...any) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.RPush(ctx, key, values...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.RPush(ctx, key, values...)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) LPop(ctx context.Context, key string) (string, error) {
	c, err := s.getClient()
	if err != nil {
		return "", err
	}
	v, err := c.LPop(ctx, key)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.LPop(ctx, key)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) RPop(ctx context.Context, key string) (string, error) {
	c, err := s.getClient()
	if err != nil {
		return "", err
	}
	v, err := c.RPop(ctx, key)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.RPop(ctx, key)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) LRange(ctx context.Context, key string, start, stop int64) ([]string, error) {
	c, err := s.getClient()
	if err != nil {
		return nil, err
	}
	v, err := c.LRange(ctx, key, start, stop)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.LRange(ctx, key, start, stop)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) SAdd(ctx context.Context, key string, members ...any) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.SAdd(ctx, key, members...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.SAdd(ctx, key, members...)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) SMembers(ctx context.Context, key string) ([]string, error) {
	c, err := s.getClient()
	if err != nil {
		return nil, err
	}
	v, err := c.SMembers(ctx, key)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.SMembers(ctx, key)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) ZAdd(ctx context.Context, key string, members ...Z) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.ZAdd(ctx, key, members...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.ZAdd(ctx, key, members...)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) ZRange(ctx context.Context, key string, start, stop int64) ([]string, error) {
	c, err := s.getClient()
	if err != nil {
		return nil, err
	}
	v, err := c.ZRange(ctx, key, start, stop)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.ZRange(ctx, key, start, stop)
			err = s.settle(err)
		}
	}
	return v, err
}

func (s *SentinelClient) Publish(ctx context.Context, channel, message string) (int64, error) {
	c, err := s.getClient()
	if err != nil {
		return 0, err
	}
	v, err := c.Publish(ctx, channel, message)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.Publish(ctx, channel, message)
			err = s.settle(err)
		}
	}
	return v, err
}

// Subscribe is [Client.Subscribe] on the current master: it returns the
// PubSub with a nil error when the conn is found down on the first SUBSCRIBE,
// and the reconnect replays the channels. The reconnect dials the master the
// SentinelClient has at that moment, so after a failover the PubSub follows the
// new master instead of retrying the old one, once its conn to the old master
// has dropped (a conn that stays up, on a loop shared with another Client that is
// still open or on that of a started server that runs its own event loop, is
// not moved). When the SentinelClient is
// closed, a PubSub whose conn is down (or goes down afterwards) gives up:
// Channel() is closed.
func (s *SentinelClient) Subscribe(ctx context.Context, channels ...string) (*PubSub, error) {
	c, err := s.getClient()
	if err != nil {
		return nil, err
	}
	ps, err := c.newPubSubRouted(ctx, sentinelPubSubRoute{s})
	if err != nil {
		if c, err = s.reroute(c, err); c == nil {
			return nil, err
		}
		if ps, err = c.newPubSubRouted(ctx, sentinelPubSubRoute{s}); err != nil {
			return nil, s.settle(err)
		}
	}
	if len(channels) == 0 {
		return ps, nil
	}
	return ps.firstControl(ps.Subscribe(ctx, channels...))
}

func (s *SentinelClient) Do(ctx context.Context, args ...any) (*Value, error) {
	c, err := s.getClient()
	if err != nil {
		return nil, err
	}
	v, err := c.Do(ctx, args...)
	if err != nil {
		if c, err = s.reroute(c, err); c != nil {
			v, err = c.Do(ctx, args...)
			err = s.settle(err)
		}
	}
	return v, err
}

// Pipeline returns a Pipeline on the current master's Client. The Pipeline
// belongs to that one node: an error from it that matches ErrClosed means
// that node's client was closed (a failover moved the master), not the
// SentinelClient you hold; take a new Pipeline.
func (s *SentinelClient) Pipeline() *Pipeline {
	s.mu.RLock()
	c := s.client
	s.mu.RUnlock()
	if c == nil {
		return nil
	}
	return c.Pipeline()
}

func (s *SentinelClient) Stats() PoolStats {
	s.mu.RLock()
	c := s.client
	s.mu.RUnlock()
	if c == nil {
		return PoolStats{}
	}
	return c.Stats()
}
