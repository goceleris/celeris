package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// lostPrimaryRig is a two-node cluster whose primary a fails over to b
// (celeris#1619). The two nodes share one store, as a primary and the replica
// promoted in its place share the data the primary replicated before it
// failed: a write that a applied is visible on b, and applying it again on b
// shows as a second application.
//
// Before the failover a owns slots 0 to 8191 and b the rest. After it, every
// node's CLUSTER SLOTS names b as the owner of every slot, and b serves every
// key (it never answers -MOVED).
//
// a, b and aAddr are written after the fake servers start serving, and the
// handlers run on the servers' goroutines. A TCP connection gives the race
// detector no order between the two (CI's -race job on Linux reported the
// reads racing the writes), so every handler first waits on ready, which is
// closed once the three are written and before the client dials.
type lostPrimaryRig struct {
	mem   *memStore
	ready chan struct{}
	a     *fakeRedis // nil when a's address refuses every dial
	b     *fakeRedis
	// aAddr is a's address in the topology.
	aAddr string
	// dropOn is the command that a applies and then answers by closing every
	// connection, with no reply, after it has switched the topology to the
	// failover: the reply is lost after the command was written and applied.
	dropOn     string
	failedOver atomic.Bool

	mu   sync.Mutex
	cmds map[string]int // "a INCR", "b GET", ...: commands received, not counting HELLO, PING, CLUSTER
}

const lostPrimarySplit = 8191 // the last slot of a before the failover

func (r *lostPrimaryRig) count(node, cmd string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cmds[node+" "+cmd]
}

func (r *lostPrimaryRig) stored(key string) (string, bool) {
	r.mem.mu.Lock()
	defer r.mem.mu.Unlock()
	v, ok := r.mem.kv[key]
	return v, ok
}

func (r *lostPrimaryRig) writeSlots(w *bufio.Writer) {
	type rng struct {
		start, end int
		addr       string
	}
	ranges := []rng{{0, lostPrimarySplit, r.aAddr}, {lostPrimarySplit + 1, 16383, r.b.Addr()}}
	if r.failedOver.Load() {
		ranges = []rng{{0, 16383, r.b.Addr()}}
	}
	writeArrayHeader(w, len(ranges))
	for _, g := range ranges {
		host, port, _ := splitHostPort(g.addr)
		writeArrayHeader(w, 3)
		writeInt(w, int64(g.start))
		writeInt(w, int64(g.end))
		writeArrayHeader(w, 3)
		writeBulk(w, host)
		writeInt(w, parseInt(port))
		writeBulk(w, "node-"+g.addr)
	}
}

func (r *lostPrimaryRig) handler(node string) func(cmd []string, w *bufio.Writer) {
	return func(cmd []string, w *bufio.Writer) {
		<-r.ready
		if len(cmd) == 0 {
			return
		}
		upper := strings.ToUpper(cmd[0])
		switch upper {
		case "HELLO":
			proto := 2
			if len(cmd) > 1 && cmd[1] == "3" {
				proto = 3
			}
			handleHELLO(w, proto)
			return
		case "PING":
			writeSimple(w, "PONG")
			return
		case "CLUSTER":
			r.writeSlots(w)
			return
		}
		r.mu.Lock()
		r.cmds[node+" "+upper]++
		r.mu.Unlock()
		if node == "a" && upper == r.dropOn {
			// Apply the command, fail over, and drop every connection
			// without answering.
			r.mem.handler(cmd, bufio.NewWriter(io.Discard))
			r.failedOver.Store(true)
			r.a.mu.Lock()
			conns := r.a.conns
			r.a.conns = nil
			r.a.mu.Unlock()
			for _, c := range conns {
				_ = c.Close()
			}
			return
		}
		r.mem.handler(cmd, w)
	}
}

// newLostPrimaryRig starts the rig. With aDead, a's address is one that refuses
// every dial (refusedAddr1619), and only b is a seed: the client never holds a
// connection to a.
func newLostPrimaryRig(t *testing.T, dropOn string, aDead bool) (*lostPrimaryRig, *ClusterClient) {
	t.Helper()
	r := &lostPrimaryRig{mem: newMem(), ready: make(chan struct{}), dropOn: dropOn, cmds: map[string]int{}}
	r.b = startFakeRedis(t, r.handler("b"))
	seeds := []string{r.b.Addr()}
	if aDead {
		r.aAddr = refusedAddr1619(t)
	} else {
		r.a = startFakeRedis(t, r.handler("a"))
		r.aAddr = r.a.Addr()
		seeds = append(seeds, r.aAddr)
	}
	close(r.ready) // a, b and aAddr are written; the handlers may read them
	cc, err := NewClusterClient(ClusterConfig{Addrs: seeds, DialTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("NewClusterClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	if n := cc.route(0); n == nil || n.addr != r.aAddr {
		t.Fatalf("slot 0 is routed to %v, want a (%s)", n, r.aAddr)
	}
	return r, cc
}

// lostPrimaryKey is a key in a's slots.
func lostPrimaryKey(t *testing.T) string {
	t.Helper()
	for i := 0; i < 1000; i++ {
		k := fmt.Sprintf("lost1619-%d", i)
		if Slot(k) <= lostPrimarySplit {
			return k
		}
	}
	t.Fatal("no key in slots 0 to 8191")
	return ""
}

func lostPrimaryCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// The primary applies an INCR and its connection closes before the reply: the
// caller gets the error, and the counter is incremented once. The command is
// not run again on the new primary, which would increment it a second time.
// The node is still marked failing and the slot map read again: the next INCR
// goes to the new primary.
func TestClusterIncrAppliedThenDroppedIsNotRunAgain1619(t *testing.T) {
	r, cc := newLostPrimaryRig(t, "INCR", false)
	key := lostPrimaryKey(t)
	ctx := lostPrimaryCtx(t)

	lost := cc.route(Slot(key))
	v, err := cc.Incr(ctx, key)
	stored, _ := r.stored(key)
	if err == nil {
		t.Errorf("INCR whose reply was lost after the primary applied it = %d, nil error: it was run again (counter %q, INCRs on the new primary %d)",
			v, stored, r.count("b", "INCR"))
	} else {
		var rerr *RedisError
		if errors.As(err, &rerr) {
			t.Errorf("INCR returned a server reply %v, want the connection's error", err)
		}
	}
	if stored != "1" {
		t.Errorf("counter after one INCR = %q, want \"1\": the write was applied more than once", stored)
	}
	if got := r.count("a", "INCR"); got != 1 {
		t.Errorf("the lost primary got %d INCRs, want 1", got)
	}
	if got := r.count("b", "INCR"); got != 0 {
		t.Errorf("the new primary got %d INCRs, want 0", got)
	}
	if !lost.failing.Load() {
		t.Error("the lost primary is not marked failing")
	}

	// The slot map was read again: the next INCR goes to the new primary.
	v, err = cc.Incr(ctx, key)
	if err != nil || v != 2 {
		t.Fatalf("the next INCR = %d, %v, want 2 from the new primary", v, err)
	}
	if got := r.count("b", "INCR"); got != 1 {
		t.Errorf("the new primary got %d INCRs after the next INCR, want 1", got)
	}
}

// A read meets the same failure (the primary drops the connection after the
// GET was written) and is handled by the same rule: the error is returned, and
// the GET is not run again on the new primary. (The one read that is run again
// is a read a replica failed, on the slot's primary; this cluster has no
// replicas.)
func TestClusterGetDroppedAfterWriteIsNotRunAgain1619(t *testing.T) {
	r, cc := newLostPrimaryRig(t, "GET", false)
	key := lostPrimaryKey(t)
	ctx := lostPrimaryCtx(t)
	r.mem.mu.Lock()
	r.mem.kv[key] = "v"
	r.mem.mu.Unlock()

	v, err := cc.Get(ctx, key)
	if err == nil {
		t.Errorf("GET whose reply was lost = %q, nil error: it was run again (GETs on the new primary %d)", v, r.count("b", "GET"))
	} else if errors.Is(err, ErrNil) {
		t.Errorf("GET returned %v, want the connection's error", err)
	}
	if got := r.count("b", "GET"); got != 0 {
		t.Errorf("the new primary got %d GETs, want 0", got)
	}

	v, err = cc.Get(ctx, key)
	if err != nil || v != "v" {
		t.Fatalf("the next GET = %q, %v, want \"v\" from the new primary", v, err)
	}
	if got := r.count("b", "GET"); got != 1 {
		t.Errorf("the new primary got %d GETs after the next GET, want 1", got)
	}
}

// A dial to the lost primary that fails proves the command was never sent: the
// command is still run once on the new primary and succeeds, for a write and
// for a read. (The other error that proves it, a refusal before the write when
// a topology refresh closed the node's Client, is covered by
// TestOpenOuterClientInnerClosedUnderCommand.)
func TestClusterDialToLostPrimaryFailsAndCommandRunsOnNewPrimary1619(t *testing.T) {
	t.Run("INCR", func(t *testing.T) {
		r, cc := newLostPrimaryRig(t, "", true)
		r.failedOver.Store(true) // after the client read a's slots
		key := lostPrimaryKey(t)
		v, err := cc.Incr(lostPrimaryCtx(t), key)
		if err != nil || v != 1 {
			t.Fatalf("INCR after a failed dial to the lost primary = %d, %v, want 1 from the new primary", v, err)
		}
		if stored, _ := r.stored(key); stored != "1" {
			t.Errorf("counter = %q, want \"1\"", stored)
		}
		if got := r.count("b", "INCR"); got != 1 {
			t.Errorf("the new primary got %d INCRs, want 1", got)
		}
	})
	t.Run("GET", func(t *testing.T) {
		r, cc := newLostPrimaryRig(t, "", true)
		r.failedOver.Store(true)
		key := lostPrimaryKey(t)
		r.mem.mu.Lock()
		r.mem.kv[key] = "v"
		r.mem.mu.Unlock()
		v, err := cc.Get(lostPrimaryCtx(t), key)
		if err != nil || v != "v" {
			t.Fatalf("GET after a failed dial to the lost primary = %q, %v, want \"v\" from the new primary", v, err)
		}
		if got := r.count("b", "GET"); got != 1 {
			t.Errorf("the new primary got %d GETs, want 1", got)
		}
	})
}

// With ReadOnly or RouteByLatency, a lost primary can be listed as a replica
// (it rejoined as its successor's replica) by a topology read that lands while
// a command sent to it is in flight. When that command's connection error comes
// back, the node is no longer a primary. A write must not be run again on the
// new primary: the lost primary applied it. A read may be, once, on the slot's
// primary (the fallback for reads). The topology read is the one another
// command would run: a's handler runs it before it applies the command and
// drops the connection.
func TestClusterCommandOnPrimaryListedAsReplicaMeanwhile1619(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cmd     string
		latency bool
	}{
		{"ReadOnly/INCR", "INCR", false},
		{"RouteByLatency/INCR", "INCR", true},
		{"ReadOnly/GET", "GET", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &lostPrimaryRig{mem: newMem(), ready: make(chan struct{}), dropOn: tc.cmd, cmds: map[string]int{}}
			// The client is created after the servers answer its first
			// topology read, so a's handler reads it through an atomic.
			var ccp atomic.Pointer[ClusterClient]
			demoted := func(node string) func(cmd []string, w *bufio.Writer) {
				inner := r.handler(node)
				return func(cmd []string, w *bufio.Writer) {
					<-r.ready
					if len(cmd) > 0 && strings.EqualFold(cmd[0], "CLUSTER") && r.failedOver.Load() {
						// b owns every slot, and a is b's replica.
						bh, bp, _ := splitHostPort(r.b.Addr())
						ah, ap, _ := splitHostPort(r.aAddr)
						writeArrayHeader(w, 1)
						writeArrayHeader(w, 4)
						writeInt(w, 0)
						writeInt(w, 16383)
						writeArrayHeader(w, 3)
						writeBulk(w, bh)
						writeInt(w, parseInt(bp))
						writeBulk(w, "node-b")
						writeArrayHeader(w, 3)
						writeBulk(w, ah)
						writeInt(w, parseInt(ap))
						writeBulk(w, "node-a")
						return
					}
					if node == "a" && len(cmd) > 0 && strings.EqualFold(cmd[0], tc.cmd) {
						r.failedOver.Store(true)
						if cc := ccp.Load(); cc == nil {
							t.Errorf("a got %s before the client was created", tc.cmd)
						} else {
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							if err := cc.refreshTopology(ctx); err != nil {
								t.Errorf("the concurrent topology read: %v", err)
							}
							cancel()
						}
					}
					inner(cmd, w)
				}
			}
			r.b = startFakeRedis(t, demoted("b"))
			r.a = startFakeRedis(t, demoted("a"))
			r.aAddr = r.a.Addr()
			close(r.ready) // a, b and aAddr are written; the handlers may read them
			cc, err := NewClusterClient(ClusterConfig{
				Addrs:          []string{r.b.Addr(), r.aAddr},
				DialTimeout:    2 * time.Second,
				ReadOnly:       !tc.latency,
				RouteByLatency: tc.latency,
			})
			if err != nil {
				t.Fatalf("NewClusterClient: %v", err)
			}
			t.Cleanup(func() { _ = cc.Close() })
			ccp.Store(cc)
			key := lostPrimaryKey(t)
			if n := cc.route(Slot(key)); n == nil || n.addr != r.aAddr {
				t.Fatalf("the slot of %s is routed to %v, want a (%s)", key, n, r.aAddr)
			}
			ctx := lostPrimaryCtx(t)

			if tc.cmd == "INCR" {
				v, err := cc.Incr(ctx, key)
				stored, _ := r.stored(key)
				if err == nil {
					t.Errorf("INCR whose reply was lost after a applied it = %d, nil error: it was run again (counter %q)", v, stored)
				}
				if stored != "1" {
					t.Errorf("counter after one INCR = %q, want \"1\": the write was applied more than once", stored)
				}
				if got := r.count("b", "INCR"); got != 0 {
					t.Errorf("the new primary got %d INCRs, want 0", got)
				}
				return
			}
			r.mem.mu.Lock()
			r.mem.kv[key] = "v"
			r.mem.mu.Unlock()
			v, err := cc.Get(ctx, key)
			if err != nil || v != "v" {
				t.Errorf("GET on a lost primary listed as a replica = %q, %v, want \"v\" from the slot's primary (the fallback for reads)", v, err)
			}
			if got := r.count("b", "GET"); got != 1 {
				t.Errorf("the slot's primary got %d GETs, want 1", got)
			}
		})
	}
}
