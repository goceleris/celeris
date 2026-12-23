//go:build linux

package adaptive

import (
	"bytes"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/capweight/capweighttest"
	"github.com/goceleris/celeris/internal/deferlinger"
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
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	logs := &capWeightLogs{}
	e, err := New(resource.Config{
		Addr:     "127.0.0.1:0",
		Protocol: engine.HTTP1,
		Logger:   slog.New(slog.NewTextHandler(logs, nil)),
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
		Addr:     "127.0.0.1:0",
		Protocol: engine.HTTP1,
	}, capweighttest.Handler{}, nil)
	if err != nil {
		skipOrFailUpswitch662(t, "adaptive.New unsupported here: %v", err)
	}
	if !e.cfg.ReusePort || !e.cfg.CapacityWeighted() {
		t.Fatalf("sub-engine config ReusePort %v, weighted %v: want both true", e.cfg.ReusePort, e.cfg.CapacityWeighted())
	}
	e.releasePortHold()
}

// TestCapWeightAdaptiveAbandonedPauseGivesTheWeightBack (fix A of item 98,
// exit path B2): a switch to the lazy io_uring standby that finds a driver FD
// registered during the build aborts, and pauses the FRESH engine (it lingers
// about 1.5 s, listeners open) while the old engine stays active. The fresh
// engine's members weigh 0 while the active engine's do not, and a second
// switch inside the linger resumes them: their weights are positive again and the
// shares are the weighting's. It needs a real io_uring standby: it skips where the
// engine cannot start one (Docker Desktop, the CI runners' memlock).
func TestCapWeightAdaptiveAbandonedPauseGivesTheWeightBack(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	old := deferlinger.SetLinger(4 * time.Second)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
	e, err := New(resource.Config{
		Addr:     "127.0.0.1:0",
		Protocol: engine.HTTP1,
	}, capweighttest.Handler{}, nil)
	if err != nil {
		skipOrFailUpswitch662(t, "adaptive.New unsupported here: %v", err)
	}
	dial, stop := listenAndAwaitBind890(t, e)
	defer stop()
	key := e.cfg.Addr
	capweighttest.WaitMembers(t, key, n)
	if e.ActiveEngine().Type() != engine.Epoll {
		t.Skipf("PREMISE: the run starts on %v, this test starts on epoll", e.ActiveEngine().Type())
	}
	epollSet := map[int]bool{}
	before, _, _ := capweight.Snapshot(key)
	for _, x := range before {
		epollSet[x.TID] = true
	}

	// A driver registers while the standby is being built: the switch aborts and
	// pauses the fresh io_uring engine.
	e.mu.Lock()
	build := e.buildStandby
	registered := false
	e.buildStandby = func() (engine.Engine, error) {
		eng, err := build()
		if err == nil {
			e.acquireDriverFD()
			registered = true
		}
		return eng, err
	}
	e.mu.Unlock()
	e.ForceSwitch()
	if registered {
		e.releaseDriverFD()
	}
	e.mu.Lock()
	iou := e.secondary
	e.mu.Unlock()
	if !registered || iou == nil {
		skipOrFailUpswitch662(t, "the io_uring standby was not built here")
	}
	if got := e.ActiveEngine().Type(); got != engine.Epoll {
		t.Fatalf("the aborted switch left %v active, want epoll", got)
	}
	m := capweighttest.WaitMembers(t, key, n+iou.Metrics().Workers)
	for _, x := range m {
		if epollSet[x.TID] {
			if x.Paused || x.Weight <= 0 {
				t.Errorf("the active engine's member %+v is paused or weighs 0", x)
			}
		} else if !x.Paused || !x.Zeroed || x.Weight != 0 {
			t.Errorf("the abandoned engine's member %+v is not paused at weight 0", x)
		}
	}

	// The second switch, inside the linger, resumes the fresh engine: its weights
	// are back, and the engine that left lingers at weight 0 in its turn.
	forceSwitchTo(t, e, engine.IOUring)
	capweighttest.WaitPaused(t, key, n, n)
	m = capweighttest.WaitMembers(t, key, len(m))
	for _, x := range m {
		if !epollSet[x.TID] && (x.Paused || x.Weight <= 0) {
			t.Errorf("the resumed engine's member %+v is paused or weighs 0", x)
		}
	}
	// When the lingering engine has left, every member weighs, none is paused.
	iouN := len(m) - n
	capweighttest.WaitMembers(t, key, iouN)
	m = capweighttest.WaitPaused(t, key, 0, 0)
	for _, x := range m {
		if x.Weight <= 0 {
			t.Errorf("after the switch member %+v weighs %v: a member left at weight 0", x, x.Weight)
		}
	}
	capweighttest.Check(t, "after the abandoned pause and the switch that used it", key, dial, 1200)
}
