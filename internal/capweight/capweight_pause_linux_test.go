//go:build linux

package capweight

import (
	"errors"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/platform"
)

// The pause weight of fix A (item 98): a listener that has begun a pause
// linger weighs 0 while another member of the group is not paused; with every
// member paused the weights are the normal ones; a host with no capacity
// difference is modelled for its pauses only (no program until a member is
// paused, no program again after the last pause ends).

// run is a classic BPF interpreter for the three instructions weightedProgram
// uses: A is the random word the first instruction loads.
func run(prog []unix.SockFilter, a uint32) uint32 {
	pc := 1
	for {
		in := prog[pc]
		switch in.Code {
		case unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K:
			if a >= in.K {
				pc += 1 + int(in.Jt)
			} else {
				pc += 1 + int(in.Jf)
			}
		case unix.BPF_RET | unix.BPF_K:
			return in.K
		default:
			panic("unexpected instruction")
		}
	}
}

// TestCapWeightProgramNeverReturnsAZeroMember: for every shape of zero (first,
// middle, last, several) no value of the random word, the boundaries of every
// threshold and the largest word included, returns a member of weight 0. The
// last member of weight 0 used to be returned for A = 2^32-1, the one value the
// clamped last threshold let fall through.
func TestCapWeightProgramNeverReturnsAZeroMember(t *testing.T) {
	cases := [][]float64{
		{0, 1}, {1, 0}, {0, 0, 1}, {0, 1, 0}, {1, 0, 0}, {1, 0, 1, 0}, {3, 0, 1}, {0, 5, 0, 0, 7, 0},
		{1, 1, 1, 0}, {1024, 0, 0, 279, 0},
	}
	rnd := rand.New(rand.NewPCG(7, 8))
	for _, w := range cases {
		prog := weightedProgram(w)
		as := []uint32{0, 1, math.MaxUint32 - 1, math.MaxUint32}
		for _, th := range thresholds(w) {
			as = append(as, th-1, th, th+1)
		}
		for range 3000 {
			as = append(as, rnd.Uint32())
		}
		for _, a := range as {
			if got := run(prog, a); int(got) >= len(w) || !(w[got] > 0) {
				t.Fatalf("weights %v: word %d returned index %d, a member of weight 0 (or out of range)", w, a, got)
			}
		}
	}
}

// TestCapWeightAllZeroWeightsAreEven: a program with no one to draw draws
// everyone, with thresholds that are numbers (an all-zero sum was 0/0).
func TestCapWeightAllZeroWeightsAreEven(t *testing.T) {
	for _, w := range [][]float64{{0, 0, 0}, {math.NaN(), 0, math.Inf(1)}, {-1, -2, 0}} {
		th := thresholds(w)
		want := []uint32{uint32(math.Floor(4294967296.0 / 3)), uint32(math.Floor(2 * 4294967296.0 / 3))}
		if !slices.Equal(th, want) {
			t.Errorf("weights %v: thresholds %v, want the even split %v", w, th, want)
		}
		prog := weightedProgram(w)
		if got := run(prog, 0); got != 0 {
			t.Errorf("weights %v: word 0 returned %d, want 0", w, got)
		}
		if got := run(prog, math.MaxUint32); got != 2 {
			t.Errorf("weights %v: the largest word returned %d, want 2", w, got)
		}
	}
	if th := thresholds(nil); len(th) != 0 {
		t.Errorf("no weights: thresholds %v", th)
	}
}

// wantModelProgram is the program the model must have attached, computed
// from what the test knows alone: each member's CPU from the thread the test
// pinned for its listen, its paused mark from the test's own record.
func wantModelProgram(t *testing.T, key string, caps map[int]int, paused map[int]bool) []unix.SockFilter {
	t.Helper()
	m, _, _ := Snapshot(key)
	nPaused := 0
	for _, x := range m {
		if paused[x.FD] {
			nPaused++
		}
	}
	zero := nPaused > 0 && nPaused < len(m)
	onCPU := map[int]int{}
	for _, x := range m {
		ino, _ := inodeOf(x.FD)
		if !zero || !paused[x.FD] {
			onCPU[listenedOn[ino]]++
		}
	}
	w := make([]float64, len(m))
	for i, x := range m {
		ino, _ := inodeOf(x.FD)
		if !zero || !paused[x.FD] {
			c := listenedOn[ino]
			w[i] = float64(caps[c]) / float64(onCPU[c])
		}
	}
	return weightedProgram(w)
}

// TestCapWeightPausedMembersWeighZeroOnlyWhileAnotherServes: the model of a
// big.LITTLE group through every path of the pause (entry, a second and a last
// member, resume, a late join, the last member that serves leaving, a close
// and a new listener on the same descriptor number), each time against the
// program the package attached (what the kernel got) and, at the main steps,
// against the kernel: a member of weight 0 gets no connection at all.
func TestCapWeightPausedMembersWeighZeroOnlyWhileAnotherServes(t *testing.T) {
	key, port, cpus, caps := testGroup(t)
	if len(cpus) < 2 {
		t.Skip("PREMISE: a one-CPU mask: the members of this test sit on two CPUs")
	}
	last := recordAttaches(t)
	paused := map[int]bool{}
	var fds []int
	for i := range 4 {
		fd, _ := listener(t, port)
		listenOn(t, cpus[i%2], fd, key)
		fds = append(fds, fd)
	}
	t.Cleanup(func() {
		for _, fd := range fds {
			Leave(fd)
			_ = unix.Close(fd)
		}
	})
	check := func(what string) {
		t.Helper()
		m, _, _ := Snapshot(key)
		nPaused := 0
		for _, x := range m {
			if paused[x.FD] {
				nPaused++
			}
			if x.Paused != paused[x.FD] {
				t.Errorf("%s: member fd %d paused %v in the model, %v in the test", what, x.FD, x.Paused, paused[x.FD])
			}
		}
		zero := nPaused > 0 && nPaused < len(m)
		for _, x := range m {
			if x.Zeroed != (zero && paused[x.FD]) {
				t.Errorf("%s: member fd %d zeroed %v, want %v", what, x.FD, x.Zeroed, zero && paused[x.FD])
			}
			if x.Weight == 0 && !x.Zeroed {
				t.Errorf("%s: member fd %d weighs 0 and is not zeroed: a member left at weight 0", what, x.FD)
			}
		}
		if want := wantModelProgram(t, key, caps, paused); !slices.Equal(*last, want) {
			t.Errorf("%s: the program attached is not the one of the members as they are (%d instructions, want %d)", what, len(*last), len(want))
		}
		checkModel(t, what, key, port)
	}
	kernelZero := func(what string, zeroed ...int) {
		t.Helper()
		m, _, _ := Snapshot(key)
		open := make([]int, len(m))
		for i, x := range m {
			open[i] = x.FD
		}
		counts := count(t, open, port, 400)
		for _, i := range zeroed {
			if counts[i] != 0 {
				t.Errorf("%s: member %d weighs 0 and was given %d of 400 connections (%v)", what, i, counts[i], counts)
			}
		}
		t.Logf("%s: counts %v", what, counts)
	}

	check("start")
	paused[fds[0]] = true
	Pause(fds[0])
	check("member 0 paused")
	kernelZero("member 0 paused", 0)
	// Pausing again changes nothing.
	_, gen, _ := Snapshot(key)
	Pause(fds[0])
	if _, gen2, _ := Snapshot(key); gen2 != gen {
		t.Errorf("a second Pause moved the generation %d to %d", gen, gen2)
	}
	paused[fds[2]] = true // the other member on CPU 0: its capacity is for the members that serve
	Pause(fds[2])
	check("members 0 and 2 paused (CPU of both has no member left)")
	kernelZero("members 0 and 2 paused", 0, 2)
	Resume(fds[2])
	paused[fds[2]] = false
	check("member 2 resumed")
	Resume(fds[2]) // idempotent
	Resume(-1)
	Pause(1 << 20) // not a member
	// Every member paused: the normal weights, none of them 0.
	for _, fd := range fds {
		paused[fd] = true
		Pause(fd)
	}
	check("every member paused")
	m, _, _ := Snapshot(key)
	for _, x := range m {
		if x.Weight == 0 || x.Zeroed {
			t.Errorf("every member paused: member %+v weighs 0", x)
		}
	}
	kernelZero("every member paused")
	// A late join turns the zero on: the new member serves, the four are 0.
	nfd, _ := listener(t, port)
	listenOn(t, cpus[1], nfd, key)
	fds = append(fds, nfd)
	check("a late join with every other member paused")
	kernelZero("a late join", 0, 1, 2, 3)
	// The member that serves leaves: the four paused members weigh again.
	Leave(nfd)
	_ = unix.Close(nfd)
	fds = fds[:4]
	check("the only member that serves left")
	m, _, _ = Snapshot(key)
	for _, x := range m {
		if x.Weight == 0 || x.Zeroed {
			t.Errorf("after the last server left: member %+v weighs 0", x)
		}
	}
	// Resume all: positive weights, shares as before any pause.
	for _, fd := range fds {
		Resume(fd)
		paused[fd] = false
	}
	check("every member resumed")
	// A paused member that closes takes its mark with it: the listener that
	// reuses its descriptor number is a new member that is not paused.
	paused[fds[1]] = true
	Pause(fds[1])
	old := fds[1]
	Leave(old)
	_ = unix.Close(old)
	delete(paused, old)
	fresh, _ := listener(t, port)
	listenOn(t, cpus[0], fresh, key)
	fds[1] = fresh
	if fresh != old {
		t.Logf("the new listener got descriptor %d, not the old %d: identity by inode is checked below", fresh, old)
	}
	m, _, _ = Snapshot(key)
	for _, x := range m {
		if x.Paused || x.Zeroed {
			t.Errorf("after a paused member closed and a new listener joined: member %+v is paused", x)
		}
	}
	check("a listener re-created")
}

// TestCapWeightPausedMemberOfAnUnpinnedSetTakesNothing: an unpinned member
// cannot be weighted, so the group has no weights by capacity; while a member
// is paused it gets the program of the pause, not the hash program, which would
// give the paused listener its share until it closes (celeris#1794).
func TestCapWeightPausedMemberOfAnUnpinnedSetTakesNothing(t *testing.T) {
	key, port, cpus, _ := testGroup(t)
	if len(cpus) < 2 {
		t.Skip("PREMISE: a one-CPU mask: every thread is pinned to one CPU")
	}
	last := recordAttaches(t)
	var fds []int
	for i := range 2 {
		fd, _ := listener(t, port)
		listenOn(t, cpus[i%len(cpus)], fd, key)
		fds = append(fds, fd)
	}
	free, _ := listener(t, port)
	if err := Listen(free, 4096, key); err != nil { // the test goroutine is not pinned
		t.Fatalf("Listen: %v", err)
	}
	fds = append(fds, free)
	t.Cleanup(func() {
		for _, fd := range fds {
			Leave(fd)
			_ = unix.Close(fd)
		}
	})
	Pause(fds[0])
	if want := weightedProgram([]float64{0, 1, 1}); !slices.Equal(*last, want) {
		t.Errorf("an unpinned set with a paused member attached %d instructions, want the pause's %d", len(*last), len(want))
	}
	counts := count(t, fds, port, 300)
	if counts[0] != 0 || counts[1] == 0 || counts[2] == 0 {
		t.Errorf("connections %v with member 0 paused: it must get none, the others some", counts)
	}
	m, _, _ := Snapshot(key)
	for _, x := range m {
		if x.Weight != 0 || x.Zeroed {
			t.Errorf("member %+v weighted in a set that cannot be", x)
		}
	}
}

// pauseOnlyGroup registers a fresh port in the regime of a host with no
// capacity difference.
func pauseOnlyGroup(t *testing.T, plan platform.CPUPlan) (key string, port int) {
	t.Helper()
	fd, p := listener(t, 0)
	_ = unix.Close(fd)
	key = "127.0.0.1:" + strconv.Itoa(p)
	r := Register(key, plan, true, nil, "test")
	if r == nil {
		t.Fatal("Register returned nil for a plan the pause-only regime takes")
	}
	t.Cleanup(r.End)
	return key, p
}

// kernelHasProgram asks the kernel whether the group holds a program, by taking
// it off: ENOENT is none. Destructive, for the end of a step.
func kernelHasProgram(t *testing.T, fd int) bool {
	t.Helper()
	err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0)
	switch {
	case err == nil:
		return true
	case errors.Is(err, unix.ENOENT):
		return false
	}
	t.Fatalf("detach answered %v", err)
	return false
}

// spread checks counts against shares of n within 5 binomial standard
// deviations (0 shares are exact).
func spread(t *testing.T, what string, counts []int, share []float64) {
	t.Helper()
	n := 0
	for _, c := range counts {
		n += c
	}
	for i, p := range share {
		got := float64(counts[i]) / float64(n)
		tol := 5 * math.Sqrt(p*(1-p)/float64(n))
		if math.Abs(got-p) > tol {
			t.Errorf("%s: member %d share %.4f, want %.4f within %.4f (counts %v)", what, i, got, p, tol, counts)
		}
	}
}

// TestCapWeightPauseOnlyHostAttachesNothingUntilAPause: the host with no
// capacity difference (msa2's class): the group is modelled from its first
// listen, the kernel holds NO program while nothing is paused (the model, the
// counter and the kernel's own answer say so), a pause attaches the program
// with 0 for the paused members and 1 for the rest, and the last pause ending
// (a resume, or the paused member's close) takes the program off again, down
// to the kernel's ENOENT.
func TestCapWeightPauseOnlyHostAttachesNothingUntilAPause(t *testing.T) {
	for _, plan := range []platform.CPUPlan{
		{CPUs: []int{0, 1}},
		{CPUs: []int{0, 1}, Capacity: platform.CapacityAlike},
		{CPUs: []int{0, 1}, Capacity: platform.CapacityAbsent},
	} {
		base := Totals()
		key, port := pauseOnlyGroup(t, plan)
		var fds []int
		for range 4 {
			fd, _ := listener(t, port)
			if err := Listen(fd, 4096, key); err != nil { // not pinned: no CPU is needed
				t.Fatalf("Listen: %v", err)
			}
			fds = append(fds, fd)
		}
		leave := func(fd int) {
			Leave(fd)
			_ = unix.Close(fd)
		}
		defer func() {
			for _, fd := range fds {
				if fd >= 0 {
					leave(fd)
				}
			}
		}()
		info := func(what string, want Program, nPaused int) {
			t.Helper()
			gi, ok := Info(key)
			if !ok || gi.Program != want || gi.Paused != nPaused || !gi.PauseOnly {
				t.Errorf("%s (%v): group %+v, want program %v with %d paused", what, plan.Capacity, gi, want, nPaused)
			}
		}
		info("a server that never pauses", ProgramNone, 0)
		if c := Totals(); c.Programs != 0 || c.Attaches != base.Attaches || c.Detaches != base.Detaches {
			t.Errorf("a server that never pauses: totals %+v from %+v, want no program attached and none detached", c, base)
		}
		counts := count(t, fds, port, 400)
		spread(t, "no pause", counts, []float64{.25, .25, .25, .25})
		if kernelHasProgram(t, fds[0]) {
			t.Fatalf("%v: the kernel holds a program on a group that never paused", plan.Capacity)
		}

		Pause(fds[1])
		info("member 1 paused", ProgramWeighted, 1)
		counts = count(t, fds, port, 600)
		if counts[1] != 0 {
			t.Errorf("member 1 is paused and got %d connections (%v)", counts[1], counts)
		}
		spread(t, "member 1 paused", counts, []float64{1. / 3, 0, 1. / 3, 1. / 3})
		Pause(fds[2])
		Pause(fds[3])
		info("three paused", ProgramWeighted, 3)
		counts = count(t, fds, port, 100)
		if counts[0] != 100 {
			t.Errorf("only member 0 serves, counts %v", counts)
		}
		// Every member paused: no program (the linger serves everything).
		Pause(fds[0])
		info("every member paused", ProgramNone, 4)
		if kernelHasProgram(t, fds[0]) {
			t.Errorf("every member paused: the kernel still holds a program")
		}
		counts = count(t, fds, port, 400)
		spread(t, "every member paused", counts, []float64{.25, .25, .25, .25})
		// Resume one: the zero is on again; resume all: the program is gone.
		Resume(fds[3])
		info("one resumed", ProgramWeighted, 3)
		counts = count(t, fds, port, 100)
		if counts[3] != 100 {
			t.Errorf("only member 3 serves, counts %v", counts)
		}
		for _, fd := range fds {
			Resume(fd)
		}
		info("every member resumed", ProgramNone, 0)
		if kernelHasProgram(t, fds[2]) {
			t.Errorf("after the last pause ended the kernel still holds a program")
		}
		counts = count(t, fds, port, 400)
		spread(t, "after the pauses", counts, []float64{.25, .25, .25, .25})

		// The last pause ending by the paused member's close.
		Pause(fds[0])
		info("member 0 paused again", ProgramWeighted, 1)
		leave(fds[0])
		fds[0] = -1
		info("the paused member left", ProgramNone, 0)
		if kernelHasProgram(t, fds[1]) {
			t.Errorf("after the paused member left the kernel still holds a program")
		}
		// A late join turns the zero on; the member that serves leaving turns it off.
		Pause(fds[1])
		Pause(fds[2])
		Pause(fds[3])
		info("all three paused", ProgramNone, 3)
		nfd, _ := listener(t, port)
		if err := Listen(nfd, 4096, key); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		fds = append(fds, nfd)
		info("a late join", ProgramWeighted, 3)
		counts = count(t, fds[1:], port, 100)
		if counts[3] != 100 {
			t.Errorf("only the late member serves, counts %v", counts)
		}
		leave(nfd)
		fds = fds[:4]
		info("the late member left", ProgramNone, 3)
		for _, fd := range fds[1:] {
			Resume(fd)
		}
	}
}

// TestCapWeightPauseOnlyDetachFallsBackToTheHash: a kernel that does not know
// SO_DETACH_REUSEPORT_BPF (ENOPROTOOPT) cannot take the program off: the group
// gets the hash program, which picks the socket the kernel's own hash does, and
// every listener serves; the next pause replaces it, the next release tries the
// detach again. A kernel that answers ENOENT is "none".
func TestCapWeightPauseOnlyDetachFallsBackToTheHash(t *testing.T) {
	key, port := pauseOnlyGroup(t, platform.CPUPlan{CPUs: []int{0, 1}})
	detaches := 0
	restore := SetKernelSeam(nil, func(int) error {
		detaches++
		return unix.ENOPROTOOPT
	})
	defer restore()
	var fds []int
	for range 3 {
		fd, _ := listener(t, port)
		if err := Listen(fd, 4096, key); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		fds = append(fds, fd)
	}
	t.Cleanup(func() {
		for _, fd := range fds {
			Leave(fd)
			_ = unix.Close(fd)
		}
	})
	Pause(fds[0])
	counts := count(t, fds, port, 300)
	if counts[0] != 0 {
		t.Errorf("paused member got %d connections", counts[0])
	}
	Resume(fds[0])
	gi, _ := Info(key)
	if gi.Program != ProgramHash || !slices.Equal(gi.Last, hashProgram()) {
		t.Errorf("after a detach the kernel refused: program %v, want the hash program", gi.Program)
	}
	if detaches != 1 {
		t.Errorf("%d detaches tried, want 1", detaches)
	}
	counts = count(t, fds, port, 300)
	for i, c := range counts {
		if c == 0 {
			t.Errorf("listener %d got nothing under the hash program: %v", i, counts)
		}
	}
	// Another pause and its end: the weighted program, then the hash again.
	Pause(fds[1])
	if gi, _ = Info(key); gi.Program != ProgramWeighted {
		t.Errorf("a pause after the fallback: program %v, want weighted", gi.Program)
	}
	Resume(fds[1])
	if gi, _ = Info(key); gi.Program != ProgramHash || detaches != 2 {
		t.Errorf("the pause ended: program %v after %d detaches, want the hash program after 2", gi.Program, detaches)
	}
	// ENOENT is none.
	restore()
	restore = SetKernelSeam(nil, func(int) error { return unix.ENOENT })
	defer restore()
	Pause(fds[1])
	Resume(fds[1])
	if gi, _ = Info(key); gi.Program != ProgramNone {
		t.Errorf("a detach answered ENOENT: program %v, want none", gi.Program)
	}
}

// TestCapWeightKernelDetach: what the production detach rests on, read from the
// kernel this runs on: it acts on the whole group (any member will do, one that
// has left the group included as the descriptor of a LIVE member is used), it
// restores the kernel's own spread, and it answers ENOENT when there is none.
func TestCapWeightKernelDetach(t *testing.T) {
	fds, port := listeners(t, 4)
	attachOrFatal(t, fds[0], IndexProgram(1))
	if counts := count(t, fds, port, 60); counts[1] != 60 {
		t.Fatalf("the program of index 1 gave %v", counts)
	}
	// Group-wide: attached through member 0, detached through member 2.
	if err := unix.SetsockoptInt(fds[2], unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0); err != nil {
		t.Fatalf("detach through another member: %v", err)
	}
	counts := count(t, fds, port, 300)
	for i, c := range counts {
		if c == 0 {
			t.Errorf("after the detach listener %d got nothing: %v", i, counts)
		}
	}
	for _, fd := range fds {
		if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0); !errors.Is(err, unix.ENOENT) {
			t.Errorf("a second detach through fd %d answered %v, want ENOENT", fd, err)
		}
	}
	// The member the program was attached through leaves the group: the
	// program stays on the group, and a live member detaches it.
	attachOrFatal(t, fds[0], IndexProgram(1))
	if err := unix.Shutdown(fds[0], unix.SHUT_RD); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	open := []int{-1, fds[1], fds[2], fds[3]}
	// The last member took index 0: any live one serves.
	counts = count(t, open, port, 30)
	if counts[1]+counts[2]+counts[3] != 30 {
		t.Fatalf("counts %v", counts)
	}
	err := unix.SetsockoptInt(fds[0], unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0)
	t.Logf("detach through the member that left the group answered: %v", err)
	if err := unix.SetsockoptInt(fds[3], unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0); err != nil {
		t.Fatalf("detach through a live member after the attach target left: %v", err)
	}
	counts = count(t, open, port, 300)
	for i, c := range counts[1:] {
		if c == 0 {
			t.Errorf("after the second detach listener %d got nothing: %v", i+1, counts)
		}
	}
	t.Logf("kernel: detach is group-wide, ENOENT with none, works from any live member")
}

// TestCapWeightKernelKeepsTheOldProgramWhenAReplaceFails: the stale-program
// case of the design: an attach the kernel refuses leaves the program that was
// there in place (with its weight 0), which is why a refused attach is followed
// by the hash program and then by a detach.
func TestCapWeightKernelKeepsTheOldProgramWhenAReplaceFails(t *testing.T) {
	fds, port := listeners(t, 3)
	attachOrFatal(t, fds[0], IndexProgram(2))
	bad := []unix.SockFilter{{Code: unix.BPF_JMP | unix.BPF_JA, K: 100}, {Code: unix.BPF_RET | unix.BPF_K, K: 0}}
	err := attachProgram(fds[1], bad)
	if err == nil {
		t.Fatal("the kernel took a jump out of the program")
	}
	t.Logf("the kernel refused the replacement: %v", err)
	if counts := count(t, fds, port, 60); counts[2] != 60 {
		t.Errorf("after a refused replace the old program is not in place: %v", counts)
	}
	if err := unix.SetsockoptInt(fds[1], unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0); err != nil {
		t.Fatalf("detach: %v", err)
	}
}

// TestCapWeightRefusedReplaceTakesTheOldProgramOff: a program that set a
// member to 0 never outlives the model that set it: when the kernel refuses
// the program of the next change and the hash program too, the package takes
// the old program off (the even spread, as for every refusal), and when the
// hash program is taken it replaces it. The member's leave still removes it.
func TestCapWeightRefusedReplaceTakesTheOldProgramOff(t *testing.T) {
	for _, hashOK := range []bool{false, true} {
		key, port, cpus, _ := testGroup(t)
		var fds []int
		for i := range 3 {
			fd, _ := listener(t, port)
			listenOn(t, cpus[i%len(cpus)], fd, key)
			fds = append(fds, fd)
		}
		Pause(fds[0]) // the weighted program of the pause is on the group: member 0 weighs 0
		if gi, _ := Info(key); gi.Program != ProgramWeighted {
			t.Fatalf("hashOK %v: program %v after a pause, want weighted", hashOK, gi.Program)
		}
		if counts := count(t, fds, port, 200); counts[0] != 0 {
			t.Fatalf("hashOK %v: paused member got %v", hashOK, counts)
		}
		restore := SetKernelSeam(func(fd int, prog []unix.SockFilter) error {
			if hashOK && slices.Equal(prog, hashProgram()) {
				return nil
			}
			return unix.EINVAL
		}, nil)
		Pause(fds[1]) // the change whose program the kernel refuses
		gi, _ := Info(key)
		want := ProgramNone
		if hashOK {
			want = ProgramHash
		}
		if gi.Program != want {
			t.Errorf("hashOK %v: program %v after the refusal, want %v", hashOK, gi.Program, want)
		}
		restore()
		// The old program (member 0 at weight 0) is gone from the kernel.
		counts := count(t, fds, port, 300)
		for i, c := range counts {
			if c == 0 {
				t.Errorf("hashOK %v: listener %d got nothing after the refusal: %v (a stale weight 0)", hashOK, i, counts)
			}
		}
		// Leave of a paused member after a refusal: removed, nothing panics.
		Leave(fds[0])
		_ = unix.Close(fds[0])
		Resume(fds[1])
		m, _, _ := Snapshot(key)
		if len(m) != 2 {
			t.Errorf("hashOK %v: %d members after the leave, want 2", hashOK, len(m))
		}
		for _, fd := range fds[1:] {
			Leave(fd)
			_ = unix.Close(fd)
		}
		if _, _, ok := Snapshot(key); !ok {
			t.Errorf("hashOK %v: group gone before its registration ended", hashOK)
		}
	}
}

// TestCapWeightAttachRefusedFromTheStart: a kernel that refuses every program:
// Pause, Resume and Leave still do their work on the model, none panics, no
// program is believed attached.
func TestCapWeightAttachRefusedFromTheStart(t *testing.T) {
	key, port := pauseOnlyGroup(t, platform.CPUPlan{CPUs: []int{0, 1}})
	restore := SetKernelSeam(func(int, []unix.SockFilter) error { return unix.ENOPROTOOPT }, nil)
	defer restore()
	var fds []int
	for range 3 {
		fd, _ := listener(t, port)
		if err := Listen(fd, 4096, key); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		fds = append(fds, fd)
	}
	Pause(fds[0])
	Pause(fds[1])
	if gi, _ := Info(key); gi.Paused != 2 || gi.Program == ProgramWeighted {
		t.Errorf("group %+v: want 2 paused and no weighted program believed attached", gi)
	}
	Leave(fds[0])
	_ = unix.Close(fds[0])
	Resume(fds[1])
	Leave(fds[1])
	_ = unix.Close(fds[1])
	if m, _, _ := Snapshot(key); len(m) != 1 {
		t.Errorf("%d members after two leaves, want 1", len(m))
	}
	Leave(fds[2])
	_ = unix.Close(fds[2])
}

// openFDs counts the process's descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("PREMISE: no /proc/self/fd: %v", err)
	}
	return len(es)
}

// TestCapWeightCountsAreFlatOverManyCycles: the leak check of item 98 (HARD 4)
// for the package: after hundreds of pause, resume, close and re-create cycles
// the model holds the members it started with, no program, the same open
// descriptors; the program counters show the attaches and the detaches each
// cycle made, in step.
func TestCapWeightCountsAreFlatOverManyCycles(t *testing.T) {
	key, port := pauseOnlyGroup(t, platform.CPUPlan{CPUs: []int{0, 1}})
	const members, cycles = 8, 300
	var fds []int
	for range members {
		fd, _ := listener(t, port)
		if err := Listen(fd, 4096, key); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		fds = append(fds, fd)
	}
	t.Cleanup(func() {
		for _, fd := range fds {
			Leave(fd)
			_ = unix.Close(fd)
		}
	})
	base, fdBase := Totals(), openFDs(t)
	if base.Members != members || base.Programs != 0 {
		t.Fatalf("start: totals %+v", base)
	}
	rnd := rand.New(rand.NewPCG(3, 4))
	for c := range cycles {
		// A pause of a few members, a resume of some, the close of one paused
		// member and a new listener in its place, then the rest resume.
		k := 1 + rnd.IntN(members-1)
		for _, fd := range fds[:k] {
			Pause(fd)
		}
		if tot := Totals(); tot.Programs != 1 || tot.Members != members {
			t.Fatalf("cycle %d paused: totals %+v", c, tot)
		}
		Resume(fds[0])
		i := rnd.IntN(k)
		Leave(fds[i])
		_ = unix.Close(fds[i])
		nfd, _ := listener(t, port)
		if err := Listen(nfd, 4096, key); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		fds[i] = nfd
		for _, fd := range fds {
			Resume(fd)
		}
		if tot := Totals(); tot.Programs != 0 || tot.Members != members {
			t.Fatalf("cycle %d resumed: totals %+v, want %d members and no program", c, tot, members)
		}
	}
	end := Totals()
	if end.Members != base.Members || end.Programs != base.Programs || end.Groups != base.Groups {
		t.Errorf("after %d cycles totals %+v, started %+v", cycles, end, base)
	}
	if end.Attaches == 0 || end.Detaches == 0 || end.Detaches > end.Attaches {
		t.Errorf("after %d cycles: %d attaches, %d detaches", cycles, end.Attaches, end.Detaches)
	}
	if fdEnd := openFDs(t); fdEnd != fdBase {
		t.Errorf("open descriptors %d before, %d after %d cycles", fdBase, fdEnd, cycles)
	}
	if kernelHasProgram(t, fds[0]) {
		t.Errorf("the kernel holds a program after the last cycle")
	}
	t.Logf("%d cycles: attaches %d, detaches %d, members %d, programs %d", cycles, end.Attaches, end.Detaches, end.Members, end.Programs)
}

// tcpChecksum is the TCP checksum of seg, an IPv4 segment from src to dst.
func tcpChecksum(src, dst [4]byte, seg []byte) uint16 {
	var sum uint32
	add := func(b []byte) {
		for i := 0; i+1 < len(b); i += 2 {
			sum += uint32(b[i])<<8 | uint32(b[i+1])
		}
		if len(b)%2 == 1 {
			sum += uint32(b[len(b)-1]) << 8
		}
	}
	add(src[:])
	add(dst[:])
	sum += 6 + uint32(len(seg))
	add(seg)
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// tcpExt reads one counter of the TcpExt line of /proc/net/netstat.
func tcpExt(t *testing.T, name string) int {
	t.Helper()
	b, err := os.ReadFile("/proc/net/netstat")
	if err != nil {
		t.Fatalf("netstat: %v", err)
	}
	var names []string
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Fields(ln)
		if len(f) == 0 || f[0] != "TcpExt:" {
			continue
		}
		if names == nil {
			names = f
			continue
		}
		for i, n := range names {
			if n == name {
				v, _ := strconv.Atoi(f[i])
				return v
			}
		}
	}
	t.Fatalf("no TcpExt counter %q", name)
	return 0
}

// TestCapWeightKernelSteersARetransmittedSYNAndTheFinalACKToTheFirstListener
// (ruling c of item 98, HARD): the weighted program draws a fresh random word
// for every SYN that reaches the listeners, so a handshake split across two
// listeners would be a new reset cause. This runs on the real kernel (the
// version is logged), over loopback, and needs CAP_NET_RAW only to copy a SYN;
// it skips without it.
//
// Two listeners with TCP_DEFER_ACCEPT, a program that sends every new SYN to
// listener 0. Eight clients connect: the kernel holds each handshake as a request
// socket of listener 0 (DEFER_ACCEPT: the final ACK without data does not
// complete it, the SYN-ACK is retransmitted by the timer). The program is then
// swapped to send every new SYN to listener 1 (listener 0 paused, weight 0). A
// control connection (new SYN, then data) goes to listener 1, so the swap is in
// force. Then the clients' own SYNs are copied from a raw socket and sent again
// (a retransmitted SYN; the kernel's TCPSynRetrans counter must move by one for
// each: the SYN was matched to the request socket, not selected anew), and a
// second after, the clients send their first data (the ACK that completes the
// handshake, late). Every handshake must complete on listener 0, none on
// listener 1.
func TestCapWeightKernelSteersARetransmittedSYNAndTheFinalACKToTheFirstListener(t *testing.T) {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err == nil {
		t.Logf("kernel %s", unix.ByteSliceToString(uts.Release[:]))
	}
	capt, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
	if err != nil {
		t.Skipf("PREMISE: no raw socket (CAP_NET_RAW): %v", err)
	}
	defer func() { _ = unix.Close(capt) }()
	send, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_RAW)
	if err != nil {
		t.Skipf("PREMISE: no raw socket (CAP_NET_RAW): %v", err)
	}
	defer func() { _ = unix.Close(send) }()

	fds, port := listeners(t, 2)
	for _, fd := range fds {
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_DEFER_ACCEPT, 5); err != nil {
			t.Fatalf("TCP_DEFER_ACCEPT: %v", err)
		}
	}
	attachOrFatal(t, fds[0], IndexProgram(0))
	const k = 8
	var clients []net.Conn
	t.Cleanup(func() {
		for _, c := range clients {
			_ = c.Close()
		}
	})
	sports := map[int]bool{}
	for range k {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 3*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		clients = append(clients, c)
		sports[c.LocalAddr().(*net.TCPAddr).Port] = true
	}
	// The handshakes are held: neither listener has anything to accept.
	for i, fd := range fds {
		pfds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		if n, _ := unix.Poll(pfds, 100); n != 0 {
			t.Fatalf("premise: listener %d is readable before any data: TCP_DEFER_ACCEPT does not hold the handshake", i)
		}
	}
	attachOrFatal(t, fds[0], IndexProgram(1)) // listener 0 weighs 0 from here
	// Control: a new connection and its data go where the program says.
	cc, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 3*time.Second)
	if err != nil {
		t.Fatalf("control dial: %v", err)
	}
	clients = append(clients, cc)
	if _, err := cc.Write([]byte("x")); err != nil {
		t.Fatalf("control write: %v", err)
	}
	if got := acceptedOn(t, fds); got != 1 {
		t.Fatalf("control: a new connection went to listener %d, the swapped program says 1", got)
	}

	// The SYNs the clients sent, as the raw socket saw them.
	syns := map[int][]byte{}
	buf := make([]byte, 2048)
	for dl := time.Now().Add(2 * time.Second); len(syns) < k && time.Now().Before(dl); {
		n, _, err := unix.Recvfrom(capt, buf, 0)
		if err != nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if n < 40 || buf[0]>>4 != 4 {
			continue
		}
		ihl := int(buf[0]&0xf) * 4
		tcp := buf[ihl:n]
		sp, dp := int(tcp[0])<<8|int(tcp[1]), int(tcp[2])<<8|int(tcp[3])
		if dp == port && sports[sp] && tcp[13]&0x12 == 0x02 {
			syns[sp] = append([]byte(nil), buf[:n]...)
		}
	}
	if len(syns) != k {
		t.Fatalf("the raw socket saw %d of %d SYNs", len(syns), k)
	}
	inject := func() {
		for _, p := range syns {
			q := append([]byte(nil), p...)
			ihl := int(q[0]&0xf) * 4
			q[10], q[11] = 0, 0 // the kernel fills the IP checksum
			q[ihl+16], q[ihl+17] = 0, 0
			var src, dst [4]byte
			copy(src[:], q[12:16])
			copy(dst[:], q[16:20])
			ck := tcpChecksum(src, dst, q[ihl:])
			q[ihl+16], q[ihl+17] = byte(ck>>8), byte(ck)
			if err := unix.Sendto(send, q, 0, &unix.SockaddrInet4{Addr: dst}); err != nil {
				t.Fatalf("send the SYN again: %v", err)
			}
		}
	}
	// A SYN of an existing request socket is a retransmitted SYN: the kernel
	// answers it with a retransmitted SYN-ACK, whatever the program says.
	before := tcpExt(t, "TCPSynRetrans")
	inject()
	time.Sleep(150 * time.Millisecond)
	if moved := tcpExt(t, "TCPSynRetrans") - before; moved < k {
		t.Errorf("TCPSynRetrans moved by %d for %d retransmitted SYNs: they were not matched to their request sockets", moved, k)
	}
	// The timer's SYN-ACK retransmissions go by, then the late ACK (data).
	time.Sleep(1200 * time.Millisecond)
	inject()
	time.Sleep(100 * time.Millisecond)
	for _, c := range clients[:k] {
		if _, err := c.Write([]byte("x")); err != nil {
			t.Errorf("a client's first data: %v", err)
		}
	}
	got := 0
	for dl := time.Now().Add(4 * time.Second); got < k && time.Now().Before(dl); {
		nfd, _, err := unix.Accept4(fds[0], unix.SOCK_CLOEXEC)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		_ = unix.Close(nfd)
		got++
	}
	if got != k {
		t.Errorf("listener 0 accepted %d of %d handshakes", got, k)
	}
	time.Sleep(200 * time.Millisecond)
	if nfd, _, err := unix.Accept4(fds[1], unix.SOCK_CLOEXEC); err == nil {
		_ = unix.Close(nfd)
		t.Errorf("listener 1 holds a connection of a handshake that began on listener 0: a split handshake")
	}
	t.Logf("%d handshakes, each SYN sent again twice, the data (the late ACK) a second after, the program swapped in between: all on the listener of the first SYN", k)
}

// TestCapWeightDetachSkipsAMemberThatLeftTheGroup: the member the detach would
// have picked first (the first live one by inode) was shut down by Abandon
// (#1573) and so left the kernel's group, where it answers a detach with
// ENOENT while the program of the others stays. The package must not take that
// answer for the group's: it tries the next live member and records "no
// program" only when the kernel has none.
func TestCapWeightDetachSkipsAMemberThatLeftTheGroup(t *testing.T) {
	key, port := pauseOnlyGroup(t, platform.CPUPlan{CPUs: []int{0, 1}})
	var fds []int
	for range 4 {
		fd, _ := listener(t, port)
		if err := Listen(fd, 4096, key); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		fds = append(fds, fd)
	}
	defer func() {
		for _, fd := range fds {
			Leave(fd)
			_ = unix.Close(fd)
		}
	}()
	Pause(fds[2])
	if gi, ok := Info(key); !ok || gi.Program != ProgramWeighted {
		t.Fatalf("one member paused: group %+v, want a weighted program", gi)
	}
	// Behaviour, not a detach (a detach would take the program off): the
	// paused member gets nothing while the program is on.
	if counts := count(t, fds, port, 300); counts[2] != 0 {
		t.Fatalf("one member paused: the paused member got %d of 300 (%v), the kernel holds no weight-0 program", counts[2], counts)
	}
	// Member 0, the one a detach tries first, stops listening as Abandon
	// leaves it: the descriptor and the inode stay, the group no longer has it.
	if err := unix.Shutdown(fds[0], unix.SHUT_RD); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if err := unix.SetsockoptInt(fds[0], unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0); !errors.Is(err, unix.ENOENT) {
		t.Skipf("a detach through a member that left the group answered %v on this kernel, not ENOENT: the case does not arise here", err)
	}
	Resume(fds[2]) // the last pause ends: the program must come off
	if gi, ok := Info(key); !ok || gi.Program != ProgramNone {
		t.Errorf("the last pause ended: group %+v, want no program", gi)
	}
	if kernelHasProgram(t, fds[1]) {
		t.Errorf("the last pause ended with member 0 gone from the group: the kernel still holds the weight-0 program")
	}
}
