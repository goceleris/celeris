//go:build linux

package iouring

import (
	"math"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/capweight/capweighttest"
	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/resource"
)

// Fix A of item 98 on the io_uring engine (see the epoll test of the same
// name for the design): the workers of a paused engine weigh 0 while a member
// that is not paused serves, and the resume before the deadline gives their
// weights back. These tests need a real io_uring and one worker per CPU that is
// not little: they skip where startCapWeight does (the cluster runs them).
func TestCapWeightIOUringPausedWorkersWeighZeroAndResumeBeforeTheDeadline(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	old := deferlinger.SetLinger(20 * time.Second)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
	e, key, dial, _, _ := startCapWeight(t, resource.Config{}, n)
	capweighttest.WaitMembers(t, key, n)
	capweighttest.Check(t, "start", key, dial, capWeightShares)
	in := capweighttest.NewStandIn(t, key, dial, loopCPUs[0])
	capweighttest.WaitMembers(t, key, n+1)

	e.BeginPauseAccept()
	// A worker sees the pause at its next ring wakeup, up to 100 ms.
	capweighttest.WaitPaused(t, key, n, n)
	const k = 300
	closeAll := capweighttest.Dials(t, dial, k)
	got := in.Accepted()
	for dl := time.Now().Add(3 * time.Second); got < k && time.Now().Before(dl); got = in.Accepted() {
		time.Sleep(5 * time.Millisecond)
	}
	if got != k {
		t.Errorf("the stand-in accepted %d of %d connections while every worker weighs 0", got, k)
	}
	closeAll()
	before := in.Accepted()

	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	m := capweighttest.WaitPaused(t, key, 0, 0)
	if len(m) != n+1 {
		t.Fatalf("the resume before the deadline changed the group: %d members, want %d", len(m), n+1)
	}
	var sum, ws float64
	for _, x := range m {
		if x.Weight <= 0 {
			t.Errorf("after the resume member %+v weighs %v: a member left at weight 0", x, x.Weight)
		}
		sum += x.Weight
		if x.FD == in.FD() {
			ws = x.Weight
		}
	}
	closeAll = capweighttest.Dials(t, dial, 900)
	time.Sleep(300 * time.Millisecond)
	share := float64(in.Accepted()-before) / 900
	p := ws / sum
	if tol := 5 * math.Sqrt(p*(1-p)/900); math.Abs(share-p) > tol {
		t.Errorf("after the resume the stand-in took %.4f of the connections, want %.4f within %.4f", share, p, tol)
	}
	closeAll()
	in.Close()
	capweighttest.WaitMembers(t, key, n)
	capweighttest.Check(t, "resume before the deadline", key, dial, capWeightShares)
	if c := capweight.Totals(); c.Members != n {
		t.Errorf("package holds %+v, want %d members", c, n)
	}
}
