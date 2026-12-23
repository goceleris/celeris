//go:build linux

package iouring

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/capweight/capweighttest"
	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/platform"
	"github.com/goceleris/celeris/internal/resource"
)

// Item 98, fix A, row 5 of the merge conditions on the io_uring engine: every
// exit from a pause gives the member's weight back, or removes the member, and
// no member is left at weight 0. The epoll engine has a named test for each
// exit (capweight_pause_linux_test.go); these are the io_uring ones for what
// the one test of resume before the deadline does not reach: the cancel of
// Listen's context while the workers linger at weight 0, the same after
// Engine.Shutdown (the graceful drain), a worker's exit at weight 0, and the
// deadline that closes a lingering listener, with the re-create after it.
//
// Like the neighbouring tests they need one worker per CPU that is not little:
// they skip, through startCapWeight (the one place that skips), where the host
// cannot start them, and fail instead under CELERIS_REQUIRE_IOURING_WORKERS=1.
// The cluster and the CI step "capacity weighting, every engine" run them.
// Their names start with TestCapWeightIOUring, so that step and the cluster's
// -run '^TestCapWeight' pick them up.

// holdGroup98 keeps key's model alive after the engine's own registration has
// ended: Registration.End drops the whole group when the last registration ends,
// so a test that looks at the model after Listen returned would find it empty
// whether or not the workers called capweight.Leave. With this second
// registration the group survives Listen, and a member a worker failed to
// leave stays in it for the test to see. It returns the function that ends it.
func holdGroup98(t *testing.T, key string, loopCPUs []int) (release func()) {
	t.Helper()
	r := capweight.Register(key, platform.CPUPlan{CPUs: loopCPUs[:2]}, true, nil, "test")
	if r == nil {
		t.Fatal("capweight.Register returned nil for the test's holding registration")
	}
	t.Cleanup(r.End)
	return r.End
}

// onlyStandIn98 checks the model after the engine's Listen has returned (the
// group is held by holdGroup98): the stand-in is the one member and it is not
// paused. A worker that did not leave the group would
// still be in it (nobody sweeps in this window), with its mark.
func onlyStandIn98(t *testing.T, what, key string, in *capweighttest.StandIn) {
	t.Helper()
	m, _, ok := capweight.Snapshot(key)
	if !ok {
		t.Fatalf("%s: the group of %s is gone although the test holds a registration", what, key)
	}
	if len(m) != 1 || m[0].FD != in.FD() || m[0].Paused || m[0].Zeroed {
		t.Errorf("%s: the model holds %+v, want only the stand-in (fd %d), not paused: a worker was left in the group or its mark was left", what, m, in.FD())
	}
	if gi, _ := capweight.Info(key); gi.Paused != 0 {
		t.Errorf("%s: the group is %+v, want no paused member", what, gi)
	}
}

// pauseAtWeightZero98 starts an engine with its workers lingering at weight 0
// beside a stand-in (a member that is not paused), and returns what the tests
// below need. The linger is long, so the workers are still lingering when the
// test acts.
func pauseAtWeightZero98(t *testing.T, linger time.Duration) (e *Engine, key, dial string, n int, loopCPUs []int, in *capweighttest.StandIn, stop func(), release func()) {
	t.Helper()
	_, loopCPUs = capweighttest.Capacities(t)
	n = capweighttest.Loops(loopCPUs)
	old := deferlinger.SetLinger(linger)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
	e, key, dial, _, stop = startCapWeight(t, resource.Config{}, n)
	capweighttest.WaitMembers(t, key, n)
	release = holdGroup98(t, key, loopCPUs)
	in = capweighttest.NewStandIn(t, key, dial, loopCPUs[0])
	capweighttest.WaitMembers(t, key, n+1)
	e.BeginPauseAccept()
	// A worker sees the pause at its next ring wakeup, up to 100 ms.
	m := capweighttest.WaitPaused(t, key, n, n)
	for _, x := range m {
		if x.Paused && x.Weight != 0 {
			t.Fatalf("premise: a paused worker weighs %v, want 0 beside a member that serves", x.Weight)
		}
	}
	return e, key, dial, n, loopCPUs, in, stop, release
}

// TestCapWeightIOUringCancelDuringTheLingerLeavesNothing98: exit E4 of the
// design on io_uring. Listen's context is cancelled (a cancel of the server's
// context with no Engine.Shutdown) while every worker lingers at weight 0: the
// workers leave the group (stopAccepting or shutdown call capweight.Leave), so
// when Listen has returned the model holds the stand-in alone, not paused. If either Leave were dropped the members would still be in the
// held group, paused, and the test fails (onlyStandIn98).
func TestCapWeightIOUringCancelDuringTheLingerLeavesNothing98(t *testing.T) {
	_, key, _, _, _, in, stop, release := pauseAtWeightZero98(t, 30*time.Second)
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

// TestCapWeightIOUringShutdownDuringTheLingerLeavesNothing98: exit E4 through
// Engine.Shutdown (Server.Shutdown's path: shutdownBegun and the drain budget
// are set, then Listen's context is cancelled), which sends the workers through
// the graceful drain (drainQueueAtShutdown) before they leave the group. The
// same end state as the cancel alone.
func TestCapWeightIOUringShutdownDuringTheLingerLeavesNothing98(t *testing.T) {
	e, key, _, _, _, in, stop, release := pauseAtWeightZero98(t, 30*time.Second)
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

// TestCapWeightIOUringWorkerExitWhileWeightZero98: exit E5 on io_uring. A
// worker whose goroutine ends (runtime.Goexit from a handler, celeris#848)
// while it lingers at weight 0 leaves the group through leaveGroupAfterExit: it
// is gone from the model at once (WaitMembers after the exit, before any
// resume), the other workers keep their mark, and the resume gives the weights
// of the rest back, none left at 0.
func TestCapWeightIOUringWorkerExitWhileWeightZero98(t *testing.T) {
	e, key, dial, n, _, in, _, _ := pauseAtWeightZero98(t, 20*time.Second)
	gone := capweighttest.Exit(t, key, dial, 0)
	// The worker's leave is not waited for by anything but this: the model must
	// lose the member although the engine is still paused.
	m := capweighttest.WaitMembers(t, key, n)
	for _, x := range m {
		if x.TID == gone {
			t.Fatalf("the worker that exited (thread %d) is still in the model %v", gone, m)
		}
	}
	m = capweighttest.WaitPaused(t, key, n-1, n-1)
	for _, x := range m {
		if !x.Paused && x.FD != in.FD() {
			t.Errorf("member %+v is neither paused nor the stand-in", x)
		}
	}
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	m = capweighttest.WaitPaused(t, key, 0, 0)
	for _, x := range m {
		if x.Weight <= 0 {
			t.Errorf("after the resume member %+v weighs %v: a member left at weight 0", x, x.Weight)
		}
	}
	in.Close()
	capweighttest.WaitMembers(t, key, n-1)
	capweighttest.Check(t, "resume after a worker's exit at weight 0", key, dial, capWeightShares)
}

// TestCapWeightIOUringLingerDeadlineClosesAndTheResumeRecreates98: exits E1 and
// E3 with the mark set, which TestCapWeightIOUringFollowsEveryChange does not
// reach (it runs with DisableDeferAccept: the pause closes at once and the
// mark is never set). With no member to serve in the group every worker is
// paused and none weighs 0 (all-paused rule): the engine still serves. At the
// deadline each worker closes and leaves (members 0); the resume re-creates the
// listeners as new members with no mark and the weights the model gives.
func TestCapWeightIOUringLingerDeadlineClosesAndTheResumeRecreates98(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	old := deferlinger.SetLinger(1200 * time.Millisecond)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
	e, key, dial, _, _ := startCapWeight(t, resource.Config{}, n)
	capweighttest.WaitMembers(t, key, n)
	capweighttest.Check(t, "start", key, dial, capWeightShares)

	e.BeginPauseAccept()
	m := capweighttest.WaitPaused(t, key, n, 0)
	for _, x := range m {
		if x.Zeroed || x.Weight <= 0 {
			t.Errorf("every worker paused: member %+v weighs %v, want the normal weight (none at 0)", x, x.Weight)
		}
	}
	for i := range 20 {
		if _, err := capweighttest.Get(dial, "/"); err != nil {
			t.Fatalf("request %d with every worker lingering: %v", i, err)
		}
	}
	// The deadline: every worker closes its listener and leaves the group.
	capweighttest.WaitMembers(t, key, 0)
	if c := capweight.Totals(); c.Members != 0 || c.Programs != 0 {
		t.Errorf("after the linger the package holds %+v, want no member and no program", c)
	}

	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	// A parked worker may see the resume up to a second late.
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

// TestCapWeightIOUringFailedRecreateLeavesNoMemberAndRecovers98: exit E8. A pause that ran
// to its close and a resume whose listener re-create fails (the engine's listen
// fault seam, as the resume tests use it) leaves no member in the model, paused
// or not: the workers that cannot listen are not in the group, so none is left at
// a weight, and when the fault is lifted the retry puts them back as members
// with no mark and the weights of the model.
func TestCapWeightIOUringFailedRecreateLeavesNoMemberAndRecovers98(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	oldBase, oldMax := listenRetryBase, listenRetryMax
	listenRetryBase, listenRetryMax = 80*time.Millisecond, 160*time.Millisecond
	t.Cleanup(func() { listenRetryBase, listenRetryMax = oldBase, oldMax })
	old := deferlinger.SetLinger(600 * time.Millisecond)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
	e, key, dial, _, _ := startCapWeight(t, resource.Config{}, n)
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
