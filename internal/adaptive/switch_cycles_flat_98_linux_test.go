//go:build linux

package adaptive

import (
	"context"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/capweight/capweighttest"
	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/epoll"
	"github.com/goceleris/celeris/internal/resource"
)

// Item 98, merge condition 6 (no hang, leak, race or unbounded flapping over
// many switch cycles) and the weight half of condition 5: hundreds of forced
// switches in a row, then the counts. TestSwitchCyclesWithLongLivedClasses98
// has the right counts but 8 cycles (each holds 2.5 s and waits for the
// controller); TestCapWeightCountsAreFlatOverManyCycles has 300 cycles but no
// engine; nothing counted descriptors, goroutines, rings and the members'
// weights over hundreds of real switches.
//
// The cycle is one forced switch: the engine it leaves pauses (its listeners
// linger at weight 0 beside the arriving engine's members, then close), the
// engine it enters resumes (listeners resumed inside the linger, or re-created
// after it). The pace mixes the two, with a linger shortened to 300 ms: five
// switches 80 to 120 ms apart (each lands inside the linger of the engine it
// resumes: the resume path, where a mark is cleared and nothing is re-created)
// and one 600 ms after the last (the engine it resumes has closed: the
// re-create path, where the mark went with the member). The test counts how
// many switches took each path and fails if either never happened.
//
// After the sixth switch (an even number: the start engine is active again)
// and after the last (the 300th, also even) the test waits until the model
// holds the active engine's members alone, none paused, and takes the counts.
// They must match, within a small fixed tolerance (the neighbouring cycle test's
// 4 descriptors and 20 goroutines, here 4 and 10; rings exactly), and the
// weights must be the weighting's: every member positive, the shares test and
// the mapping test pass. During the run every switch must LAND (the engine
// changes and AdaptiveSwitches moves by exactly one: no switch is quietly
// refused by the driver-FD freeze, the connection limit, the no-async-cancel
// hold or a resume abort), and at no point may the model hold a member at
// weight 0 that is not the zero of a pause, or every member at 0.

const (
	cycleSwitches98 = 300
	cycleLinger98   = 300 * time.Millisecond
)

// cyclePace98 is the wait after switch number i (counting from 1): five inside
// the linger, one beyond it and the workers' 100 ms wakeup.
var cyclePace98 = [6]time.Duration{
	80 * time.Millisecond, 120 * time.Millisecond, 80 * time.Millisecond,
	120 * time.Millisecond, 80 * time.Millisecond, 600 * time.Millisecond,
}

// counts98 is what the cycle test holds flat.
type counts98 struct{ fds, rings, goroutines int }

// sampleCounts98 reads the open descriptors (and, of them, the io_uring rings:
// the descriptors whose link names io_uring) and the goroutines. It fails, never
// skips, where /proc/self/fd cannot be read.
func sampleCounts98(t *testing.T) counts98 {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("no /proc/self/fd: %v", err)
	}
	c := counts98{fds: len(ents), goroutines: runtime.NumGoroutine()}
	for _, e := range ents {
		if link, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.Contains(link, "io_uring") {
			c.rings++
		}
	}
	return c
}

// settleCycles98 waits until key's model holds the n members of the active
// engine and none is paused, then lets the goroutines of the engines that left
// finish, and returns the model.
func settleCycles98(t *testing.T, key string, n int) []capweight.Member {
	t.Helper()
	capweighttest.WaitMembers(t, key, n)
	m := capweighttest.WaitPaused(t, key, 0, 0)
	time.Sleep(500 * time.Millisecond)
	return m
}

// checkModel98 is what holds at every instant of the run: a member that weighs
// 0 is the zero of a pause (Zeroed, and Paused), and not every member is
// zeroed.
func checkModel98(t *testing.T, i int, key string) {
	t.Helper()
	m, _, ok := capweight.Snapshot(key)
	if !ok {
		t.Fatalf("switch %d: %s is not registered", i, key)
	}
	paused, zeroed := 0, 0
	for _, x := range m {
		if x.Paused {
			paused++
		}
		if x.Zeroed {
			zeroed++
			if !x.Paused || x.Weight != 0 {
				t.Errorf("switch %d: member %+v is zeroed but not paused at weight 0", i, x)
			}
		}
		if paused > 0 && x.Weight == 0 && !x.Zeroed {
			t.Errorf("switch %d: member %+v weighs 0 and is not the zero of a pause: a member left at weight 0", i, x)
		}
	}
	if len(m) > 0 && zeroed == len(m) {
		t.Errorf("switch %d: every member of %+v weighs 0", i, m)
	}
}

// runSwitchCycles98 is the body of both tests below: e is a started adaptive
// engine (or a pair of epoll engines standing in for it) with its model under
// key, on which n members are the active engine's.
func runSwitchCycles98(t *testing.T, e *Engine, key, dial string, n int) {
	t.Helper()
	capweighttest.WaitMembers(t, key, n)
	if _, _, ok := capweight.Snapshot(key); !ok {
		t.Fatalf("%s is not registered: the weights below would be read from nothing", key)
	}
	start := e.switchesTotal.Load()
	rejected0, aborts0 := e.SwitchRejectedCount(), e.ResumeAborts()
	var (
		base               counts98
		resumes, recreates int
		slowest            time.Duration
		actives            [2]engine.Engine
	)
	wall := time.Now()
	for i := 1; i <= cycleSwitches98; i++ {
		if m, _, _ := capweight.Snapshot(key); len(m) > n {
			resumes++ // the engine this switch enters still lingers: its listeners resume
		} else {
			recreates++ // it has closed (or was never built): its listeners are re-created
		}
		from := e.ActiveEngine()
		t0 := time.Now()
		e.ForceSwitch()
		slowest = max(slowest, time.Since(t0))
		to := e.ActiveEngine()
		if got := e.switchesTotal.Load(); got != start+uint64(i) || to == from {
			if i == 1 {
				skipOrFailUpswitch662(t, "the first forced switch did not land (the standby did not come up here): active %v of %v, %d switches counted, want %d",
					to.Type(), from.Type(), got-start, i)
			}
			t.Fatalf("switch %d did not land: active %v (was %v), %d counted, want %d; rejected %d (was %d), resume aborts %d (was %d): "+
				"a refused switch is not a cycle", i, to.Type(), from.Type(), got-start, i, e.SwitchRejectedCount(), rejected0, e.ResumeAborts(), aborts0)
		}
		if i == 1 {
			actives = [2]engine.Engine{from, to}
		} else if to != actives[i%2] {
			t.Fatalf("switch %d landed on %v, not on the engine the cycle alternates to", i, to.Type())
		}
		checkModel98(t, i, key)
		time.Sleep(cyclePace98[(i-1)%6])
		if i == 6 {
			settleCycles98(t, key, n)
			base = sampleCounts98(t)
			t.Logf("after 6 switches (the baseline): fds=%d rings=%d goroutines=%d", base.fds, base.rings, base.goroutines)
		}
	}
	m := settleCycles98(t, key, n)
	end := sampleCounts98(t)
	t.Logf("after %d switches in %v: fds=%d rings=%d goroutines=%d (baseline fds=%d rings=%d goroutines=%d); %d resumed inside the linger, %d re-created; slowest ForceSwitch %v",
		cycleSwitches98, time.Since(wall).Round(time.Millisecond), end.fds, end.rings, end.goroutines, base.fds, base.rings, base.goroutines,
		resumes, recreates, slowest.Round(time.Millisecond))
	if resumes == 0 || recreates == 0 {
		t.Errorf("the switches took one path only (resumed inside the linger %d, re-created %d): the pace did not mix them", resumes, recreates)
	}
	if end.rings != base.rings {
		t.Errorf("rings %d, were %d after 6 switches: a ring leaked or was not released", end.rings, base.rings)
	}
	if end.fds > base.fds+4 {
		t.Errorf("descriptors %d, were %d after 6 switches", end.fds, base.fds)
	}
	if end.goroutines > base.goroutines+10 {
		t.Errorf("goroutines %d, were %d after 6 switches", end.goroutines, base.goroutines)
	}
	if got := e.SwitchRejectedCount(); got != rejected0 {
		t.Errorf("%d switch(es) refused during the cycles", got-rejected0)
	}
	if got := e.ResumeAborts(); got != aborts0 {
		t.Errorf("%d resume(s) aborted during the cycles", got-aborts0)
	}
	if got := e.Metrics().ErrorListenerRecreate; got != 0 {
		t.Errorf("%d listener re-create error(s): a resume lost a listener", got)
	}
	if gi, ok := capweight.Info(key); !ok || gi.Paused != 0 {
		t.Errorf("after the cycles the group is %+v (registered %v), want no paused member", gi, ok)
	}
	for _, x := range m {
		if x.Paused || x.Zeroed || x.Weight <= 0 {
			t.Errorf("after the cycles member %+v is paused or weighs %v: a member left at weight 0", x, x.Weight)
		}
	}
	capweighttest.Check(t, "after the switch cycles", key, dial, capWeightShares98)
}

// capWeightShares98 is the number of requests the shares test makes.
const capWeightShares98 = 1200

// TestSwitchCyclesKeepResourcesFlatAndWeightsBack98: 300 forced switches on the
// real adaptive engine (epoll and io_uring), with the controller frozen so that
// only the test switches. It skips, or fails under CELERIS_REQUIRE_UPSWITCH=1,
// where the io_uring standby cannot come up (skipOrFailUpswitch662, the
// package's one gate). On a host with little CPUs the capacities come from
// capweighttest.Capacities, as in the other capacity weighting tests.
func TestSwitchCyclesKeepResourcesFlatAndWeightsBack98(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	old := deferlinger.SetLinger(cycleLinger98)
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
	e.FreezeSwitching() // only the test switches
	runSwitchCycles98(t, e, e.cfg.Addr, dial, n)
}

// TestSwitchCyclesKeepResourcesFlatAndWeightsBackEpollPair98: the same body over
// a pair of epoll engines that share one address, with a real linger (the pair of
// the accept control tests runs with DisableDeferAccept, so its pause closes at
// once and nothing lingers). It needs no io_uring, so it runs in the Docker lane
// and anywhere: it shows the body runs and is judged for real, and it covers the
// epoll half of the resume and the re-create paths. Under a rig with no
// io_uring ring the ring count is 0 and stays 0.
func TestSwitchCyclesKeepResourcesFlatAndWeightsBackEpollPair98(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	old := deferlinger.SetLinger(cycleLinger98)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	cfg := resource.Config{
		Addr:     addr,
		Protocol: engine.HTTP1,
		// Two engines on one address, as the adaptive engine's sub-engines are.
		ReusePort: true,
	}.WithDefaults()
	if !cfg.CapacityWeighted() {
		t.Fatalf("the sub-engines' config does not weigh by capacity (ReusePort %v, engine %v): the weights below would be read from nothing",
			cfg.ReusePort, cfg.Engine)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	start := func() *epoll.Engine {
		eng, err := epoll.New(cfg, capweighttest.Handler{})
		if err != nil {
			cancel()
			t.Fatalf("epoll.New: %v", err)
		}
		wg.Go(func() { _ = eng.Listen(ctx) })
		for dl := time.Now().Add(10 * time.Second); eng.Addr() == nil; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(dl) {
				cancel()
				t.Fatal("epoll engine did not bind")
			}
		}
		return eng
	}
	primary, standby := start(), start()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	if err := standby.PauseAccept(); err != nil {
		t.Fatalf("standby PauseAccept: %v", err)
	}
	e := newFromEngines(primary, standby, newSyntheticSampler(), cfg)
	e.ctrl.cooldown = 0
	runSwitchCycles98(t, e, addr, primary.Addr().String(), n)
}
