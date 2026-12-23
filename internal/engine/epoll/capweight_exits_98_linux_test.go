//go:build linux

package epoll

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/capweight/capweighttest"
	"github.com/goceleris/celeris/internal/platform"
	"github.com/goceleris/celeris/internal/resource"
)

// Item 98, fix A, row 5 of the merge conditions: the epoll twins of the new
// io_uring tests of the exits from a pause (see capweight_exits_98_linux_test.go
// in internal/engine/iouring). Three differ from what this package had:
//
//   - the cancel of Listen's context while the loops linger at weight 0, read
//     with a second registration that keeps the group alive after Listen has
//     returned, so that a loop that did not call capweight.Leave leaves its
//     member (and its mark) in the model for the test to find
//     (TestCapWeightEpollCancelDuringTheLingerLeavesNothing reads "the address
//     is not registered", which Registration.End gives whether or not the loops
//     left);
//   - the same after Engine.Shutdown (the graceful drain);
//   - the engine-level all-paused case: with no member to serve, every loop
//     lingers at its normal weight and the engine still serves, and the
//     deadline then closes and the resume re-creates them.
//
// They run in the Docker lane (epoll), which is where the mutation of the
// restore lines is shown to fail them.

// holdGroup98 keeps key's model alive after the engine's own registration has
// ended (Registration.End drops the group when the last registration ends).
func holdGroup98(t *testing.T, key string, loopCPUs []int) (release func()) {
	t.Helper()
	r := capweight.Register(key, platform.CPUPlan{CPUs: loopCPUs[:2]}, true, nil, "test")
	if r == nil {
		t.Fatal("capweight.Register returned nil for the test's holding registration")
	}
	t.Cleanup(r.End)
	return r.End
}

// onlyStandIn98 checks the model after Listen has returned: the stand-in is the
// one member and is not paused.
func onlyStandIn98(t *testing.T, what, key string, in *capweighttest.StandIn) {
	t.Helper()
	m, _, ok := capweight.Snapshot(key)
	if !ok {
		t.Fatalf("%s: the group of %s is gone although the test holds a registration", what, key)
	}
	if len(m) != 1 || m[0].FD != in.FD() || m[0].Paused || m[0].Zeroed {
		t.Errorf("%s: the model holds %+v, want only the stand-in (fd %d), not paused: a loop was left in the group or its mark was left", what, m, in.FD())
	}
	if gi, _ := capweight.Info(key); gi.Paused != 0 {
		t.Errorf("%s: the group is %+v, want no paused member", what, gi)
	}
}

// pauseAtWeightZero98 starts an engine whose loops linger at weight 0 beside a
// stand-in.
func pauseAtWeightZero98(t *testing.T, linger time.Duration) (e *Engine, key string, in *capweighttest.StandIn, stop func(), release func()) {
	t.Helper()
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	longLinger(t, linger)
	e, key, dial, _, stop := startCapWeight(t, resource.Config{})
	capweighttest.WaitMembers(t, key, n)
	release = holdGroup98(t, key, loopCPUs)
	in = capweighttest.NewStandIn(t, key, dial, loopCPUs[0])
	capweighttest.WaitMembers(t, key, n+1)
	e.BeginPauseAccept()
	m := capweighttest.WaitPaused(t, key, n, n)
	for _, x := range m {
		if x.Paused && x.Weight != 0 {
			t.Fatalf("premise: a paused loop weighs %v, want 0 beside a member that serves", x.Weight)
		}
	}
	return e, key, in, stop, release
}

// TestCapWeightEpollCancelDuringTheLingerHoldsNoMember98: exit E4. Listen's
// context is cancelled while every loop lingers at weight 0: the loops leave
// the group (shutdown and closeListenerNow call capweight.Leave), so when
// Listen has returned the held model holds the stand-in alone, not paused.
func TestCapWeightEpollCancelDuringTheLingerHoldsNoMember98(t *testing.T) {
	_, key, in, stop, release := pauseAtWeightZero98(t, 30*time.Second)
	t0 := time.Now()
	stop()
	if d := time.Since(t0); d > 10*time.Second {
		t.Errorf("Listen took %v to return after the cancel of a lingering engine", d)
	}
	onlyStandIn98(t, "after the cancel of a lingering engine", key, in)
	in.Close()
	release()
	if c := capweight.Totals(); c.Members != 0 || c.Programs != 0 || c.Groups != 0 {
		t.Errorf("after the cancel the package holds %+v", c)
	}
}

// TestCapWeightEpollShutdownDuringTheLingerHoldsNoMember98: exit E4 through
// Engine.Shutdown then the cancel (Server.Shutdown's path, the graceful drain).
func TestCapWeightEpollShutdownDuringTheLingerHoldsNoMember98(t *testing.T) {
	e, key, in, stop, release := pauseAtWeightZero98(t, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := e.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	t0 := time.Now()
	stop()
	if d := time.Since(t0); d > 10*time.Second {
		t.Errorf("Listen took %v to return after Shutdown and the cancel of a lingering engine", d)
	}
	onlyStandIn98(t, "after Shutdown of a lingering engine", key, in)
	in.Close()
	release()
	if c := capweight.Totals(); c.Members != 0 || c.Programs != 0 || c.Groups != 0 {
		t.Errorf("after Shutdown the package holds %+v", c)
	}
}

// TestCapWeightEpollLingerDeadlineClosesAndTheResumeRecreates98: exits E1 and
// E3 at engine level with the mark set, and the all-paused rule (E10): with no
// member that serves every loop is paused and none weighs 0, and the engine
// still serves; at the deadline each loop closes and leaves; the resume
// re-creates the listeners as new members with no mark and the model's weights.
func TestCapWeightEpollLingerDeadlineClosesAndTheResumeRecreates98(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	longLinger(t, 1200*time.Millisecond)
	e, key, dial, _, _ := startCapWeight(t, resource.Config{})
	capweighttest.WaitMembers(t, key, n)
	capweighttest.Check(t, "start", key, dial, capWeightShares)

	e.BeginPauseAccept()
	m := capweighttest.WaitPaused(t, key, n, 0)
	for _, x := range m {
		if x.Zeroed || x.Weight <= 0 {
			t.Errorf("every loop paused: member %+v weighs %v, want the normal weight (none at 0)", x, x.Weight)
		}
	}
	for i := range 20 {
		if _, err := capweighttest.Get(dial, "/"); err != nil {
			t.Fatalf("request %d with every loop lingering: %v", i, err)
		}
	}
	capweighttest.WaitMembers(t, key, 0)
	if c := capweight.Totals(); c.Members != 0 || c.Programs != 0 {
		t.Errorf("after the linger the package holds %+v, want no member and no program", c)
	}

	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	capweighttest.WaitMembers(t, key, n)
	m = capweighttest.WaitPaused(t, key, 0, 0)
	for _, x := range m {
		if x.Weight <= 0 {
			t.Errorf("after the re-create member %+v weighs %v: a member left at weight 0", x, x.Weight)
		}
	}
	capweighttest.Check(t, "listeners re-created after a pause that closed them with the mark set", key, dial, capWeightShares)
	if c := capweight.Totals(); c.Members != n {
		t.Errorf("package holds %+v, want %d members", c, n)
	}
}

// TestCapWeightEpollFailedRecreateLeavesNoMemberAndRecovers98: exit E8. A pause that ran
// to its close and a resume whose listener re-create fails (the engine's listen
// fault seam, as the resume tests use it) leaves no member in the model, paused
// or not: the loops that cannot listen are not in the group, so none is left at
// a weight, and when the fault is lifted the retry puts them back as members
// with no mark and the weights of the model.
func TestCapWeightEpollFailedRecreateLeavesNoMemberAndRecovers98(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	oldBase, oldMax := listenRetryBase, listenRetryMax
	listenRetryBase, listenRetryMax = 80*time.Millisecond, 160*time.Millisecond
	t.Cleanup(func() { listenRetryBase, listenRetryMax = oldBase, oldMax })
	longLinger(t, 600*time.Millisecond)
	e, key, dial, _, _ := startCapWeight(t, resource.Config{})
	capweighttest.WaitMembers(t, key, n)

	e.BeginPauseAccept()
	capweighttest.WaitPaused(t, key, n, 0)
	capweighttest.WaitMembers(t, key, 0)

	var fail atomic.Bool
	fail.Store(true)
	f := func(int) error {
		if fail.Load() {
			return errors.New("injected")
		}
		return nil
	}
	listenFault.Store(&f)
	t.Cleanup(func() { listenFault.Store(nil) })
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	if !eventually98(10*time.Second, func() bool { return e.LacksListener() }) {
		t.Fatalf("resumed with every listen failing: count %d, lacks %v, want 0 and true", e.ListenerCount(), e.LacksListener())
	}
	// Let the retries fail a few times: nothing joins the group, nothing is marked.
	time.Sleep(500 * time.Millisecond)
	if m, _, ok := capweight.Snapshot(key); !ok || len(m) != 0 {
		t.Errorf("with every re-create failing the model holds %+v (registered %v), want no member", m, ok)
	}
	if c := capweight.Totals(); c.Members != 0 || c.Programs != 0 {
		t.Errorf("with every re-create failing the package holds %+v, want no member and no program", c)
	}

	fail.Store(false)
	capweighttest.WaitMembers(t, key, n)
	m := capweighttest.WaitPaused(t, key, 0, 0)
	for _, x := range m {
		if x.Weight <= 0 {
			t.Errorf("after the retries member %+v weighs %v: a member left at weight 0", x, x.Weight)
		}
	}
	capweighttest.Check(t, "listeners re-created after failed attempts", key, dial, capWeightShares)
}
