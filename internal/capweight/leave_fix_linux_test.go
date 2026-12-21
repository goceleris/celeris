//go:build linux

package capweight

import (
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
	lsFormChecked(t)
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
	lsFormChecked(t)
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
