//go:build linux

package epoll

import (
	"errors"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/capweight/capweighttest"
	"github.com/goceleris/celeris/internal/deferlinger"
	"github.com/goceleris/celeris/internal/resource"
)

// Fix A of item 98 on the epoll engine: a loop that has begun a pause linger
// weighs 0 in the SO_REUSEPORT program while another member of the group is
// not paused, and its weight is back at every exit of the pause. The member
// that is not paused is a capweighttest.StandIn: a listener of the group that is
// not the engine's, standing for the incoming engine of an adaptive switch
// (the adaptive tests with a real io_uring engine are the cluster's).

// longLinger makes a pause linger for d (the default 1.5 s is short for a test
// that has to look at the lingering group).
func longLinger(t *testing.T, d time.Duration) {
	t.Helper()
	old := deferlinger.SetLinger(d)
	t.Cleanup(func() { deferlinger.SetLinger(old) })
}

// waitAccepted waits until the stand-in has accepted want connections in all.
func waitAccepted(t *testing.T, s *capweighttest.StandIn, want int) int {
	t.Helper()
	got := s.Accepted()
	for dl := time.Now().Add(3 * time.Second); got < want && time.Now().Before(dl); got = s.Accepted() {
		time.Sleep(5 * time.Millisecond)
	}
	return got
}

// TestCapWeightEpollPausedLoopsWeighZeroAndResumeBeforeTheDeadline: E1/E2 of
// the design. The loops of a paused engine weigh 0 while a member that is not
// paused serves (every new connection goes to it), the pause withdrawn before
// its deadline gives the weights back (positive, the shares the weighting
// gives), and the group is the same group (no listener was re-created).
func TestCapWeightEpollPausedLoopsWeighZeroAndResumeBeforeTheDeadline(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	longLinger(t, 20*time.Second)
	e, key, dial, _, _ := startCapWeight(t, resource.Config{})
	capweighttest.WaitMembers(t, key, n)
	capweighttest.Check(t, "start", key, dial, capWeightShares)
	_, gen0, _ := capweight.Snapshot(key)

	in := capweighttest.NewStandIn(t, key, dial, loopCPUs[0])
	capweighttest.WaitMembers(t, key, n+1)

	e.BeginPauseAccept()
	m := capweighttest.WaitPaused(t, key, n, n)
	for _, x := range m {
		if x.Paused && x.Weight != 0 {
			t.Errorf("a paused loop weighs %v", x.Weight)
		}
		if !x.Paused && x.Weight <= 0 {
			t.Errorf("the member that serves weighs %v", x.Weight)
		}
	}
	const k = 300
	closeAll := capweighttest.Dials(t, dial, k)
	if got := waitAccepted(t, in, k); got != k {
		t.Errorf("the stand-in accepted %d of %d connections while every loop weighs 0", got, k)
	}
	closeAll()
	before := in.Accepted()

	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	m = capweighttest.WaitPaused(t, key, 0, 0)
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
	got := float64(in.Accepted()-before) / 900
	p := ws / sum
	if tol := 5 * math.Sqrt(p*(1-p)/900); math.Abs(got-p) > tol {
		t.Errorf("after the resume the stand-in took %.4f of the connections, want %.4f within %.4f", got, p, tol)
	}
	closeAll()

	in.Close()
	capweighttest.WaitMembers(t, key, n)
	if _, gen1, _ := capweight.Snapshot(key); gen1 == gen0 {
		t.Errorf("the generation did not move over a pause and a resume")
	}
	capweighttest.Check(t, "resume before the deadline", key, dial, capWeightShares)
}

// TestCapWeightEpollCancelDuringTheLingerLeavesNothing: E4. The engine is
// cancelled (Server.Shutdown's path) while its loops linger at weight 0: the
// group and the programs are gone, and the package holds no member.
func TestCapWeightEpollCancelDuringTheLingerLeavesNothing(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	longLinger(t, 30*time.Second)
	e, key, dial, _, stop := startCapWeight(t, resource.Config{})
	capweighttest.WaitMembers(t, key, n)
	in := capweighttest.NewStandIn(t, key, dial, loopCPUs[0])
	capweighttest.WaitMembers(t, key, n+1)
	e.BeginPauseAccept()
	capweighttest.WaitPaused(t, key, n, n)
	t0 := time.Now()
	stop()
	if d := time.Since(t0); d > 10*time.Second {
		t.Errorf("Listen took %v to return after the cancel of a lingering engine", d)
	}
	m, _, ok := capweight.Snapshot(key)
	if ok {
		t.Errorf("the address is still registered after Listen returned: %+v", m)
	}
	in.Close()
	if c := capweight.Totals(); c.Members != 0 || c.Programs != 0 || c.Groups != 0 {
		t.Errorf("after the cancel the package holds %+v", c)
	}
}

// TestCapWeightEpollListenerRecreatedHasNoMark: E3. A pause that runs to its
// close and a resume re-create every listener: the new members carry no mark,
// and the shares are the weighting's.
func TestCapWeightEpollListenerRecreatedHasNoMark(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	longLinger(t, 300*time.Millisecond)
	e, key, dial, _, _ := startCapWeight(t, resource.Config{})
	capweighttest.WaitMembers(t, key, n)
	if err := e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	capweighttest.WaitMembers(t, key, 0)
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	capweighttest.WaitMembers(t, key, n)
	capweighttest.WaitPaused(t, key, 0, 0)
	capweighttest.Check(t, "listeners re-created after a pause that closed them", key, dial, capWeightShares)
	if c := capweight.Totals(); c.Members != n {
		t.Errorf("package holds %+v, want %d members", c, n)
	}
}

// TestCapWeightEpollLoopExitWhileWeightZero: E5. A loop whose goroutine ends
// while it lingers at weight 0 leaves the model with its mark; the others
// keep theirs; the resume gives the weights back.
func TestCapWeightEpollLoopExitWhileWeightZero(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	longLinger(t, 20*time.Second)
	e, key, dial, _, _ := startCapWeight(t, resource.Config{})
	capweighttest.WaitMembers(t, key, n)
	in := capweighttest.NewStandIn(t, key, dial, loopCPUs[0])
	capweighttest.WaitMembers(t, key, n+1)
	e.BeginPauseAccept()
	capweighttest.WaitPaused(t, key, n, n)
	gone := capweighttest.Exit(t, key, dial, 0)
	m := capweighttest.WaitMembers(t, key, n)
	for _, x := range m {
		if x.TID == gone {
			t.Fatalf("the loop that exited (thread %d) is still in the model %v", gone, m)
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
			t.Errorf("after the resume member %+v weighs %v", x, x.Weight)
		}
	}
	in.Close()
	capweighttest.WaitMembers(t, key, n-1)
	capweighttest.Check(t, "resume after a loop's exit at weight 0", key, dial, capWeightShares)
}

// TestCapWeightEpollPauseOnlyHost: the msa2 class (the CPUs are alike, no
// capacity weighting): the group is modelled from the first listen, a server that
// never pauses has no program attached, a pause with a member that is not
// paused attaches the zero and the end of the pause takes the program off again
// (the kernel's detach answers ENOENT), and nothing is logged about the
// weighting.
func TestCapWeightEpollPauseOnlyHost(t *testing.T) {
	capweighttest.AlikeCapacities(t)
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		t.Fatalf("sched_getaffinity: %v", err)
	}
	cpu, n := -1, 0
	for c := range len(set) * 64 {
		if set.IsSet(c) {
			if cpu < 0 {
				cpu = c
			}
			n++
		}
	}
	n = min(n, max(runtime.GOMAXPROCS(0), 2))
	if n < 2 {
		t.Skip("PREMISE: the engine starts fewer than 2 loops here")
	}
	longLinger(t, 20*time.Second)
	base := capweight.Totals()
	e, key, dial, logs, _ := startCapWeight(t, resource.Config{})
	capweighttest.WaitMembers(t, key, n)
	gi, ok := capweight.Info(key)
	if !ok || !gi.PauseOnly || gi.Program != capweight.ProgramNone || gi.Paused != 0 {
		t.Fatalf("a server that never pauses: %+v (registered %v), want no program attached", gi, ok)
	}
	if c := capweight.Totals(); c.Programs != 0 || c.Attaches != base.Attaches || c.Detaches != base.Detaches {
		t.Errorf("a server that never pauses: totals %+v from %+v: a program was attached", c, base)
	}
	fd := e.loopSnapshot()[0].listenFD
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("detach answered %v on a server that never paused, want ENOENT (no program)", err)
	}
	in := capweighttest.NewStandIn(t, key, dial, cpu)
	capweighttest.WaitMembers(t, key, n+1)
	if gi, _ = capweight.Info(key); gi.Program != capweight.ProgramNone {
		t.Errorf("a member that is not an engine's joined: program %v, want none", gi.Program)
	}

	e.BeginPauseAccept()
	capweighttest.WaitPaused(t, key, n, n)
	if gi, _ = capweight.Info(key); gi.Program != capweight.ProgramWeighted {
		t.Errorf("a pause with a member that serves: program %v, want weighted", gi.Program)
	}
	const k = 200
	closeAll := capweighttest.Dials(t, dial, k)
	if got := waitAccepted(t, in, k); got != k {
		t.Errorf("the stand-in accepted %d of %d connections while every loop weighs 0", got, k)
	}
	closeAll()

	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	capweighttest.WaitPaused(t, key, 0, 0)
	if gi, _ = capweight.Info(key); gi.Program != capweight.ProgramNone {
		t.Errorf("the pause ended: program %v, want none", gi.Program)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0); !errors.Is(err, unix.ENOENT) {
		t.Errorf("after the pause ended detach answered %v, want ENOENT (the kernel holds no program)", err)
	}
	if l := logs.String(); strings.Contains(l, "CPU capacity") || strings.Contains(l, "capacity weighting") {
		t.Errorf("a line about the weighting was logged: %s", l)
	}
	in.Close()
}
