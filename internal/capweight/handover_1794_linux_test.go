//go:build linux

package capweight

import (
	"runtime"
	"slices"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TestCapWeightUnweighableSetStillDropsAPausedMember1794: a set that cannot be
// weighted (a member whose thread is not pinned to one CPU) gets the hash
// program, which gives every listener its share, a paused one included. While
// a member is paused and another is not, the set gets the program of the pause
// instead, so that the listener that is about to close takes no new connection,
// in the program a pause attaches and in the bridge a leave attaches
// (celeris#1794).
func TestCapWeightUnweighableSetStillDropsAPausedMember1794(t *testing.T) {
	key, port, cpus, _ := testGroup(t)
	var attached [][]unix.SockFilter
	old := setsockoptFprog
	setsockoptFprog = func(fd, level, opt int, fp *unix.SockFprog) error {
		attached = append(attached, slices.Clone(unsafe.Slice(fp.Filter, fp.Len)))
		return old(fd, level, opt, fp)
	}
	t.Cleanup(func() { setsockoptFprog = old })

	var fds []int
	for i := range 2 {
		fd, _ := listener(t, port)
		listenOn(t, cpus[i%len(cpus)], fd, key)
		fds = append(fds, fd)
	}
	// The test goroutine's thread is not pinned (it has the whole mask).
	free, _ := listener(t, port)
	runtime.LockOSThread()
	if len(allowedCPUs(t)) < 2 {
		runtime.UnlockOSThread()
		t.Skip("PREMISE: a one-CPU mask: every thread is pinned to one CPU")
	}
	err := Listen(free, 4096, key)
	runtime.UnlockOSThread()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	fds = append(fds, free)
	// A fourth member: the leave below takes out index 1 and moves the last
	// one, so the bridge needs one more member that neither is.
	fd, _ := listener(t, port)
	listenOn(t, cpus[0], fd, key)
	fds = append(fds, fd)
	defer func() {
		for _, fd := range fds {
			if fd >= 0 {
				Leave(fd)
				_ = unix.Close(fd)
			}
		}
	}()
	if gi, _ := Info(key); gi.Program != ProgramHash {
		t.Fatalf("premise: the set with an unpinned member holds program %v, want the hash program", gi.Program)
	}

	Pause(fds[0])
	gi, _ := Info(key)
	if gi.Program != ProgramWeighted || gi.Paused != 1 {
		t.Errorf("after the pause: %+v, want the program of the pause with 1 paused member", gi)
	}
	counts := count(t, fds, port, 300)
	if counts[0] != 0 || counts[1] == 0 || counts[2] == 0 || counts[3] == 0 {
		t.Errorf("connections %v: the paused listener (index 0) must get none, the others some", counts)
	}

	// The bridge of a leave must not give the paused member a connection
	// either: every program attached while fds[0] is paused and in the group
	// draws an index other than 0.
	attached = nil
	Leave(fds[1])
	_ = unix.Close(fds[1])
	fds[1] = -1
	if len(attached) < 2 {
		t.Fatalf("the leave attached %d programs, want a bridge and the program after it", len(attached))
	}
	for n, prog := range attached {
		for _, a := range []uint32{0, 1 << 30, 1 << 31, 3 << 30, ^uint32(0)} {
			if got := run(prog, a); got == 0 {
				t.Errorf("program %d of the leave draws the paused member for word %d", n, a)
			}
		}
	}

	// With the pause over, the set is as before: the hash program.
	Resume(fds[0])
	if gi, _ := Info(key); gi.Program != ProgramHash {
		t.Errorf("after the resume the group holds program %v, want the hash program", gi.Program)
	}
}
