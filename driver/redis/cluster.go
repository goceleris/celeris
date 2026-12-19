package redis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris/internal/driver/redis/protocol"
)

// readOnlyCommands is the set of Redis commands that are safe to route to
// replica nodes when ReadOnly or RouteByLatency is enabled.
var readOnlyCommands = map[string]bool{
	"GET": true, "MGET": true, "EXISTS": true, "TYPE": true,
	"TTL": true, "PTTL": true, "STRLEN": true, "GETRANGE": true,
	"HGET": true, "HGETALL": true, "HKEYS": true, "HVALS": true,
	"HEXISTS": true, "HLEN": true, "HMGET": true,
	"LRANGE": true, "LLEN": true, "LINDEX": true,
	"SMEMBERS": true, "SISMEMBER": true, "SCARD": true,
	"SUNION": true, "SINTER": true, "SDIFF": true,
	"ZRANGE": true, "ZRANGEBYSCORE": true, "ZSCORE": true,
	"ZCARD": true, "ZCOUNT": true, "ZRANK": true, "ZREVRANGE": true,
	"SCAN": true, "HSCAN": true, "SSCAN": true, "ZSCAN": true,
	"DBSIZE": true, "RANDOMKEY": true,
}

// isReadOnlyCommand returns true if cmd (upper-cased) is safe for replicas.
func isReadOnlyCommand(cmd string) bool {
	return readOnlyCommands[strings.ToUpper(cmd)]
}

// ClusterConfig configures a Redis Cluster client.
type ClusterConfig struct {
	// Addrs is the list of seed node addresses in "host:port" form. At least
	// one is required; the client discovers the rest via CLUSTER SLOTS.
	Addrs []string
	// Password is the AUTH credential for cluster nodes.
	Password string
	// Username is the ACL user (Redis 6+).
	Username string

	PoolSize int
	// MaxIdlePerWorker bounds each worker's idle list on every node's client
	// ([Config].MaxIdlePerWorker). Zero or a negative value leaves the
	// default: unlike [WithMaxIdlePerWorker], a negative value here does not
	// lift the cap.
	MaxIdlePerWorker int
	// DialTimeout bounds each new node connection's TCP connect and, separately,
	// its handshake; default 5s. See [Config].DialTimeout.
	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	// MaxRedirects is the maximum number of MOVED/ASK redirects before an
	// error is returned. Default: 3.
	MaxRedirects int
	// RouteByLatency, when true, sends reads to the lowest-latency node.
	// Not implemented; reserved for future use.
	RouteByLatency bool
	// ReadOnly, when true, allows reads from replica nodes.
	// Not implemented; reserved for future use.
	ReadOnly bool

	Engine ServerProvider
	// SocketBusyPoll is forwarded to each node client: see [Config].SocketBusyPoll.
	SocketBusyPoll time.Duration
}

// ErrClusterMaxRedirects is returned when the maximum number of MOVED/ASK
// redirects has been exhausted.
var ErrClusterMaxRedirects = errors.New("celeris-redis: cluster max redirects exceeded")

// ClusterClient is a Redis Cluster client. It maintains a slot-to-node mapping,
// routes commands by key hash slot, and handles MOVED/ASK redirects
// transparently. Each cluster node gets its own Client with its own pool.
//
// # Errors from a lost primary
//
// An error from a write does not prove that the write was not applied (see
// "Errors from writes" in the package documentation). A keyed command whose
// error is not a server reply (a -MOVED or -ASK redirect is followed as
// before) is run again on another node only when that error proves that the
// command was never sent:
//
//   - Run again on the primary that now owns the slot: a refusal before the
//     write (a topology refresh closed the node's Client under the command)
//     and a failed dial of a new connection to the node (the TCP connect or
//     the handshake that follows it). After a failed dial the node is marked
//     failing and the slot map is read again first.
//   - Returned to the caller: any other error that is not a server reply, such
//     as a connection closed or a timeout after the command was written. The
//     primary may have applied the command, so running Incr, Decr or another
//     non-idempotent command again could apply it twice. The node is marked
//     failing and the slot map is read again before the error is returned, so
//     the next command goes to the primary that now owns the slot. Reads are
//     handled by the same rule, except as below.
//
// The one exception is for reads, with [ClusterConfig].ReadOnly or
// [ClusterConfig].RouteByLatency set: a read-only command that fails with an
// error that is not a server reply, on a node that is not a primary when the
// error comes back, is run once more on the slot's primary. That node is a
// replica the read was routed to, or a lost primary that a topology read
// meanwhile listed as a replica. A write is never run again after such an
// error: it is returned.
type ClusterClient struct {
	cfg ClusterConfig

	mu    sync.RWMutex
	nodes map[string]*clusterNode // addr -> node
	// topoApplied is the registration number of the read whose table is in
	// slots (guarded by mu; see applyTopology).
	topoApplied uint64
	slots       [16384]*clusterNode   // slot -> primary node
	replicas    [16384][]*clusterNode // slot -> replica nodes

	replicaIdx atomic.Uint64 // round-robin counter for replica selection

	// refMu guards refLast, the latest topology refresh that started (see
	// refreshTopologySince).
	refMu   sync.Mutex
	refLast *topoRefresh
	// refSeq counts the topology reads that have started (guarded by refMu).
	refSeq uint64
	// refDone is the highest sequence number of a read that has ended without
	// being cut short by its caller's context (guarded by refMu).
	refDone uint64
	// refMoved is, per slot, the last -MOVED the command path read the topology
	// for; refLost, per node address, the last lost primary (see eventMarkLocked).
	// refMoved is a table of 16384 entries (384 KiB), allocated by the first
	// -MOVED: a client that never meets one pays a pointer, not the table.
	// Guarded by refMu.
	refMoved *[16384]topoEvent
	refLost  map[string]*topoEvent

	closeCh chan struct{}
	closed  atomic.Bool
	// beforeLostPrimaryCheck is a test seam: nil outside tests (see doWithRetryCmd).
	beforeLostPrimaryCheck func()
}

// NewClusterClient creates a Redis Cluster client. It connects to the seed
// nodes, fetches the cluster topology via CLUSTER SLOTS, and populates the
// slot map. A background goroutine refreshes the topology periodically.
func NewClusterClient(cfg ClusterConfig) (*ClusterClient, error) {
	if len(cfg.Addrs) == 0 {
		return nil, errors.New("celeris-redis: ClusterConfig.Addrs requires at least one address")
	}
	if cfg.MaxRedirects <= 0 {
		cfg.MaxRedirects = 3
	}
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	c := &ClusterClient{
		cfg:     cfg,
		nodes:   make(map[string]*clusterNode),
		closeCh: make(chan struct{}),
	}
	if err := c.initNodes(); err != nil {
		return nil, fmt.Errorf("celeris-redis: cluster init failed: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.DialTimeout)
	err := c.refreshTopology(ctx)
	cancel()
	if err != nil {
		c.closeNodes()
		return nil, fmt.Errorf("celeris-redis: CLUSTER SLOTS failed: %w", err)
	}
	go c.refreshLoop()
	return c, nil
}

// Close tears down all node clients and stops the background refresh.
func (c *ClusterClient) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(c.closeCh)
	c.closeNodes()
	return nil
}

// closeNodes closes all node clients.
func (c *ClusterClient) closeNodes() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.nodes {
		_ = n.Close()
	}
	c.nodes = nil
}

// initNodes dials the seed addresses and creates initial node clients. An
// address listed more than once gets one node: nodes is keyed by address, so a
// Client built for the repeat would replace the first in the map and nothing
// would ever close the first.
func (c *ClusterClient) initNodes() error {
	for _, addr := range c.cfg.Addrs {
		if _, dup := c.nodes[addr]; dup {
			continue
		}
		client, err := c.dialNode(addr)
		if err != nil {
			continue
		}
		c.nodes[addr] = &clusterNode{
			addr:    addr,
			client:  client,
			primary: true,
		}
	}
	if len(c.nodes) == 0 {
		return errors.New("could not connect to any seed node")
	}
	return nil
}

// dialNode creates a single-node Client for the given address.
func (c *ClusterClient) dialNode(addr string) (*Client, error) {
	return NewClient(addr, c.nodeOpts()...)
}

// nodeOpts returns the common Option slice derived from ClusterConfig.
func (c *ClusterClient) nodeOpts() []Option {
	var opts []Option
	if c.cfg.Password != "" {
		opts = append(opts, WithPassword(c.cfg.Password))
	}
	if c.cfg.Username != "" {
		opts = append(opts, WithUsername(c.cfg.Username))
	}
	if c.cfg.DialTimeout > 0 {
		opts = append(opts, WithDialTimeout(c.cfg.DialTimeout))
	}
	if c.cfg.ReadTimeout > 0 {
		opts = append(opts, WithReadTimeout(c.cfg.ReadTimeout))
	}
	if c.cfg.WriteTimeout > 0 {
		opts = append(opts, WithWriteTimeout(c.cfg.WriteTimeout))
	}
	if c.cfg.PoolSize > 0 {
		opts = append(opts, WithPoolSize(c.cfg.PoolSize))
	}
	if c.cfg.MaxIdlePerWorker > 0 {
		opts = append(opts, WithMaxIdlePerWorker(c.cfg.MaxIdlePerWorker))
	}
	if c.cfg.Engine != nil {
		opts = append(opts, WithEngine(c.cfg.Engine))
	}
	if c.cfg.SocketBusyPoll > 0 {
		opts = append(opts, WithSocketBusyPoll(c.cfg.SocketBusyPoll))
	}
	return opts
}

// dialReplicaNode creates a Client for a replica and sends the READONLY
// command so the replica accepts read queries. If READONLY fails the client
// is closed and the error is returned.
func (c *ClusterClient) dialReplicaNode(addr string) (*Client, error) {
	client, err := NewClient(addr, c.nodeOpts()...)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.DialTimeout)
	defer cancel()
	if _, err := client.Do(ctx, "READONLY"); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("celeris-redis: READONLY handshake on %s: %w", addr, err)
	}
	return client, nil
}

// getOrCreateNode returns the node for addr, creating it if absent. Nodes
// created through this path are marked as primaries.
func (c *ClusterClient) getOrCreateNode(addr string) (*clusterNode, error) {
	return c.getOrCreateNodeAs(addr, true)
}

// getOrCreateNodeAs returns the node for addr, creating it if absent. When
// isPrimary is false and ReadOnly or RouteByLatency is enabled the READONLY
// handshake is performed on the new connection.
func (c *ClusterClient) getOrCreateNodeAs(addr string, isPrimary bool) (*clusterNode, error) {
	c.mu.RLock()
	n, ok := c.nodes[addr]
	c.mu.RUnlock()
	if ok {
		return n, nil
	}
	if c.closed.Load() {
		return nil, ErrClosed
	}
	var (
		client *Client
		err    error
	)
	if !isPrimary && (c.cfg.ReadOnly || c.cfg.RouteByLatency) {
		client, err = c.dialReplicaNode(addr)
	} else {
		client, err = c.dialNode(addr)
	}
	if err != nil {
		return nil, err
	}
	return c.installNode(&clusterNode{addr: addr, client: client, primary: isPrimary})
}

// installNode stores a node a redirect just dialled and returns the node to
// use. If the address was stored meanwhile it returns that one, and if Close ran
// while the node dialled (closeNodes left c.nodes nil, and a write into it is a
// panic) it returns ErrClosed; in both cases n's client is closed.
func (c *ClusterClient) installNode(n *clusterNode) (*clusterNode, error) {
	c.mu.Lock()
	if c.nodes == nil {
		c.mu.Unlock()
		_ = n.client.Close()
		return nil, ErrClosed
	}
	if existing, ok := c.nodes[n.addr]; ok {
		c.mu.Unlock()
		_ = n.client.Close()
		return existing, nil
	}
	c.nodes[n.addr] = n
	c.mu.Unlock()
	return n, nil
}

// route returns the cluster node owning the given slot. For write commands
// (or when neither ReadOnly nor RouteByLatency is enabled), the primary is
// always returned.
func (c *ClusterClient) route(slot uint16) *clusterNode {
	c.mu.RLock()
	n := c.slots[slot]
	c.mu.RUnlock()
	return n
}

// isPrimary reports whether n is a primary. A topology read sets the flag under
// c.mu (applyTopology), so it is read under c.mu too.
func (c *ClusterClient) isPrimary(n *clusterNode) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return n.primary
}

// routeForCmd picks the target node for a command+slot combination, respecting
// ReadOnly and RouteByLatency settings.
func (c *ClusterClient) routeForCmd(slot uint16, cmd string) *clusterNode {
	isRead := isReadOnlyCommand(cmd)

	c.mu.RLock()
	primary := c.slots[slot]
	reps := c.replicas[slot]
	c.mu.RUnlock()

	if !isRead || len(reps) == 0 {
		return primary
	}

	if c.cfg.RouteByLatency {
		return c.lowestLatencyNode(primary, reps)
	}

	if c.cfg.ReadOnly {
		idx := c.replicaIdx.Add(1)
		return reps[idx%uint64(len(reps))]
	}

	return primary
}

// lowestLatencyNode returns the node (primary or replica) with the lowest
// measured latency for the given slot.
func (c *ClusterClient) lowestLatencyNode(primary *clusterNode, reps []*clusterNode) *clusterNode {
	best := primary
	bestLat := primary.latency.Load()
	if bestLat == 0 {
		bestLat = math.MaxInt64
	}
	for _, r := range reps {
		lat := r.latency.Load()
		if lat == 0 {
			continue
		}
		if lat < bestLat {
			bestLat = lat
			best = r
		}
	}
	return best
}

// anyNode returns any live node, preferring non-failing nodes.
func (c *ClusterClient) anyNode() *clusterNode {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, n := range c.nodes {
		if !n.failing.Load() {
			return n
		}
	}
	for _, n := range c.nodes {
		return n
	}
	return nil
}

// topoMark is a position in the sequence of topology reads of a ClusterClient:
// the number of reads that had started when it was taken. A caller takes one at
// the moment its reason to look arose (topoMark), and may share a read whose
// sequence number is greater: that read started after the reason, by the
// order in which reads are registered under refMu. No clock is involved, so the
// rule is the same on a clock too coarse to tell two instants apart (Windows).
type topoMark uint64

// topoRefresh is one topology refresh: its sequence number (the order in which
// reads started) and, once done is closed, how it ended.
type topoRefresh struct {
	seq  uint64
	done chan struct{}
	err  error
	// cut is set when it failed while its own caller's context had ended.
	cut bool
}

// joinable reports whether a caller that needs a table read after its own
// trigger may use the outcome of f: f started after that moment (checked by the
// caller, by sequence number) and either runs, or ended with a table or with a node's failure. A
// refresh that ended because its own caller's context ended says nothing.
// The caller holds refMu.
func (f *topoRefresh) joinable() bool {
	select {
	case <-f.done:
		return !f.cut
	default:
		return true
	}
}

// topoEvent is a reason to read the topology that several commands can share: a
// slot that moved to to (-MOVED), a node that was lost. mark is the position in the
// sequence of reads when the first command that saw it received its reply.
type topoEvent struct {
	to   string
	mark topoMark
	set  bool
}

// maxLostEvents is the size past which a new lost-primary event drops the resolved
// ones (the nodes of a cluster are few; this only bounds a pathological churn of
// addresses).
const maxLostEvents = 256

// eventMarkLocked returns the mark for a command that received a reply that is the event
// ev (to is what the reply named, "" if nothing). The command path cannot take a
// plain topoMark: each command takes it as its own reply arrives, and registers its
// read right after, so the next command's mark is already past that read and
// nothing is shared (celeris#1214; the PubSub reroute of #1203 has a backoff sleep
// between its trigger and its read, so its marks all come first).
//
// The first command to see the event takes the mark now. Another that sees the
// same event (same slot or node, same to) while it is unresolved takes the same
// mark: a read registered after the first reply was sent after the event happened,
// so it is as fresh for the second command as one registered after its own reply.
// An event is resolved when a read registered after its mark has ended without
// being cut short (refDone > mark; a read cut short by its caller's context says
// nothing, and counting it would only cost an extra read): the next reply for the
// slot is then a new event and takes a new mark, however long after. A reply for
// the same slot that names a different to replaces the event (the slot moved
// again), and so takes a new mark; so does a reply for another slot, whatever it
// names: events are per slot, two slots moved to the same node do not share.
//
// The remaining hole: a slot that moves away and comes back to the same node
// between a reply and the end of the first read registered after it. The command
// that gets the second reply is then given a read that may predate its move; it
// finds the old table, and its next -MOVED (the event is resolved by then) takes a
// new mark. The redirect itself always goes to the address of the reply.
func (c *ClusterClient) eventMarkLocked(ev *topoEvent, to string) topoMark {
	if ev.set && ev.to == to && !c.resolvedLocked(ev.mark) {
		return ev.mark
	}
	mark := topoMark(c.refSeq)
	*ev = topoEvent{to: to, mark: mark, set: true}
	return mark
}

// resolvedLocked reports whether a read registered after mark has ended with a
// table or a node's failure (not cut short by its caller). The caller holds refMu.
func (c *ClusterClient) resolvedLocked(mark topoMark) bool {
	return c.refDone > uint64(mark)
}

// movedMark is the mark for a command that received -MOVED for slot to addr.
func (c *ClusterClient) movedMark(slot uint16, addr string) topoMark {
	c.refMu.Lock()
	defer c.refMu.Unlock()
	if c.refMoved == nil {
		c.refMoved = new([16384]topoEvent)
	}
	return c.eventMarkLocked(&c.refMoved[slot], addr)
}

// lostMark is the mark for a command that lost the primary at addr (a network
// error): every command that lost it shares the read that follows.
func (c *ClusterClient) lostMark(addr string) topoMark {
	c.refMu.Lock()
	defer c.refMu.Unlock()
	if c.refLost == nil {
		c.refLost = make(map[string]*topoEvent)
	}
	ev := c.refLost[addr]
	if ev == nil {
		if len(c.refLost) >= maxLostEvents {
			for k, e := range c.refLost {
				if c.resolvedLocked(e.mark) {
					delete(c.refLost, k)
				}
			}
		}
		ev = new(topoEvent)
		c.refLost[addr] = ev
	}
	return c.eventMarkLocked(ev, "")
}

// refreshTopology queries CLUSTER SLOTS on any live node and rebuilds the
// slot-to-node mapping, including replica nodes and per-node latency. It always
// reads the table; refreshTopologySince is the variant that may share a read.
func (c *ClusterClient) refreshTopology(ctx context.Context) error {
	c.refMu.Lock()
	f := c.newRefreshLocked()
	c.refMu.Unlock()
	return c.runRefresh(ctx, f)
}

// newRefreshLocked registers a topology read that is about to start: it takes the
// next sequence number and becomes the latest read. The caller holds refMu.
func (c *ClusterClient) newRefreshLocked() *topoRefresh {
	c.refSeq++
	f := &topoRefresh{seq: c.refSeq, done: make(chan struct{})}
	c.refLast = f
	return f
}

// topoMark returns the position now in the sequence of topology reads: the
// reads that start from here on are the ones that started after the caller's
// reason to look.
func (c *ClusterClient) topoMark() topoMark {
	c.refMu.Lock()
	defer c.refMu.Unlock()
	return topoMark(c.refSeq)
}

// refreshTopologySince is refreshTopology for a caller that needs a table read
// that started after mark (taken by topoMark at the moment its reason to look
// arose): it uses the latest read if that started after mark, running or done,
// instead of sending its own CLUSTER SLOTS. N PubSubs hit by one slot move, or
// retrying the same outage, then cost one CLUSTER SLOTS per window in which none
// of their triggers is newer than the last read, not N (celeris#1203). A read
// that began before mark is never used: its reply may predate the event. The
// check and the registration of a new read are one step under refMu, so callers
// that arrive together start one. "After" is the order of registration under
// refMu, not a timestamp, so it holds on any clock.
func (c *ClusterClient) refreshTopologySince(ctx context.Context, mark topoMark) error {
	for {
		c.refMu.Lock()
		f := c.refLast
		if f == nil || f.seq <= uint64(mark) || !f.joinable() {
			f = c.newRefreshLocked()
			c.refMu.Unlock()
			return c.runRefresh(ctx, f)
		}
		c.refMu.Unlock()
		select {
		case <-f.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if ctx.Err() == nil && f.cut {
			continue // the one we joined was cut short by its own caller: read again
		}
		return f.err
	}
}

// runRefresh reads the table on behalf of f and publishes the outcome.
func (c *ClusterClient) runRefresh(ctx context.Context, f *topoRefresh) error {
	// Closed on a panic too, so joiners are not left waiting for a read that
	// will never end (the panic goes on to the caller).
	defer close(f.done)
	f.err = c.readTopology(ctx, f.seq)
	f.cut = f.err != nil && ctx.Err() != nil
	if !f.cut {
		c.refMu.Lock()
		c.refDone = max(c.refDone, f.seq)
		c.refMu.Unlock()
	}
	return f.err
}

// topologyProbes is how many nodes one topology read asks before it gives up.
const topologyProbes = 3

// readTopology is one CLUSTER SLOTS round trip and applyTopology. It asks a
// node anyNode picks; if that one fails (a node that is down and not yet marked
// failing is found out by the first read that meets it) and the caller's context
// is still alive, it asks the next node that was not tried, preferring the ones
// not marked failing, up to topologyProbes. One failed read is shared by every
// caller it serves (see refreshTopologySince), so it must not be lost to a node
// the others could have come from.
func (c *ClusterClient) readTopology(ctx context.Context, seq uint64) error {
	var tried []*clusterNode
	var lastErr error
	for range topologyProbes {
		node := c.probeNode(tried)
		if node == nil {
			break
		}
		tried = append(tried, node)
		v, err := node.client.Do(ctx, "CLUSTER", "SLOTS")
		if err != nil {
			node.failing.Store(true)
			lastErr = err
			if ctx.Err() != nil {
				return err
			}
			continue
		}
		node.failing.Store(false)
		if v.Type != protocol.TyArray {
			return fmt.Errorf("CLUSTER SLOTS: unexpected reply type %s", v.Type)
		}
		return c.applyTopology(ctx, v, seq)
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("no live nodes")
}

// probeNode returns the node a topology read asks next: not one of tried,
// preferring a node not marked failing; nil if there is none.
func (c *ClusterClient) probeNode(tried []*clusterNode) *clusterNode {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var failing *clusterNode
	for _, n := range c.nodes {
		if slices.Contains(tried, n) {
			continue
		}
		if !n.failing.Load() {
			return n
		}
		if failing == nil {
			failing = n
		}
	}
	return failing
}

// applyTopology rebuilds the slot-to-node mapping from a CLUSTER SLOTS reply.
// It is the part of refreshTopology that runs under c.mu, split out so a test
// can run it at the moment a Close has just returned.
func (c *ClusterClient) applyTopology(ctx context.Context, v *Value, seq uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// closeNodes leaves c.nodes nil: a refresh whose reply came before Close
	// gets here after it, and must neither dial nor write into the nil map.
	if c.nodes == nil {
		return ErrClosed
	}
	// The slot table is never replaced by a read registered before the one whose
	// table is in place, whatever order they ended in: an older read that ends last
	// cannot put a slot back where it was before a move (celeris#1219). seq is the
	// read's registration number (topoRefresh.seq, 1 or more). A read that failed,
	// or was cut short, never gets here and so does not advance topoApplied.
	//
	// What this does NOT guarantee: the order is that of registration, not of the
	// requests reaching the server or of the cluster's truth, which a client cannot
	// tell without a server epoch (CLUSTER SLOTS has none). A read registered later
	// that was sent to a lagging node, or an older read that retried a second node
	// after the newer one was sent, can still install the older table, and the
	// fresher answer is dropped. The next -MOVED corrects it (one extra round), as
	// would the 60 s refresh.
	if seq < c.topoApplied {
		return nil
	}
	c.topoApplied = seq

	wantReplicas := c.cfg.ReadOnly || c.cfg.RouteByLatency

	// Fully reset the slot→node and slot→replicas maps at the start of
	// every refresh. Previously we only reset per-range, which (a)
	// left stale replicas for slots that dropped out of the topology
	// and (b) allowed replica accumulation when two range entries
	// overlapped (resharding). A full reset costs one sweep of 16k
	// entries per refresh — negligible vs the CLUSTER SLOTS RTT.
	for s := range c.slots {
		c.slots[s] = nil
	}
	for s := range c.replicas {
		c.replicas[s] = nil
	}

	seen := make(map[string]bool)
	for _, slot := range v.Array {
		if slot.Type != protocol.TyArray || len(slot.Array) < 3 {
			continue
		}
		startSlot, _ := asInt(slot.Array[0])
		endSlot, _ := asInt(slot.Array[1])
		// slot.Array[2] is the primary: [host, port, id]
		primaryEntry := slot.Array[2]
		if primaryEntry.Type != protocol.TyArray || len(primaryEntry.Array) < 2 {
			continue
		}
		host := string(primaryEntry.Array[0].Str)
		port, _ := asInt(primaryEntry.Array[1])
		addr := net.JoinHostPort(host, strconv.FormatInt(port, 10))
		seen[addr] = true

		n, ok := c.nodes[addr]
		if !ok {
			client, err := c.dialNode(addr)
			if err != nil {
				continue
			}
			n = &clusterNode{addr: addr, client: client, primary: true}
			c.nodes[addr] = n
		}
		n.primary = true
		for s := startSlot; s <= endSlot && s < 16384; s++ {
			c.slots[s] = n
		}

		// Parse replica entries (slot.Array[3], [4], ...).
		if wantReplicas {
			for ri := 3; ri < len(slot.Array); ri++ {
				rep := slot.Array[ri]
				if rep.Type != protocol.TyArray || len(rep.Array) < 2 {
					continue
				}
				rhost := string(rep.Array[0].Str)
				rport, _ := asInt(rep.Array[1])
				raddr := net.JoinHostPort(rhost, strconv.FormatInt(rport, 10))
				seen[raddr] = true

				rn, ok := c.nodes[raddr]
				if !ok {
					client, err := c.dialReplicaNode(raddr)
					if err != nil {
						continue
					}
					rn = &clusterNode{addr: raddr, client: client, primary: false}
					c.nodes[raddr] = rn
				}
				rn.primary = false
				for s := startSlot; s <= endSlot && s < 16384; s++ {
					c.replicas[s] = append(c.replicas[s], rn)
				}
			}
		}
	}
	// Close nodes that are no longer in the topology.
	for addr, n := range c.nodes {
		if !seen[addr] {
			_ = n.Close()
			delete(c.nodes, addr)
		}
	}

	// Measure per-node latency when RouteByLatency is enabled.
	if c.cfg.RouteByLatency {
		c.measureLatencyLocked(ctx)
	}

	return nil
}

// measureLatencyLocked pings every node and records the RTT. Must be called
// with c.mu held (it reads c.nodes). The ping is best-effort — failures leave
// the previous latency value in place.
func (c *ClusterClient) measureLatencyLocked(ctx context.Context) {
	for _, n := range c.nodes {
		start := time.Now()
		if err := n.client.Ping(ctx); err != nil {
			continue
		}
		n.latency.Store(measuredNanos(time.Since(start)))
	}
}

// latencyNanos converts a measured round trip to the value stored in
// clusterNode.latency, where 0 means "not measured". A clock coarser than the
// round trip (Windows reads the system tick, up to ~15 ms, so a loopback PING
// measures 0) must not turn a measurement into the absence of one: the fast
// node would then lose to a slow node that did measure. It is compiled
// everywhere so Linux CI tests it; measuredNanos applies it where it matters.
func latencyNanos(d time.Duration) int64 {
	if d <= 0 {
		return 1
	}
	return d.Nanoseconds()
}

// refreshLoop runs refreshTopology periodically (every 60s) in the
// background.
func (c *ClusterClient) refreshLoop() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			// closeCh wins a tie with the ticker: select picks at random
			// when both are ready, and a refresh after Close dials nodes.
			if c.closed.Load() {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = c.refreshTopology(ctx)
			cancel()
		case <-c.closeCh:
			return
		}
	}
}

// doWithRetry routes a command by key and handles MOVED/ASK redirects. fn
// receives a context that MUST be forwarded to the Client method it calls;
// for ASK redirects the context carries a pinned connection so ASKING and the
// command share the same TCP connection.
func (c *ClusterClient) doWithRetry(ctx context.Context, key string, fn func(context.Context, *Client) error) error {
	return c.doWithRetryCmd(ctx, key, "", fn)
}

// doWithRetryCmd is like doWithRetry but accepts the command name so it can
// route read-only commands to replicas when ReadOnly or RouteByLatency is set.
// When a read-only command fails with a non-redirect error on a node that is not
// a primary when the error comes back, it is run once on the slot's primary
// (fallback). A write is never run there again: see "Errors from a lost primary"
// on [ClusterClient].
func (c *ClusterClient) doWithRetryCmd(ctx context.Context, key, cmd string, fn func(context.Context, *Client) error) error {
	slot := Slot(key)
	useReplica := cmd != "" && (c.cfg.ReadOnly || c.cfg.RouteByLatency)
	var node *clusterNode
	if useReplica {
		node = c.routeForCmd(slot, cmd)
	} else {
		node = c.route(slot)
	}
	if node == nil {
		node = c.anyNode()
	}
	if node == nil {
		return errors.New("celeris-redis: no cluster nodes available")
	}
	triedReplicaFallback := false
	triedPrimaryRefresh := false
	// Loop runs up to MaxRedirects+1 times: one initial attempt
	// plus up to MaxRedirects redirects. `range N` iterates N
	// times in Go 1.22+; explicit limit + counter so the
	// off-by-one documented in the Config.MaxRedirects godoc is
	// accurate ("maximum number of MOVED/ASK redirects").
	maxAttempts := c.cfg.MaxRedirects + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	for i := 0; i < maxAttempts; i++ {
		err := fn(ctx, node.client)
		if err == nil {
			return nil
		}
		if n := c.rerouteRefused(slot, node, err); n != nil {
			node = n
			continue
		}
		var rerr *RedisError
		if !errors.As(err, &rerr) {
			// Non-Redis error (network, etc.) on a node that is not a
			// primary now: a read falls back to the slot's primary once
			// before giving up. The role is read when the error comes back,
			// not where the command was routed: a lost primary that a
			// topology read meanwhile lists as a replica (it rejoined as its
			// successor's replica) is not a primary here, and a write sent
			// to it may have been applied. Only a read-only command is run
			// again (celeris#1619).
			if !c.isPrimary(node) && !triedReplicaFallback && isReadOnlyCommand(cmd) {
				node.failing.Store(true)
				triedReplicaFallback = true
				if primary := c.route(slot); primary != nil {
					node = primary
					continue
				}
			}
			if c.beforeLostPrimaryCheck != nil {
				c.beforeLostPrimaryCheck()
			}
			// Non-Redis error on a primary means the master may have
			// died (crash, network partition, container stop). Without an
			// immediate topology refresh the caller would spin on the
			// dead node until the background refreshLoop fires (60s
			// ticker, first tick after the crash may also pick the dead
			// node as the "any" probe and fail its own refresh). Mark
			// the node failing and force a synchronous refresh, so that
			// the next command goes to the primary that now owns the slot.
			// The command itself is run again there (once) only when the
			// error proves it was never written (sentNothing: a refusal
			// before the write, or a failed dial). An error after the
			// write (the connection closed, a timeout) is returned: the
			// lost primary may have applied the command, and running a
			// write such as INCR again would apply it twice (celeris#1619;
			// "Errors from writes" in the package documentation).
			if c.isPrimary(node) && !triedPrimaryRefresh {
				node.failing.Store(true)
				triedPrimaryRefresh = true
				// The commands that lost this primary share one read that
				// started after the first of them saw the error
				// (celeris#1214).
				mark := c.lostMark(node.addr)
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				refreshErr := c.refreshTopologySince(rctx, mark)
				cancel()
				if refreshErr == nil && sentNothing(err) {
					if newPrim := c.route(slot); newPrim != nil && newPrim != node {
						node = newPrim
						continue
					}
				}
			}
			return c.settle(err)
		}
		if rerr.Prefix == "MOVED" {
			addr := parseRedirectAddr(rerr.Msg)
			if addr == "" {
				return err
			}
			// Read the topology for every MOVED — not just attempt==0.
			// A stale slot map keeps generating redirects; routing
			// by the embedded MOVED address only helps for this one
			// call, subsequent commands for the same slot still hit
			// the old node and loop. Every MOVED asks for a read, but the
			// commands that got the same MOVED share one: one that started
			// after the first of their replies (celeris#1214). The
			// redirect below still goes to the address this reply named.
			mark := c.movedMark(slot, addr)
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = c.refreshTopologySince(rctx, mark)
			cancel()
			n, nerr := c.getOrCreateNode(addr)
			if nerr != nil {
				return err
			}
			node = n
			continue
		}
		if rerr.Prefix == "ASK" {
			addr := parseRedirectAddr(rerr.Msg)
			if addr == "" {
				return err
			}
			n, nerr := c.getOrCreateNode(addr)
			if nerr != nil {
				return err
			}
			return c.settle(c.doASK(ctx, n.client, fn))
		}
		return err
	}
	return ErrClusterMaxRedirects
}

// rerouteRefused is the node a command goes to when the Client of its node
// refused it (acquireRefused) while the ClusterClient is open. A topology
// refresh installs the new slot map and then closes the Clients of the nodes
// that left the topology (applyTopology), so a command that chose such a node
// just before finds its pool closed. The command was never sent, so it goes
// where the slot map the refresh installed routes it, as after a MOVED; in
// doWithRetryCmd the attempt counts as a redirect. It returns nil when err is
// not such a refusal, when the ClusterClient is closed, or when there is no
// other node. It is out of line and called only on error branches.
//
//go:noinline
func (c *ClusterClient) rerouteRefused(slot uint16, node *clusterNode, err error) *clusterNode {
	if !c.refusedOpen(err) {
		return nil
	}
	n := c.route(slot)
	if n == nil || n == node {
		n = c.anyNode()
	}
	if n == node {
		return nil
	}
	return n
}

// rerouteRefusedAny is rerouteRefused for a command with no key, which goes to
// any node.
//
//go:noinline
func (c *ClusterClient) rerouteRefusedAny(node *clusterNode, err error) *clusterNode {
	if !c.refusedOpen(err) {
		return nil
	}
	if n := c.anyNode(); n != node {
		return n
	}
	return nil
}

// settle is the error a command of an open ClusterClient returns when its
// Client refused it (acquireRefused) and it was not retried, or was retried and
// refused again (a second refresh closed that node too): the inner pool's own
// error (refusedCause), which does not match ErrClosed. While the ClusterClient
// is open, ErrClosed would tell the caller that the client it holds is closed.
// Any other error, and every error once the ClusterClient is closed, is
// returned as it is. It is out of line and called only on error branches.
//
//go:noinline
func (c *ClusterClient) settle(err error) error {
	if err != nil && c.refusedOpen(err) {
		return refusedCause(err)
	}
	return err
}

// refusedOpen reports whether err is a refusal of an inner Client
// (acquireRefused) while the ClusterClient is open, so that the command can go
// to another node. It is out of line: the pipeline's result scan calls it only
// for a command that failed.
//
//go:noinline
func (c *ClusterClient) refusedOpen(err error) bool {
	return !c.closed.Load() && acquireRefused(err)
}

// doASK pins a connection, sends ASKING, then re-executes fn on the same
// conn via a context-carried pin. Redis requires ASKING and the following
// command to arrive on the same TCP connection.
func (c *ClusterClient) doASK(ctx context.Context, cl *Client, fn func(context.Context, *Client) error) error {
	conn, err := cl.pool.acquireCmd(ctx, -1)
	if err != nil {
		return err
	}
	defer cl.pool.releaseCmd(conn)
	req, err := conn.exec(ctx, "ASKING")
	if err != nil {
		return err
	}
	// Read the reply's error before releaseResult returns the request to its
	// pool, where the next command on any goroutine reuses it.
	if rerr := req.resultErr; rerr != nil {
		conn.releaseResult(req)
		return rerr
	}
	conn.releaseResult(req)
	pinCtx := context.WithValue(ctx, pinnedConnKey{}, conn)
	return fn(pinCtx, cl)
}

// parseRedirectAddr extracts the target address from a MOVED/ASK message.
// Format: "MOVED <slot> <host>:<port>" or "ASK <slot> <host>:<port>".
// The Msg field has the prefix stripped, so it's "<slot> <host>:<port>".
func parseRedirectAddr(msg string) string {
	parts := strings.Fields(msg)
	if len(parts) < 2 {
		return ""
	}
	return parts[len(parts)-1]
}

// ---------- Typed command methods ----------

func (c *ClusterClient) Ping(ctx context.Context) error {
	node := c.anyNode()
	if node == nil {
		return errors.New("celeris-redis: no cluster nodes available")
	}
	err := node.client.Ping(ctx)
	if err != nil {
		if n := c.rerouteRefusedAny(node, err); n != nil {
			err = n.client.Ping(ctx)
		}
		err = c.settle(err)
	}
	return err
}

func (c *ClusterClient) Get(ctx context.Context, key string) (string, error) {
	var out string
	err := c.doWithRetryCmd(ctx, key, "GET", func(ctx context.Context, cl *Client) error {
		v, e := cl.Get(ctx, key)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) GetBytes(ctx context.Context, key string) ([]byte, error) {
	var out []byte
	err := c.doWithRetryCmd(ctx, key, "GET", func(ctx context.Context, cl *Client) error {
		v, e := cl.GetBytes(ctx, key)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) Set(ctx context.Context, key string, value any, ttl time.Duration) error {
	return c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		return cl.Set(ctx, key, value, ttl)
	})
}

func (c *ClusterClient) SetNX(ctx context.Context, key string, value any, ttl time.Duration) (bool, error) {
	var out bool
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.SetNX(ctx, key, value, ttl)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) Del(ctx context.Context, keys ...string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	// Single key: route normally.
	if len(keys) == 1 {
		var out int64
		err := c.doWithRetry(ctx, keys[0], func(ctx context.Context, cl *Client) error {
			v, e := cl.Del(ctx, keys[0])
			out = v
			return e
		})
		return out, err
	}
	// Multi-key: group by slot.
	return c.multiKeyInt(ctx, "DEL", keys)
}

func (c *ClusterClient) Exists(ctx context.Context, keys ...string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	if len(keys) == 1 {
		var out int64
		err := c.doWithRetryCmd(ctx, keys[0], "EXISTS", func(ctx context.Context, cl *Client) error {
			v, e := cl.Exists(ctx, keys[0])
			out = v
			return e
		})
		return out, err
	}
	return c.multiKeyInt(ctx, "EXISTS", keys)
}

// multiKeyInt handles multi-key commands (DEL, EXISTS) by grouping keys by
// slot, issuing per-node commands in parallel, and summing the results.
func (c *ClusterClient) multiKeyInt(ctx context.Context, cmd string, keys []string) (int64, error) {
	groups := make(map[uint16][]string)
	for _, k := range keys {
		slot := Slot(k)
		groups[slot] = append(groups[slot], k)
	}
	type result struct {
		n   int64
		err error
	}
	ch := make(chan result, len(groups))
	for _, group := range groups {
		group := group
		go func() {
			var out int64
			err := c.doWithRetry(ctx, group[0], func(ctx context.Context, cl *Client) error {
				v, e := cl.Do(ctx, append([]any{cmd}, anySlice(group)...)...)
				if e != nil {
					return e
				}
				n, ae := asInt(*v)
				out = n
				return ae
			})
			ch <- result{out, err}
		}()
	}
	var total int64
	var firstErr error
	for range groups {
		r := <-ch
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
		total += r.n
	}
	return total, firstErr
}

func anySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func (c *ClusterClient) Incr(ctx context.Context, key string) (int64, error) {
	var out int64
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.Incr(ctx, key)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) Decr(ctx context.Context, key string) (int64, error) {
	var out int64
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.Decr(ctx, key)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) Expire(ctx context.Context, key string, expiration time.Duration) (bool, error) {
	var out bool
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.Expire(ctx, key, expiration)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) TTL(ctx context.Context, key string) (time.Duration, error) {
	var out time.Duration
	err := c.doWithRetryCmd(ctx, key, "TTL", func(ctx context.Context, cl *Client) error {
		v, e := cl.TTL(ctx, key)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) HGet(ctx context.Context, key, field string) (string, error) {
	var out string
	err := c.doWithRetryCmd(ctx, key, "HGET", func(ctx context.Context, cl *Client) error {
		v, e := cl.HGet(ctx, key, field)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) HSet(ctx context.Context, key string, values ...any) (int64, error) {
	var out int64
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.HSet(ctx, key, values...)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) HDel(ctx context.Context, key string, fields ...string) (int64, error) {
	var out int64
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.HDel(ctx, key, fields...)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	var out map[string]string
	err := c.doWithRetryCmd(ctx, key, "HGETALL", func(ctx context.Context, cl *Client) error {
		v, e := cl.HGetAll(ctx, key)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) LPush(ctx context.Context, key string, values ...any) (int64, error) {
	var out int64
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.LPush(ctx, key, values...)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) RPush(ctx context.Context, key string, values ...any) (int64, error) {
	var out int64
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.RPush(ctx, key, values...)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) LPop(ctx context.Context, key string) (string, error) {
	var out string
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.LPop(ctx, key)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) RPop(ctx context.Context, key string) (string, error) {
	var out string
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.RPop(ctx, key)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) LRange(ctx context.Context, key string, start, stop int64) ([]string, error) {
	var out []string
	err := c.doWithRetryCmd(ctx, key, "LRANGE", func(ctx context.Context, cl *Client) error {
		v, e := cl.LRange(ctx, key, start, stop)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) SAdd(ctx context.Context, key string, members ...any) (int64, error) {
	var out int64
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.SAdd(ctx, key, members...)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) SMembers(ctx context.Context, key string) ([]string, error) {
	var out []string
	err := c.doWithRetryCmd(ctx, key, "SMEMBERS", func(ctx context.Context, cl *Client) error {
		v, e := cl.SMembers(ctx, key)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) ZAdd(ctx context.Context, key string, members ...Z) (int64, error) {
	var out int64
	err := c.doWithRetry(ctx, key, func(ctx context.Context, cl *Client) error {
		v, e := cl.ZAdd(ctx, key, members...)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) ZRange(ctx context.Context, key string, start, stop int64) ([]string, error) {
	var out []string
	err := c.doWithRetryCmd(ctx, key, "ZRANGE", func(ctx context.Context, cl *Client) error {
		v, e := cl.ZRange(ctx, key, start, stop)
		out = v
		return e
	})
	return out, err
}

func (c *ClusterClient) Publish(ctx context.Context, channel, message string) (int64, error) {
	// PUBLISH in cluster mode: route to any node (pubsub is cluster-wide).
	node := c.anyNode()
	if node == nil {
		return 0, errors.New("celeris-redis: no cluster nodes available")
	}
	n, err := node.client.Publish(ctx, channel, message)
	if err != nil {
		if next := c.rerouteRefusedAny(node, err); next != nil {
			n, err = next.client.Publish(ctx, channel, message)
		}
		err = c.settle(err)
	}
	return n, err
}

// Subscribe opens a pub/sub connection on any cluster node and subscribes to
// channels (SUBSCRIBE is node-local, and the cluster delivers every PUBLISH to
// every node). See [Client.Subscribe]: when the node is found down on the first
// SUBSCRIBE the PubSub and a nil error are returned and the reconnect replays
// the channels.
//
// The PubSub follows its subscription: when the node that holds it goes away,
// it subscribes again on another node and keeps delivering to the same
// [PubSub.Channel]. A message published while it switches is lost (a gap), and
// the PubSub itself delivers from one conn at a time: it stops listening to the
// old conn before the new one subscribes. The cluster, though, sends a PUBLISH
// to every node over its bus asynchronously, so a message in flight around the
// switch can in rare cases reach the old and the new node and be delivered
// twice. While the
// PubSub has no conn its control calls ([PubSub.Subscribe] and the others)
// return [ErrPubSubConnDown]; nothing else is surfaced as long as a node can be
// reached, and the PubSub retries with backoff, with no limit, until
// [PubSub.Close]. When the ClusterClient is closed, a PubSub whose conn is down
// (or goes down afterwards) gives up: its Channel() is closed and its control
// calls return [ErrClosed]. A PubSub whose conn stays up after the close (the
// event loop is shared with another Client that is still open, or is that of a
// started server that runs its own event loop) keeps it until [PubSub.Close].
func (c *ClusterClient) Subscribe(ctx context.Context, channels ...string) (*PubSub, error) {
	// Regular SUBSCRIBE is node-local: pick any node.
	node := c.anyNode()
	if node == nil {
		return nil, errors.New("celeris-redis: no cluster nodes available")
	}
	ps, err := c.openPubSub(ctx, node.client, "")
	if err != nil {
		return nil, c.settle(err)
	}
	if len(channels) == 0 {
		return ps, nil
	}
	return ps.firstControl(ps.Subscribe(ctx, channels...))
}

// SSubscribe opens a pub/sub connection and subscribes to shard channels
// (Redis 7+ SSUBSCRIBE). Shard channels are slot-scoped: the connection is
// established to the node owning the slot of the first channel. All channels of
// one call must hash to the same slot (use hash tags): a call whose channels
// span slots returns [ErrCrossSlot], as the cluster would answer the command,
// and so does [PubSub.SSubscribe] on the PubSub it returns. Like
// [Client.Subscribe], it returns the PubSub and a nil error when the conn is
// found down on the first SSUBSCRIBE: the reconnect replays the channels.
//
// The PubSub follows its slot: when the owner goes away, or the slot moves (the
// server drops the subscription with an unsolicited sunsubscribe, or answers
// the SSUBSCRIBE with -MOVED), it refreshes the cluster topology, subscribes
// again on the new owner and keeps delivering to the same [PubSub.Channel],
// with the PubSub's reconnect backoff between attempts and no limit. A message
// published while it switches is lost (a gap); one owner serves a slot, so the
// switch cannot deliver a message twice.
//
// One PubSub holds one conn, so it is on one node. It serves the slot of its
// first channel (and the route follows that slot); channels of other slots can
// be added by separate [PubSub.SSubscribe] calls and are subscribed where the
// node the PubSub is on owns their slot. If another node owns it, the
// SSUBSCRIBE is answered -MOVED, which is not reported, and the channel is not
// subscribed. A reroute of any kind replays the channels of the served slot and
// of every other slot the new node owns by the topology the reroute has just
// read, one SSUBSCRIBE per slot (the served slot first): a channel of another
// slot is subscribed again if the new node owns its slot, and is left out, with
// no error, if another node or nobody owns it. The move of a slot other than the
// served one does not reroute the PubSub. If the first channel is removed while a channel of another node's
// slot remains, that channel is not subscribed until the next reroute of any
// kind, whose replay serves the re-selected slot. See [ClusterClient.Subscribe]
// for what the caller sees while it is down and when the ClusterClient is
// closed.
func (c *ClusterClient) SSubscribe(ctx context.Context, channels ...string) (*PubSub, error) {
	if len(channels) == 0 {
		return nil, errors.New("celeris-redis: SSubscribe requires at least one channel")
	}
	slot := Slot(channels[0])
	for _, ch := range channels[1:] {
		if Slot(ch) != slot {
			return nil, ErrCrossSlot
		}
	}
	node := c.route(slot)
	if node == nil {
		node = c.anyNode()
	}
	if node == nil {
		return nil, errors.New("celeris-redis: no cluster nodes available")
	}
	ps, err := c.openPubSub(ctx, node.client, channels[0])
	if err != nil {
		return nil, c.settle(err)
	}
	return ps.firstControl(ps.SSubscribe(ctx, channels...))
}

// SPublish publishes a message to a shard channel (Redis 7+ SPUBLISH). The
// command is routed to the node owning the channel's slot.
func (c *ClusterClient) SPublish(ctx context.Context, channel, message string) (int64, error) {
	var out int64
	err := c.doWithRetry(ctx, channel, func(ctx context.Context, cl *Client) error {
		v, e := cl.Do(ctx, "SPUBLISH", channel, message)
		if e != nil {
			return e
		}
		n, ae := asInt(*v)
		out = n
		return ae
	})
	return out, err
}

func (c *ClusterClient) Do(ctx context.Context, args ...any) (*Value, error) {
	if len(args) < 2 {
		node := c.anyNode()
		if node == nil {
			return nil, errors.New("celeris-redis: no cluster nodes available")
		}
		v, err := node.client.Do(ctx, args...)
		if err != nil {
			if n := c.rerouteRefusedAny(node, err); n != nil {
				v, err = n.client.Do(ctx, args...)
			}
			err = c.settle(err)
		}
		return v, err
	}
	key := argify(args[1])
	cmd := argify(args[0])
	var out *protocol.Value
	err := c.doWithRetryCmd(ctx, key, cmd, func(ctx context.Context, cl *Client) error {
		v, e := cl.Do(ctx, args...)
		out = v
		return e
	})
	return out, err
}

// ForEachNode calls fn on every node's Client. Used for cluster-wide
// operations like FLUSHDB or DBSIZE. The ctx argument is kept for API
// symmetry; cancellation is not honored. Each Client passed to fn belongs to
// one node: an error from it that matches ErrClosed means that node's client
// was closed (a topology change removed or replaced it), not the ClusterClient
// you hold; call ForEachNode again.
func (c *ClusterClient) ForEachNode(_ context.Context, fn func(*Client) error) error {
	c.mu.RLock()
	nodes := make([]*clusterNode, 0, len(c.nodes))
	for _, n := range c.nodes {
		nodes = append(nodes, n)
	}
	c.mu.RUnlock()
	var firstErr error
	for _, n := range nodes {
		if err := fn(n.client); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ---------- Cluster pipeline ----------

// ClusterPipeline groups commands by slot and executes them on the correct
// nodes in parallel. It uses per-node Pipelines internally.
type ClusterPipeline struct {
	cluster *ClusterClient
	cmds    []clusterPipeCmd
}

type clusterPipeCmd struct {
	slot    uint16
	args    []string
	kind    cmdKind
	origIdx int // populated during retry rounds
}

// Pipeline returns a ClusterPipeline that groups commands by slot.
func (c *ClusterClient) Pipeline() *ClusterPipeline {
	return &ClusterPipeline{cluster: c}
}

// Get enqueues GET.
func (cp *ClusterPipeline) Get(key string) int {
	cp.cmds = append(cp.cmds, clusterPipeCmd{
		slot: Slot(key),
		args: []string{"GET", key},
		kind: kindString,
	})
	return len(cp.cmds) - 1
}

// Set enqueues SET.
func (cp *ClusterPipeline) Set(key string, value any, ttl time.Duration) int {
	args := []string{"SET", key, argify(value)}
	args = appendExpire(args, ttl)
	cp.cmds = append(cp.cmds, clusterPipeCmd{
		slot: Slot(key),
		args: args,
		kind: kindStatus,
	})
	return len(cp.cmds) - 1
}

// Exec sends all queued commands, grouped by slot, executing per-node
// sub-pipelines in parallel. Returns per-command results and errors indexed
// by the original enqueue order. MOVED/ASK redirects within pipeline
// responses are retried once: MOVED triggers a topology refresh and re-route;
// ASK sends ASKING on the target node before re-issuing the command.
func (cp *ClusterPipeline) Exec(ctx context.Context) ([]Value, []error) {
	n := len(cp.cmds)
	if n == 0 {
		return nil, nil
	}
	// Tag origIdx for the initial round.
	tagged := make([]clusterPipeCmd, n)
	for i, cmd := range cp.cmds {
		tagged[i] = cmd
		tagged[i].origIdx = i
	}
	results := make([]protocol.Value, n)
	errs := make([]error, n)

	cp.execRound(ctx, tagged, results, errs, false)
	return results, errs
}

// stringsToAnys converts []string to []any for use with Client.Do.
func stringsToAnys(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// directToValue synthesizes a protocol.Value from a pipeCmd that used the
// direct-extraction path. String bytes are copied out of the pipeline's
// slab (pc.str aliases p.strSlab which is reclaimed on Release). Scalars
// are decoded from pc.scalar according to the command kind.
func directToValue(pc *pipeCmd) protocol.Value {
	switch pc.kind {
	case kindString:
		return protocol.Value{Type: protocol.TyBulk, Str: []byte(pc.str)}
	case kindStatus:
		return protocol.Value{Type: protocol.TySimple, Str: []byte(pc.str)}
	case kindInt:
		return protocol.Value{Type: protocol.TyInt, Int: pc.scalar}
	case kindFloat:
		return protocol.Value{Type: protocol.TyDouble, Float: math.Float64frombits(uint64(pc.scalar))}
	case kindBool:
		return protocol.Value{Type: protocol.TyBool, Bool: pc.scalar != 0}
	default:
		// Unknown/array: direct path should not have been taken, but be safe.
		return protocol.Value{Type: protocol.TyBulk, Str: []byte(pc.str)}
	}
}

// execRound groups cmds by slot, runs sub-pipelines, and scans results for
// MOVED/ASK errors. On the first round (isRetry=false), redirect errors
// trigger a single retry round; on a retry round, redirect errors are
// returned as-is.
func (cp *ClusterPipeline) execRound(ctx context.Context, cmds []clusterPipeCmd, results []protocol.Value, errs []error, isRetry bool) {
	type indexedCmd struct {
		origIdx int
		cmd     clusterPipeCmd
	}
	groups := make(map[uint16][]indexedCmd)
	for _, cmd := range cmds {
		groups[cmd.slot] = append(groups[cmd.slot], indexedCmd{origIdx: cmd.origIdx, cmd: cmd})
	}

	var wg sync.WaitGroup
	var mu sync.Mutex

	for slot, icmds := range groups {
		slot, icmds := slot, icmds
		wg.Add(1)
		go func() {
			defer wg.Done()
			node := cp.cluster.route(slot)
			if node == nil {
				node = cp.cluster.anyNode()
			}
			if node == nil {
				mu.Lock()
				for _, ic := range icmds {
					errs[ic.origIdx] = errors.New("celeris-redis: no cluster nodes available")
				}
				mu.Unlock()
				return
			}
			p := node.client.Pipeline()
			defer p.Release()
			cmdIdxes := make([]int, len(icmds))
			for i, ic := range icmds {
				p.addCmd(ic.cmd.kind, ic.cmd.args...)
				cmdIdxes[i] = ic.origIdx
			}
			execErr := p.Exec(ctx)
			mu.Lock()
			for i, origIdx := range cmdIdxes {
				if execErr != nil {
					errs[origIdx] = execErr
				} else if i < len(p.cmds) {
					pc := &p.cmds[i]
					if pc.err != nil {
						errs[origIdx] = pc.err
					} else if pc.val != nil {
						results[origIdx] = *pc.val
					} else if pc.direct {
						// Direct path: typed result lives in pc.str / pc.scalar
						// and pc.str is backed by p.strSlab which will be
						// reclaimed by the deferred p.Release(). Synthesize a
						// protocol.Value and copy any string data out of the
						// slab so the caller sees stable bytes.
						results[origIdx] = directToValue(pc)
					}
				}
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if isRetry {
		return
	}

	// Scan for MOVED/ASK errors and collect commands to retry.
	var retryCmds []clusterPipeCmd
	cp.refreshForMoved(ctx, errs)
	for i := range errs {
		if errs[i] == nil {
			continue
		}
		// A command whose node's Client refused the batch, because a topology
		// refresh closed it (see rerouteRefused), was never sent: it is retried
		// with the MOVED ones, and the retry round routes it by the slot map
		// that refresh installed.
		refused := cp.cluster.refusedOpen(errs[i])
		var rerr *RedisError
		if !refused && !errors.As(errs[i], &rerr) {
			continue
		}
		if refused || rerr.Prefix == "MOVED" {
			errs[i] = nil
			retryCmds = append(retryCmds, clusterPipeCmd{
				slot:    cp.cmds[i].slot,
				args:    cp.cmds[i].args,
				kind:    cp.cmds[i].kind,
				origIdx: i,
			})
		} else if rerr.Prefix == "ASK" {
			addr := parseRedirectAddr(rerr.Msg)
			if addr == "" {
				continue
			}
			errs[i] = nil
			n, nerr := cp.cluster.getOrCreateNode(addr)
			if nerr != nil {
				errs[i] = nerr
				continue
			}
			// Redis requires ASKING and the following command to arrive on
			// the same TCP connection. Pin a conn across both calls (mirrors
			// the single-command doASK pattern above).
			conn, aerr := n.client.pool.acquireCmd(ctx, -1)
			if aerr != nil {
				errs[i] = cp.cluster.settle(aerr)
				continue
			}
			req, askErr := conn.exec(ctx, "ASKING")
			if askErr != nil {
				n.client.pool.releaseCmd(conn)
				errs[i] = askErr
				continue
			}
			if rerr := req.resultErr; rerr != nil {
				conn.releaseResult(req)
				n.client.pool.releaseCmd(conn)
				errs[i] = rerr
				continue
			}
			conn.releaseResult(req)
			pinCtx := context.WithValue(ctx, pinnedConnKey{}, conn)
			v, doErr := n.client.Do(pinCtx, stringsToAnys(cp.cmds[i].args)...)
			n.client.pool.releaseCmd(conn)
			if doErr != nil {
				errs[i] = doErr
			} else if v != nil {
				results[i] = *v
			}
		}
	}

	if len(retryCmds) > 0 {
		cp.execRound(ctx, retryCmds, results, errs, true)
		// A retried command refused again (a second refresh closed its new
		// node too) returns the inner pool's error, not ErrClosed, while the
		// ClusterClient is open.
		for _, rc := range retryCmds {
			if errs[rc.origIdx] != nil {
				errs[rc.origIdx] = cp.cluster.settle(errs[rc.origIdx])
			}
		}
	}
}

// refreshForMoved reads the topology once if any of errs is a -MOVED, before the
// retry round. The read must have started after every one of those replies, so
// its mark is the latest of the marks of the moves in the batch (movedMark): a
// batch with two moved slots does not use a read that predates the second. The
// batches of other pipelines and commands that hit the same moves share the read
// (celeris#1214). Every reply of the round was received before this runs.
func (cp *ClusterPipeline) refreshForMoved(ctx context.Context, errs []error) {
	var mark topoMark
	moved := false
	for i := range errs {
		// The nil check comes first: a rerr declared before it escapes to the heap
		// (errors.As) and would allocate for every command of every pipeline.
		if errs[i] == nil {
			continue
		}
		var rerr *RedisError
		if !errors.As(errs[i], &rerr) || rerr.Prefix != "MOVED" {
			continue
		}
		moved = true
		mark = max(mark, cp.cluster.movedMark(cp.cmds[i].slot, parseRedirectAddr(rerr.Msg)))
	}
	if !moved {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_ = cp.cluster.refreshTopologySince(rctx, mark)
	cancel()
}

// Discard drops all queued commands.
func (cp *ClusterPipeline) Discard() {
	cp.cmds = cp.cmds[:0]
}
