//go:build linux

package capweight

import (
	"errors"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/platform"
)

// The unit tests of the fix of item 98 (the Leave fix round of celeris#1758): the member
// an attach goes through is one the kernel still counts, and an attach that no member
// takes is recorded. They use what only the fix has (Info.GiveUps, Totals.GiveUps), so
// they live in a file of their own: leave_stream_linux_test.go must still compile
// against forms A and B, where its W6 test is meant to FAIL, not to break the build.

// ---- the member the kernel counts, and the give-up ----

// lsShutDown shuts fd down for reading from outside the package's mutex, as Abandon and
// closeAcceptsInCQ do: the kernel unhashes the listener, the descriptor stays open.
func lsShutDown(t *testing.T, fd int) {
	t.Helper()
	if err := unix.Shutdown(fd, unix.SHUT_RD); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// lsGroupOf registers a pause-only group of n listening members, left and closed at the
// test's end, and returns its key and descriptors.
func lsGroupOf(t *testing.T, n int) (string, []int) {
	t.Helper()
	key, port := pauseOnlyGroup(t, platform.CPUPlan{CPUs: []int{0, 1}})
	var fds []int
	for range n {
		fd, _ := listener(t, port)
		if err := Listen(fd, lsBacklog, key); err != nil {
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
	return key, fds
}

// TestLeaveStreamLiveMemberSkipsAShutDownMember: liveFrom(0) is the first member that holds
// its socket AND that the kernel still counts (SO_ACCEPTCONN 1). A member shut down but not
// closed keeps its descriptor and inode but is skipped, the next one that passes is
// returned, and with none left it is -1: attach nothing, and no give-up (nothing was
// attached through a member that then proved gone). The shut-down members stay in the
// model (the remove order must keep mirroring the kernel's).
func TestLeaveStreamLiveMemberSkipsAShutDownMember(t *testing.T) {
	lsFormCheckedLoose(t)
	key, fds := lsGroupOf(t, 3)
	live := func() int {
		state.mu.Lock()
		defer state.mu.Unlock()
		g := state.groups[key]
		if i := g.liveFrom(0); i >= 0 {
			return g.members[i].fd
		}
		return -1
	}
	for k, want := range []int{fds[0], fds[1], fds[2], -1} {
		if got := live(); got != want {
			t.Fatalf("after %d members shut down liveFrom(0) = %d, want %d (fds %v)", k, got, want, fds)
		}
		if k < len(fds) {
			lsShutDown(t, fds[k])
			if lsListening(fds[k]) {
				t.Fatalf("fd %d still reads SO_ACCEPTCONN 1 after shutdown(SHUT_RD): the premise of the test does not hold on this kernel", fds[k])
			}
		}
	}
	if gi, ok := Info(key); !ok || gi.Members != 3 {
		t.Errorf("the shut-down members left the model: %+v (ok %v), want 3 members", gi, ok)
	}
	// No member is counted: an attach reaches the kernel through none, and is no give-up.
	calls := 0
	restore := SetKernelSeam(func(int, []unix.SockFilter) error { calls++; return nil }, nil)
	defer restore()
	before := Totals()
	Pause(fds[2])
	restore()
	if after := Totals(); calls != 0 || after.Attaches != before.Attaches || after.GiveUps != before.GiveUps {
		t.Errorf("with no member counted the attach made %d setsockopt calls, totals %+v from %+v: want none, and no give-up", calls, after, before)
	}
}

// TestLeaveStreamAttachGiveUpIsRecorded: the attach tests its target again after the
// setsockopt, because a member shut down between the test and the setsockopt takes the
// program into a private group of one. The attach seam, which runs just before the real
// setsockopt, shuts the target down: that is the race, forced. With the seam shutting down
// only the first target the attach is made again through the next member and lands (no
// give-up, one attach counted); with it shutting down every target no member takes the
// program: the attach is given up and RECORDED (Info.GiveUps and Totals.GiveUps, once per
// attach), the model believes no program, and nothing else breaks (the group still
// leaves and closes). The Warn line goes to the group's logger once its start-up line
// was written: a pause-only group has no logger, so the counters are what this test reads.
func TestLeaveStreamAttachGiveUpIsRecorded(t *testing.T) {
	lsFormCheckedLoose(t)
	for _, tc := range []struct {
		name    string
		shutAll bool
	}{{"first_target_only", false}, {"every_target", true}} {
		t.Run(tc.name, func(t *testing.T) {
			key, fds := lsGroupOf(t, 3)
			calls := 0
			seen := map[int]bool{}
			restore := SetKernelSeam(func(fd int, _ []unix.SockFilter) error {
				calls++
				if tc.shutAll || len(seen) == 0 {
					seen[fd] = true
					_ = unix.Shutdown(fd, unix.SHUT_RD)
				}
				return nil
			}, nil)
			defer restore()
			before := Totals()
			Pause(fds[0]) // the weights 0 1 1: attach(-1)
			restore()
			after := Totals()
			gi, _ := Info(key)
			if tc.shutAll {
				if calls != 3 || len(seen) != 3 {
					t.Errorf("%d setsockopt calls on %d distinct members, want 3 on 3 (each member at most once, up to the number of members)", calls, len(seen))
				}
				if gi.GiveUps != 1 || after.GiveUps != before.GiveUps+1 {
					t.Errorf("give-ups: group %d, totals %d from %d, want 1 and +1", gi.GiveUps, after.GiveUps, before.GiveUps)
				}
				if after.Attaches != before.Attaches || gi.Program != ProgramNone {
					t.Errorf("a given-up attach counted as one: totals %+v from %+v, program %v, want no new attach and none", after, before, gi.Program)
				}
				return
			}
			if calls != 2 || len(seen) != 1 {
				t.Errorf("%d setsockopt calls, %d members shut down, want 2 and 1 (the first target shut down, the next one takes it)", calls, len(seen))
			}
			if gi.GiveUps != 0 || after.GiveUps != before.GiveUps {
				t.Errorf("give-ups: group %d, totals %d from %d, want none", gi.GiveUps, after.GiveUps, before.GiveUps)
			}
			if after.Attaches != before.Attaches+1 || gi.Program != ProgramWeighted {
				t.Errorf("the retry did not land as one attach: totals %+v from %+v, program %v, want +1 and weighted", after, before, gi.Program)
			}
		})
	}
}

// TestLeaveStreamGiveUpKeepsTheWeightedProgram: a give-up leaves the model as it was. A
// weighted group is built first (one member paused: the program 0 1 1 is attached, the
// model holds ProgramWeighted and g.last), then the attach seam shuts every target down
// just before its setsockopt and a second pause forces an attach that no member takes:
// the program and g.last (Info.Last) stay those of the first attach, no attach is counted,
// the give-up is.
func TestLeaveStreamGiveUpKeepsTheWeightedProgram(t *testing.T) {
	lsFormCheckedLoose(t)
	key, fds := lsGroupOf(t, 3)
	Pause(fds[0])
	first, ok := Info(key)
	if !ok || first.Program != ProgramWeighted || len(first.Last) == 0 {
		t.Fatalf("the first pause did not build a weighted group: %+v (ok %v)", first, ok)
	}
	restore := SetKernelSeam(func(fd int, _ []unix.SockFilter) error {
		_ = unix.Shutdown(fd, unix.SHUT_RD)
		return nil
	}, nil)
	defer restore()
	before := Totals()
	Pause(fds[1]) // the weights 0 0 1: attach(-1), every target shut down in the race
	restore()
	after := Totals()
	gi, _ := Info(key)
	if gi.GiveUps != 1 || after.GiveUps != before.GiveUps+1 {
		t.Errorf("give-ups: group %d, totals %d from %d, want 1 and +1", gi.GiveUps, after.GiveUps, before.GiveUps)
	}
	if after.Attaches != before.Attaches {
		t.Errorf("a given-up attach was counted as one: totals %+v from %+v", after, before)
	}
	if gi.Program != ProgramWeighted || !slices.Equal(gi.Last, first.Last) {
		t.Errorf("the give-up changed the model's program: %v last %v, want %v last %v", gi.Program, gi.Last, first.Program, first.Last)
	}
	if gi.Paused != 2 {
		t.Errorf("the pause itself was not recorded: %d paused, want 2", gi.Paused)
	}
}

// TestLeaveStreamBridgeEarlyReturns: what bridge does before a Leave in the cases the
// brief names, on a pause-only group (weights 1 for a member that is not paused, 0 for
// one that is). The kernel seam records every program that reaches the setsockopt. A
// case either attaches nothing, or attaches exactly the weights listed with the leaving
// slot and the last slot at 0. In every case bridge changes neither the model's program
// nor g.last (Info.Program, Info.Last). The cases that set g.refused or g.prog write
// the group's fields directly: the package has no other way to be in those states
// without a refusing kernel.
func TestLeaveStreamBridgeEarlyReturns(t *testing.T) {
	lsFormCheckedLoose(t)
	for _, tc := range []struct {
		name  string
		n     int
		pause []int // members paused, in order, before the bridge
		leave int   // index of the leaving member
		prep  func(g *group, fds []int)
		want  []float64 // nil: no attach
	}{
		{name: "no_program_of_ours", n: 4, leave: 0, want: nil},
		{name: "refused_group", n: 4, pause: []int{0}, leave: 0,
			prep: func(g *group, _ []int) { g.refused = errors.New("test: the kernel refused") }, want: nil},
		{name: "hash_program_group", n: 4, pause: []int{0}, leave: 0,
			prep: func(g *group, _ []int) { g.prog = ProgramHash }, want: nil},
		{name: "baseline_first_out", n: 4, pause: []int{0}, leave: 0, want: []float64{0, 1, 1, 0}},
		{name: "no_swap_leaving_is_last", n: 4, pause: []int{0}, leave: 3, want: []float64{0, 1, 1, 0}},
		{name: "both_slots_weigh_0_already", n: 4, pause: []int{0, 3}, leave: 0, want: nil},
		{name: "no_other_weight_above_0", n: 3, pause: []int{1, 2}, leave: 0, want: nil},
		{name: "a_swept_member_forces_the_attach", n: 4, pause: []int{0, 3}, leave: 0,
			prep: func(g *group, fds []int) {
				// Member 2 is closed without a Leave: the sweep inside bridge drops it, the
				// last member (paused) takes slot 2, and the weights are 0 1 0 for [0, 1, 3]:
				// both slots weigh 0, yet a program is attached because a member was swept.
				_ = unix.Close(fds[2])
				fds[2] = -1 // the test's cleanup must not close the number again
			}, want: []float64{0, 1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, fds := lsGroupOf(t, tc.n)
			for _, i := range tc.pause {
				Pause(fds[i])
			}
			state.mu.Lock()
			g := state.groups[key]
			if tc.prep != nil {
				tc.prep(g, fds)
			}
			state.mu.Unlock()
			ino, ok := inodeOf(fds[tc.leave])
			if !ok {
				t.Fatalf("fd %d of the leaving member does not hold its socket", fds[tc.leave])
			}
			before, _ := Info(key)
			var progs [][]unix.SockFilter
			restore := SetKernelSeam(func(_ int, p []unix.SockFilter) error {
				progs = append(progs, p)
				return nil
			}, nil)
			state.mu.Lock()
			g.bridge(ino)
			state.mu.Unlock()
			restore()
			after, _ := Info(key)
			switch {
			case tc.want == nil && len(progs) != 0:
				t.Errorf("bridge attached %d program(s), want none", len(progs))
			case tc.want != nil && len(progs) != 1:
				t.Errorf("bridge attached %d program(s), want exactly one with the weights %v", len(progs), tc.want)
			case tc.want != nil && !slices.Equal(progs[0], weightedProgram(tc.want)):
				t.Errorf("bridge attached %v, want the program of the weights %v: %v", progs[0], tc.want, weightedProgram(tc.want))
			}
			if after.Program != before.Program || !slices.Equal(after.Last, before.Last) {
				t.Errorf("bridge changed the model's program: %v last %v from %v last %v", after.Program, after.Last, before.Program, before.Last)
			}
		})
	}
}
