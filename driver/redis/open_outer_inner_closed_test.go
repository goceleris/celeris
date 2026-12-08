package redis

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// innerCloseCtx runs fire, once, the first time a command it is passed to reads
// its worker hint (workerFromCtx). Every command reads it just before it takes a
// connection from the pool of the inner Client it runs on, after the
// ClusterClient or SentinelClient has chosen that Client. So fire closes the
// inner Client under the command in flight, at the point where a topology
// refresh or a failover closes it in the race, and the outer client stays open.
type innerCloseCtx struct {
	context.Context
	once  sync.Once
	fired atomic.Bool
	fire  func()
}

func (c *innerCloseCtx) Value(key any) any {
	if _, ok := key.(workerCtxKey); ok {
		c.once.Do(func() {
			c.fire()
			c.fired.Store(true)
		})
	}
	return c.Context.Value(key)
}

func newInnerCloseCtx(t *testing.T, fire func()) *innerCloseCtx {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return &innerCloseCtx{Context: ctx, fire: fire}
}

// seedKey stores key=value on the server at addr through a Client of its own.
func seedKey(t *testing.T, addr, key, value string) {
	t.Helper()
	c, err := NewClient(addr)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Set(context.Background(), key, value, 0); err != nil {
		t.Fatalf("seed Set: %v", err)
	}
}

// clusterLosingNode1 builds a ClusterClient on setupCluster's three nodes, and
// then a fourth node, m, takes node1's slots over in the topology every node
// reports: the next topology refresh drops node1 and closes its Client
// (applyTopology). It returns the client, a key of node1's slots whose value
// only m holds, and a refresh that checks it dropped node1.
func clusterLosingNode1(t *testing.T) (cc *ClusterClient, key string, refresh func()) {
	t.Helper()
	node1, node2, node3 := setupCluster(t)
	cc, err := NewClusterClient(ClusterConfig{Addrs: []string{node1.Addr()}, DialTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("NewClusterClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	for i := 0; ; i++ {
		key = fmt.Sprintf("k%d", i)
		if Slot(key) <= 5460 {
			break
		}
	}
	if n := cc.route(Slot(key)); n == nil || n.addr != node1.Addr() {
		t.Fatalf("key %q is not routed to node1 before the refresh", key)
	}
	m := startFakeClusterNode(t, 0, 5460)
	seedKey(t, m.Addr(), key, "from-m")
	topo := []fakeClusterSlotRange{
		{start: 0, end: 5460, addr: m.Addr()},
		{start: 5461, end: 10922, addr: node2.Addr()},
		{start: 10923, end: 16383, addr: node3.Addr()},
	}
	for _, n := range []*fakeClusterNode{node1, node2, node3, m} {
		n.SetTopology(topo)
	}
	refresh = func() {
		if err := cc.refreshTopology(context.Background()); err != nil {
			t.Errorf("refreshTopology: %v", err)
		}
		if n := cc.route(Slot(key)); n == nil || n.addr != m.Addr() {
			t.Errorf("the refresh did not move key %q to m", key)
		}
	}
	return cc, key, refresh
}

// sentinelWithTwoMasters builds a SentinelClient on master a, and a payload of
// the +switch-master to master b, which holds key=from-b.
func sentinelWithTwoMasters(t *testing.T, key string) (sc *SentinelClient, toB string) {
	t.Helper()
	a, b := startFakeMaster(t), startFakeMaster(t)
	seedKey(t, b.Addr(), key, "from-b")
	sentinel := startFakeSentinel(t, a.Addr())
	sc, err := NewSentinelClient(SentinelConfig{
		MasterName:    "mymaster",
		SentinelAddrs: []string{sentinel.Addr()},
		DialTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSentinelClient: %v", err)
	}
	t.Cleanup(func() { _ = sc.Close() })
	ah, ap, _ := net.SplitHostPort(a.Addr())
	bh, bp, _ := net.SplitHostPort(b.Addr())
	return sc, "mymaster " + ah + " " + ap + " " + bh + " " + bp
}

// TestOpenOuterClientInnerClosedUnderCommand: a ClusterClient or a
// SentinelClient that is open closes one of its inner Clients itself, in a
// topology refresh (a node left the topology) or a failover (the old master).
// A command that had already chosen that Client finds its pool closed. Its
// caller holds an OPEN client, so the error must not match ErrClosed, which
// means "this client was closed". The command was never sent, so it is retried
// once where the outer client now routes it:
//   - cluster Get and cluster pipeline Get: the value of the node that took
//     the slot over;
//   - sentinel Get after a failover to a reachable master: that master's
//     value;
//   - sentinel Get after a failover whose dial failed: ErrSentinelUnhealthy,
//     the error the SentinelClient already returns when it has no master.
//
// When the outer client itself is closed under the command, the error matches
// ErrClosed, which is then true.
func TestOpenOuterClientInnerClosedUnderCommand(t *testing.T) {
	old := sentinelSwitchBackoffBase
	sentinelSwitchBackoffBase = time.Millisecond
	t.Cleanup(func() { sentinelSwitchBackoffBase = old })

	t.Run("cluster Get, node left the topology", func(t *testing.T) {
		cc, key, refresh := clusterLosingNode1(t)
		cc.beforeLostPrimaryCheck = func() { t.Error("the refusal took the lost-primary path, not rerouteRefused") }
		ctx := newInnerCloseCtx(t, refresh)
		v, err := cc.Get(ctx, key)
		if !ctx.fired.Load() {
			t.Fatal("the inner close did not run under the command")
		}
		if errors.Is(err, ErrClosed) {
			t.Fatalf("open ClusterClient: Get returned %v, which matches ErrClosed", err)
		}
		if err != nil || v != "from-m" {
			t.Fatalf("Get = %q, %v; want the new owner's value \"from-m\", nil", v, err)
		}
	})

	t.Run("cluster pipeline Get, node left the topology", func(t *testing.T) {
		cc, key, refresh := clusterLosingNode1(t)
		ctx := newInnerCloseCtx(t, refresh)
		p := cc.Pipeline()
		p.Get(key)
		vals, errs := p.Exec(ctx)
		if !ctx.fired.Load() {
			t.Fatal("the inner close did not run under the command")
		}
		if errors.Is(errs[0], ErrClosed) {
			t.Fatalf("open ClusterClient: pipeline Get returned %v, which matches ErrClosed", errs[0])
		}
		if errs[0] != nil || string(vals[0].Str) != "from-m" {
			t.Fatalf("pipeline Get = %q, %v; want the new owner's value \"from-m\", nil", vals[0].Str, errs[0])
		}
	})

	t.Run("cluster Get, ClusterClient closed", func(t *testing.T) {
		cc, key, _ := clusterLosingNode1(t)
		ctx := newInnerCloseCtx(t, func() { _ = cc.Close() })
		_, err := cc.Get(ctx, key)
		if !ctx.fired.Load() {
			t.Fatal("the close did not run under the command")
		}
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("closed ClusterClient: Get returned %v; want an error matching ErrClosed", err)
		}
	})

	t.Run("sentinel Get, failover to a new master", func(t *testing.T) {
		sc, toB := sentinelWithTwoMasters(t, "k")
		ctx := newInnerCloseCtx(t, func() { sc.handleSwitchMaster(toB) })
		v, err := sc.Get(ctx, "k")
		if !ctx.fired.Load() {
			t.Fatal("the failover did not run under the command")
		}
		if errors.Is(err, ErrClosed) {
			t.Fatalf("open SentinelClient: Get returned %v, which matches ErrClosed", err)
		}
		if err != nil || v != "from-b" {
			t.Fatalf("Get = %q, %v; want the new master's value \"from-b\", nil", v, err)
		}
	})

	t.Run("sentinel Get, failover dial failed", func(t *testing.T) {
		sc, _ := sentinelWithTwoMasters(t, "k")
		ctx := newInnerCloseCtx(t, func() { sc.handleSwitchMaster("mymaster 127.0.0.1 6379 127.0.0.1 1") })
		_, err := sc.Get(ctx, "k")
		if !ctx.fired.Load() {
			t.Fatal("the failover did not run under the command")
		}
		if errors.Is(err, ErrClosed) {
			t.Fatalf("open SentinelClient: Get returned %v, which matches ErrClosed", err)
		}
		if !errors.Is(err, ErrSentinelUnhealthy) {
			t.Fatalf("Get returned %v; want ErrSentinelUnhealthy", err)
		}
	})

	t.Run("sentinel Get, SentinelClient closed", func(t *testing.T) {
		sc, _ := sentinelWithTwoMasters(t, "k")
		ctx := newInnerCloseCtx(t, func() { _ = sc.Close() })
		_, err := sc.Get(ctx, "k")
		if !ctx.fired.Load() {
			t.Fatal("the close did not run under the command")
		}
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("closed SentinelClient: Get returned %v; want an error matching ErrClosed", err)
		}
	})
}
