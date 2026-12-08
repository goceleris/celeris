//go:build linux

package adaptive

import (
	"bytes"
	"fmt"
	"log/slog"
	"sync"
	"testing"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/capweight/capweighttest"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// The capacity weighting on the adaptive engine (internal/capweight): its two
// sub-engines' listeners are one SO_REUSEPORT group and one model. A switch
// has the arriving engine's listeners join the group the leaving engine's
// still hold (re-created, on the way back), and the leaving engine's leave it
// at the end of their linger. The mapping test runs in that overlap, when it
// is caught, and after each switch, in both directions; the shares test after
// each switch.

type capWeightLogs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *capWeightLogs) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *capWeightLogs) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestCapWeightAdaptiveFollowsTheSwitch(t *testing.T) {
	allowed := capweighttest.Capacities(t)
	n := len(allowed)
	logs := &capWeightLogs{}
	e, err := New(resource.Config{
		Addr:      "127.0.0.1:0",
		Protocol:  engine.HTTP1,
		Logger:    slog.New(slog.NewTextHandler(logs, nil)),
		Resources: resource.Resources{Workers: n},
	}, capweighttest.Handler{}, nil)
	if err != nil {
		skipOrFailUpswitch662(t, "adaptive.New unsupported here: %v", err)
	}
	dial, stop := listenAndAwaitBind890(t, e)
	defer stop()
	key := e.cfg.Addr
	capweighttest.WaitMembers(t, key, n)
	start := e.ActiveEngine().Type()
	capweighttest.Check(t, fmt.Sprintf("start on %v", start), key, dial, 1200)

	for range 2 {
		from := e.ActiveEngine().Type()
		to := otherEngine(from)
		before, _, _ := capweight.Snapshot(key)
		leaving := map[int]bool{}
		for _, x := range before {
			leaving[x.TID] = true
		}
		forceSwitchTo(t, e, to)
		// The leaving engine lingers about 1.5 s with its listeners open:
		// the group holds both engines' loops, each CPU's capacity split
		// between its two. The connections its listeners accept are handed
		// to the arriving engine, so for its indices the check is that the
		// connection is served; the arriving engine's indices are exact.
		if m, _, _ := capweight.Snapshot(key); len(m) == 2*n {
			capweighttest.CheckMappingHandedOver(t, fmt.Sprintf("overlap of the switch %v to %v", from, to), key, dial, leaving)
		} else {
			t.Logf("switch %v to %v: the overlap was not caught (%d members)", from, to, len(m))
		}
		capweighttest.WaitMembers(t, key, n)
		capweighttest.Check(t, fmt.Sprintf("after the switch %v to %v", from, to), key, dial, 1200)
	}
	if c := bytes.Count([]byte(logs.String()), []byte("new connections shared by CPU capacity")); c < 2 {
		t.Errorf("%d Info lines with the shares, want one per sub-engine: %s", c, logs.String())
	}
}

// TestCapWeightAdaptiveReusePortIsOff: the caller's ReusePort turns the
// weighting off for both sub-engines, although the adaptive engine sets
// ReusePort on them for its own switch.
func TestCapWeightAdaptiveReusePortIsOff(t *testing.T) {
	capweighttest.Capacities(t)
	e, err := New(resource.Config{
		Addr:      "127.0.0.1:0",
		Protocol:  engine.HTTP1,
		ReusePort: true,
		Resources: resource.Resources{Workers: 2},
	}, capweighttest.Handler{}, nil)
	if err != nil {
		skipOrFailUpswitch662(t, "adaptive.New unsupported here: %v", err)
	}
	if e.cfg.CapacityWeighted() {
		t.Fatal("the sub-engines' config weighs by capacity with the caller's ReusePort set")
	}
	dial, stop := listenAndAwaitBind890(t, e)
	defer stop()
	if _, _, ok := capweight.Snapshot(e.cfg.Addr); ok {
		t.Fatal("the address is registered")
	}
	if _, err := capweighttest.Get(dial, "/"); err != nil {
		t.Fatalf("request: %v", err)
	}
}

// TestCapWeightAdaptiveSubEnginesWeighByDefault: without the caller's
// ReusePort the sub-engines' config weighs by capacity, although it carries
// the ReusePort the adaptive engine sets for its switch.
func TestCapWeightAdaptiveSubEnginesWeighByDefault(t *testing.T) {
	e, err := New(resource.Config{
		Addr:      "127.0.0.1:0",
		Protocol:  engine.HTTP1,
		Resources: resource.Resources{Workers: 2},
	}, capweighttest.Handler{}, nil)
	if err != nil {
		skipOrFailUpswitch662(t, "adaptive.New unsupported here: %v", err)
	}
	if !e.cfg.ReusePort || !e.cfg.CapacityWeighted() {
		t.Fatalf("sub-engine config ReusePort %v, weighted %v: want both true", e.cfg.ReusePort, e.cfg.CapacityWeighted())
	}
	e.releasePortHold()
}
