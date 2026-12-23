//go:build linux

package capweight

import (
	"bytes"
	"errors"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/platform"
)

// listener opens one SO_REUSEPORT socket bound to 127.0.0.1:port (port 0: a
// new port), not yet listening. It returns the descriptor and the port.
func listener(t *testing.T, port int) (int, int) {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
		t.Fatalf("SO_REUSEPORT: %v", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if port == 0 {
		sa, err := unix.Getsockname(fd)
		if err != nil {
			t.Fatalf("getsockname: %v", err)
		}
		port = sa.(*unix.SockaddrInet4).Port
	}
	return fd, port
}

// listeners opens n listening sockets on one new port, in order (socket i is
// index i of the group).
func listeners(t *testing.T, n int) ([]int, int) {
	t.Helper()
	var fds []int
	port := 0
	for range n {
		fd, p := listener(t, port)
		port = p
		if err := unix.Listen(fd, 4096); err != nil {
			t.Fatalf("listen: %v", err)
		}
		fds = append(fds, fd)
	}
	t.Cleanup(func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	})
	return fds, port
}

// dialOne connects once to port and resets the connection at close (no
// TIME_WAIT left behind).
func dialOne(t *testing.T, port int) {
	t.Helper()
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = c.(*net.TCPConn).SetLinger(0)
	_ = c.Close()
}

// acceptedOn polls fds (a closed one is -1) until one has a connection,
// accepts and closes it, and returns the index of that fd.
func acceptedOn(t *testing.T, fds []int) int {
	t.Helper()
	for dl := time.Now().Add(3 * time.Second); time.Now().Before(dl); {
		var pfds []unix.PollFd
		var idx []int
		for i, fd := range fds {
			if fd >= 0 {
				pfds = append(pfds, unix.PollFd{Fd: int32(fd), Events: unix.POLLIN})
				idx = append(idx, i)
			}
		}
		if _, err := unix.Poll(pfds, 50); err != nil && !errors.Is(err, unix.EINTR) {
			t.Fatalf("poll: %v", err)
		}
		for j, p := range pfds {
			if p.Revents&unix.POLLIN == 0 {
				continue
			}
			if nfd, _, err := unix.Accept4(int(p.Fd), unix.SOCK_CLOEXEC); err == nil {
				_ = unix.Close(nfd)
				return idx[j]
			}
		}
	}
	t.Fatalf("no listener of %v accepted the connection", fds)
	return -1
}

// count dials n connections one at a time and counts the listener of fds that
// accepted each.
func count(t *testing.T, fds []int, port, n int) []int {
	t.Helper()
	counts := make([]int, len(fds))
	for range n {
		dialOne(t, port)
		counts[acceptedOn(t, fds)]++
	}
	return counts
}

func attachOrFatal(t *testing.T, fd int, prog []unix.SockFilter) {
	t.Helper()
	if err := attachProgram(fd, prog); err != nil {
		t.Fatalf("attach: %v", err)
	}
}

// TestCapWeightProgramShape: 2N instructions, the random load first, and thresholds at
// the cumulative shares (3:1 puts T(0) at 3/4 of 2^32).
func TestCapWeightProgramShape(t *testing.T) {
	prog := weightedProgram([]float64{3, 1})
	if len(prog) != 4 {
		t.Fatalf("program of %d instructions for 2 weights", len(prog))
	}
	if prog[0].Code != unix.BPF_LD|unix.BPF_W|unix.BPF_ABS || prog[0].K != 0xfffff038 {
		t.Errorf("first instruction %+v, want ld [SKF_AD_OFF+SKF_AD_RANDOM]", prog[0])
	}
	if prog[1].K != 3<<30 || prog[1].Jt != 1 || prog[1].Jf != 0 {
		t.Errorf("threshold %+v, want jge #%d, jt 1, jf 0", prog[1], uint32(3<<30))
	}
	if prog[2].K != 0 || prog[3].K != 1 {
		t.Errorf("returns %d and %d, want 0 and 1", prog[2].K, prog[3].K)
	}
	if got := len(weightedProgram(make1(MaxMembers))); got != 2*MaxMembers {
		t.Errorf("program for %d members has %d instructions", MaxMembers, got)
	}
}

func make1(n int) []float64 {
	w := make([]float64, n)
	for i := range w {
		w[i] = 1
	}
	return w
}

// TestCapWeightKernelWeightedShares: six listeners joined in a known order get a
// program with position-dependent weights (msr1's capacities), and 6000
// connections land on each in proportion to its weight, within 5 binomial
// standard deviations, 5*sqrt(p(1-p)/n) (a false failure about 6e-7 per
// listener). The even spread (16.7 %) is 7 or more deviations from every
// expected share, so the test cannot pass without the program.
func TestCapWeightKernelWeightedShares(t *testing.T) {
	weights := []float64{1024, 279, 984, 279, 905, 866}
	const n = 6000
	fds, port := listeners(t, len(weights))
	attachOrFatal(t, fds[0], weightedProgram(weights))
	counts := count(t, fds, port, n)
	var sum float64
	for _, w := range weights {
		sum += w
	}
	for i, w := range weights {
		p := w / sum
		got := float64(counts[i]) / n
		tol := 5 * math.Sqrt(p*(1-p)/n)
		if math.Abs(got-p) > tol {
			t.Errorf("listener %d: share %.4f, want %.4f within %.4f (counts %v)", i, got, p, tol, counts)
		}
	}
	t.Logf("weights %v: counts %v of %d", weights, counts, n)
}

// TestCapWeightKernelOutOfRangeFallsBackToHash: a program that returns an index past
// the group sends no connection astray; the kernel falls back to its hash
// (net/core/sock_reuseport.c run_bpf_filter: an index >= socks returns NULL,
// and reuseport_select_sock selects by hash). It is the property that makes a
// model that drifted cost a wrong weight and never a misrouted connection,
// and the hash program (index 0xffffffff) relies on it.
func TestCapWeightKernelOutOfRangeFallsBackToHash(t *testing.T) {
	for _, k := range []uint32{3, 7, hashIndex} {
		fds, port := listeners(t, 3)
		attachOrFatal(t, fds[0], IndexProgram(k))
		counts := count(t, fds, port, 300)
		for i, c := range counts {
			if c == 0 {
				t.Errorf("index %d of 3: listener %d got no connection, the fallback is not the hash spread (%v)", k, i, counts)
			}
		}
		t.Logf("index %d of 3: counts %v", k, counts)
	}
}

// TestCapWeightKernelShutRDUnhashesAndTheLastMoves: shutdown(SHUT_RD) of a member,
// with its descriptor still open, takes it out of the group at once and the
// LAST member takes its index (__reuseport_detach_sock). Four listeners; the
// program always says 1; listener 1 is shut down: every connection goes to
// listener 3. The leave of the model rests on both facts.
func TestCapWeightKernelShutRDUnhashesAndTheLastMoves(t *testing.T) {
	fds, port := listeners(t, 4)
	attachOrFatal(t, fds[0], IndexProgram(1))
	if err := unix.Shutdown(fds[1], unix.SHUT_RD); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	open := []int{fds[0], -1, fds[2], fds[3]}
	counts := count(t, open, port, 50)
	if counts[3] != 50 {
		t.Fatalf("after listener 1 left, index 1 went to %v, want all 50 on listener 3", counts)
	}
}

// pinned runs f on a thread locked and pinned to cpu (the engines call
// listen(2) on their loop's pinned thread), and returns its thread id.
func pinned(t *testing.T, cpu int, f func()) int {
	t.Helper()
	done := make(chan int)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		var set unix.CPUSet
		set.Set(cpu)
		if err := unix.SchedSetaffinity(0, &set); err != nil {
			t.Errorf("pin to CPU %d: %v", cpu, err)
		}
		f()
		done <- unix.Gettid()
	}()
	return <-done
}

func allowedCPUs(t *testing.T) []int {
	t.Helper()
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		t.Fatalf("sched_getaffinity: %v", err)
	}
	var out []int
	for c := range len(set) * 64 {
		if set.IsSet(c) {
			out = append(out, c)
		}
	}
	return out
}

// testGroup registers a new port with a plan whose CPUs alternate 1024 and
// 279 over the allowed CPUs, and returns the key, the port and the CPUs.
func testGroup(t *testing.T) (key string, port int, cpus []int, caps map[int]int) {
	t.Helper()
	cpus = allowedCPUs(t)
	if len(cpus) > 4 {
		cpus = cpus[:4]
	}
	caps = map[int]int{}
	for i, c := range cpus {
		caps[c] = 1024
		if i%2 == 1 {
			caps[c] = 279
		}
	}
	fd, p := listener(t, 0)
	_ = unix.Close(fd)
	key = "127.0.0.1:" + strconv.Itoa(p)
	plan := platform.CPUPlan{CPUs: append(cpus, cpus...), Allowed: cpus, Capacity: platform.CapacityDiffer, Capacities: caps}
	r := Register(key, plan, true, nil, "test")
	if r == nil {
		t.Fatal("Register returned nil for capacities that differ")
	}
	t.Cleanup(r.End)
	return key, p, cpus, caps
}

// checkModel is the mapping test at the socket level: for every index i of
// the model a probe that returns i must send a connection to model[i]'s
// socket, and the out-of-range index must still be accepted.
func checkModel(t *testing.T, what, key string, port int) {
	t.Helper()
	m, gen, _ := Snapshot(key)
	fds := make([]int, len(m))
	for i, x := range m {
		fds[i] = x.FD
	}
	for k := 0; k <= len(m); k++ {
		if err := AttachProbe(key, gen, IndexProgram(uint32(k))); err != nil {
			t.Fatalf("%s: probe %d: %v", what, k, err)
		}
		if len(m) == 0 {
			break
		}
		dialOne(t, port)
		got := acceptedOn(t, fds)
		if k < len(m) && got != k {
			t.Errorf("%s: index %d of the model (fd %d) is not the kernel's: the connection went to fd %d", what, k, fds[k], fds[got])
		}
	}
	Restore(key)
}

// recordAttaches makes every attach of the package (the engines' and the
// probes') go through the kernel as before and records the last program, so a
// test can check that a change attached the program of the members that
// remain by itself, before any probe or Restore of the test runs.
func recordAttaches(t *testing.T) *[]unix.SockFilter {
	t.Helper()
	last := new([]unix.SockFilter)
	old := setsockoptFprog
	setsockoptFprog = func(fd, level, opt int, fp *unix.SockFprog) error {
		*last = append([]unix.SockFilter(nil), unsafe.Slice(fp.Filter, fp.Len)...)
		return old(fd, level, opt, fp)
	}
	t.Cleanup(func() { setsockoptFprog = old })
	return last
}

// listenedOn is the CPU each socket's listen(2) ran on, as the test pinned
// it, by the socket's inode: what the model's CPUs are checked against.
var listenedOn = map[uint64]int{}

// listenOn calls Listen for fd on a thread pinned to cpu and records the CPU.
func listenOn(t *testing.T, cpu, fd int, key string) {
	t.Helper()
	pinned(t, cpu, func() {
		if err := Listen(fd, 4096, key); err != nil {
			t.Errorf("Listen: %v", err)
		}
	})
	if ino, ok := inodeOf(fd); ok {
		listenedOn[ino] = cpu
	}
}

// expectAttached checks that the last program attached is the one of key's
// members as they are now, with each member's CPU taken from the thread the
// test pinned for its listen (listenedOn) and its weight from caps (a CPU's
// capacity over its members): neither comes from the model, whose CPUs must
// equal them.
func expectAttached(t *testing.T, what, key string, caps map[int]int, last *[]unix.SockFilter) {
	t.Helper()
	m, _, _ := Snapshot(key)
	if len(m) == 0 {
		return
	}
	cpu := make([]int, len(m))
	onCPU := map[int]int{}
	for i, x := range m {
		ino, _ := inodeOf(x.FD)
		c, ok := listenedOn[ino]
		if !ok {
			t.Fatalf("%s: member fd %d was not listened by listenOn", what, x.FD)
		}
		if x.CPU != c {
			t.Errorf("%s: the model puts member fd %d on CPU %d, its listen ran on a thread pinned to CPU %d", what, x.FD, x.CPU, c)
		}
		cpu[i] = c
		onCPU[c]++
	}
	w := make([]float64, len(m))
	for i := range m {
		w[i] = float64(caps[cpu[i]]) / float64(onCPU[cpu[i]])
	}
	if want := weightedProgram(w); !slices.Equal(*last, want) {
		t.Errorf("%s: the program attached after the change is not the one of the %d members left (got %d instructions, want %d)",
			what, len(m), len(*last), len(want))
	}
}

// TestCapWeightModelFollowsTheKernel drives a group through random joins (Listen, on
// threads pinned to the plan's CPUs) and leaves (Leave, then close), and
// after every change runs the mapping test: the model's order is the
// kernel's. It also checks the weights over the members that exist: a CPU's
// capacity divided by its members.
func TestCapWeightModelFollowsTheKernel(t *testing.T) {
	key, port, cpus, caps := testGroup(t)
	last := recordAttaches(t)
	rnd := rand.New(rand.NewPCG(1, 2))
	var open []int
	t.Cleanup(func() {
		for _, fd := range open {
			Leave(fd)
			_ = unix.Close(fd)
		}
	})
	for step := range 40 {
		join := len(open) < 2 || (len(open) < 8 && rnd.IntN(3) > 0)
		if join {
			cpu := cpus[rnd.IntN(len(cpus))]
			fd, _ := listener(t, port)
			listenOn(t, cpu, fd, key)
			open = append(open, fd)
		} else {
			i := rnd.IntN(len(open))
			fd := open[i]
			Leave(fd)
			_ = unix.Close(fd)
			open = append(open[:i], open[i+1:]...)
		}
		m, _, _ := Snapshot(key)
		if len(m) != len(open) {
			t.Fatalf("step %d: model of %d members, %d sockets listen", step, len(m), len(open))
		}
		onCPU := map[int]int{}
		for _, x := range m {
			onCPU[x.CPU]++
		}
		for _, x := range m {
			if want := float64(caps[x.CPU]) / float64(onCPU[x.CPU]); x.Weight != want {
				t.Errorf("step %d: member on CPU %d weighs %v, want %v", step, x.CPU, x.Weight, want)
			}
		}
		expectAttached(t, "step "+strconv.Itoa(step), key, caps, last)
		checkModel(t, "step "+strconv.Itoa(step), key, port)
	}
}

// TestCapWeightSweepDropsAClosedMember: a member closed without Leave (epoll's one
// such close) is dropped at the next Sweep, Listen or Leave by the kernel's
// rule, and the model is the kernel's again.
func TestCapWeightSweepDropsAClosedMember(t *testing.T) {
	key, port, cpus, caps := testGroup(t)
	last := recordAttaches(t)
	var fds []int
	for i := range 4 {
		fd, _ := listener(t, port)
		listenOn(t, cpus[i%len(cpus)], fd, key)
		fds = append(fds, fd)
	}
	_ = unix.Close(fds[1]) // no Leave
	Sweep()
	if m, _, _ := Snapshot(key); len(m) != 3 {
		t.Fatalf("model of %d members after the sweep, want 3", len(m))
	}
	expectAttached(t, "after the sweep", key, caps, last)
	checkModel(t, "after the sweep", key, port)
	// The same through a join: close without Leave, then a socket that reuses
	// the descriptor number listens.
	_ = unix.Close(fds[0])
	fd, _ := listener(t, port)
	listenOn(t, cpus[0], fd, key)
	if m, _, _ := Snapshot(key); len(m) != 3 {
		t.Fatalf("model of %d members after the join, want 3", len(m))
	}
	expectAttached(t, "after a join that swept", key, caps, last)
	checkModel(t, "after a join that swept", key, port)
	for _, x := range []int{fds[2], fds[3], fd} {
		Leave(x)
		_ = unix.Close(x)
	}
}

// TestCapWeightUnweighableSetSendsAllToTheHash: a member whose thread is not pinned to
// one CPU cannot be weighted: the group gets the hash program (one Warn), and
// every listener takes connections. When it leaves, the weighting is back.
func TestCapWeightUnweighableSetSendsAllToTheHash(t *testing.T) {
	key, port, cpus, caps := testGroup(t)
	last := recordAttaches(t)
	var buf bytes.Buffer
	state.mu.Lock()
	state.groups[key].logger = slog.New(slog.NewTextHandler(&buf, nil))
	state.mu.Unlock()
	var fds []int
	for i := range 2 {
		fd, _ := listener(t, port)
		listenOn(t, cpus[i%len(cpus)], fd, key)
		fds = append(fds, fd)
	}
	// The start-up line is written (Report): from here attach writes its own.
	state.mu.Lock()
	state.groups[key].reported = true
	state.mu.Unlock()
	// The test goroutine's thread is not pinned (it has the whole mask).
	free, _ := listener(t, port)
	runtime.LockOSThread()
	if len(allowedCPUs(t)) < 2 {
		runtime.UnlockOSThread()
		t.Skip("PREMISE: a one-CPU mask: every thread is pinned to one CPU")
	}
	if err := Listen(free, 4096, key); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	runtime.UnlockOSThread()
	fds = append(fds, free)
	if !slices.Equal(*last, hashProgram()) {
		t.Errorf("the join of an unpinned member attached %d instructions, want the hash program", len(*last))
	}
	m, _, _ := Snapshot(key)
	for _, x := range m {
		if x.Weight != 0 {
			t.Errorf("member %+v weighted in a set that cannot be", x)
		}
	}
	if !strings.Contains(buf.String(), "not pinned to one CPU") {
		t.Errorf("no Warn naming why: %q", buf.String())
	}
	counts := count(t, fds, port, 300)
	for i, c := range counts {
		if c == 0 {
			t.Errorf("listener %d got nothing under the hash program: %v", i, counts)
		}
	}
	Leave(free)
	_ = unix.Close(free)
	expectAttached(t, "after the unpinned member left", key, caps, last)
	if m, _, _ := Snapshot(key); len(m) != 2 || m[0].Weight == 0 {
		t.Errorf("after the unpinned member left the model is %v, want 2 weighted members", m)
	}
	for _, fd := range fds[:2] {
		Leave(fd)
		_ = unix.Close(fd)
	}
}

// TestCapWeightRegisterDecides: what Register does for each state of the plan, and the
// one line it logs.
func TestCapWeightRegisterDecides(t *testing.T) {
	differ := map[int]int{0: 1024, 1: 279}
	cases := []struct {
		name    string
		plan    platform.CPUPlan
		enabled bool
		want    bool
		level   string
	}{
		{"off", platform.CPUPlan{CPUs: []int{0, 1}, Capacity: platform.CapacityDiffer, Capacities: differ}, false, false, ""},
		// No capacity difference: modelled for its pauses only (the pause-only
		// regime), with the lines it logged before.
		{"not asked", platform.CPUPlan{CPUs: []int{0, 1}}, true, true, ""},
		{"not asked, ReusePort or DisableCapacityWeighting", platform.CPUPlan{CPUs: []int{0, 1}}, false, false, ""},
		{"alike", platform.CPUPlan{CPUs: []int{0, 1}, Capacity: platform.CapacityAlike}, true, true, ""},
		{"absent", platform.CPUPlan{CPUs: []int{0, 1}, Capacity: platform.CapacityAbsent}, true, true, "DEBUG"},
		{"partial", platform.CPUPlan{CPUs: []int{0, 1}, Capacity: platform.CapacityPartial}, true, true, "INFO"},
		{"not asked, one loop", platform.CPUPlan{CPUs: []int{0}}, true, false, ""},
		{"not asked, more than 2048 loops", platform.CPUPlan{CPUs: make([]int, MaxMembers+1)}, true, false, ""},
		{"one loop", platform.CPUPlan{CPUs: []int{0}, Capacity: platform.CapacityDiffer, Capacities: differ}, true, false, ""},
		{"more than 2048 loops", platform.CPUPlan{CPUs: make([]int, MaxMembers+1), Capacity: platform.CapacityDiffer, Capacities: differ}, true, false, "WARN"},
		{"differ", platform.CPUPlan{CPUs: []int{0, 1}, Capacity: platform.CapacityDiffer, Capacities: differ}, true, true, ""},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		r := Register("127.0.0.1:1", c.plan, c.enabled, log, "test")
		if (r != nil) != c.want {
			t.Errorf("%s: registered %v, want %v", c.name, r != nil, c.want)
		}
		r.End()
		lines := strings.Count(buf.String(), "\n")
		switch {
		case c.level == "" && lines != 0:
			t.Errorf("%s: logged %q, want nothing", c.name, buf.String())
		case c.level != "" && (lines != 1 || !strings.Contains(buf.String(), "level="+c.level)):
			t.Errorf("%s: logged %q, want one %s line", c.name, buf.String(), c.level)
		}
	}
	if state.live.Load() != 0 {
		t.Errorf("%d groups left registered", state.live.Load())
	}
}

// TestCapWeightAlikeAttachesNothing: an address that is not registered (alike CPUs,
// the weighting off, ReusePort) gets no program: Listen is a plain listen(2)
// and the kernel's detach answers ENOENT.
func TestCapWeightAlikeAttachesNothing(t *testing.T) {
	fd, _ := listener(t, 0)
	defer func() { _ = unix.Close(fd) }()
	if err := Listen(fd, 4096, "127.0.0.1:unregistered"); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0)
	if !errors.Is(err, unix.ENOENT) {
		t.Fatalf("detach answered %v, want ENOENT (no program)", err)
	}
}

// TestCapWeightRefusalKeepsTheEvenSpread: a kernel that refuses the option
// (before Linux 4.6 it answers ENOPROTOOPT or EINVAL) fails no listen, logs
// one Warn, and the group keeps the kernel's even spread: nothing is
// attached again for the group's life, and Report says why.
func TestCapWeightRefusalKeepsTheEvenSpread(t *testing.T) {
	key, port, cpus, _ := testGroup(t)
	var buf bytes.Buffer
	state.mu.Lock()
	state.groups[key].logger = slog.New(slog.NewTextHandler(&buf, nil))
	state.mu.Unlock()
	calls := 0
	old := setsockoptFprog
	setsockoptFprog = func(int, int, int, *unix.SockFprog) error {
		calls++
		return unix.ENOPROTOOPT
	}
	t.Cleanup(func() { setsockoptFprog = old })
	var fds []int
	for i := range 3 {
		fd, _ := listener(t, port)
		pinned(t, cpus[i%len(cpus)], func() {
			if err := Listen(fd, 4096, key); err != nil {
				t.Errorf("Listen failed with the option refused: %v", err)
			}
		})
		fds = append(fds, fd)
	}
	if calls != 2 {
		t.Errorf("%d attaches tried, want 2 (the refused program and the hash program, then none)", calls)
	}
	if buf.Len() != 0 {
		t.Errorf("a line before the start-up line: %q", buf.String())
	}
	state.mu.Lock()
	r := &Registration{g: state.groups[key], engine: "test"}
	state.mu.Unlock()
	r.Report()
	if n := strings.Count(buf.String(), "\n"); n != 1 || !strings.Contains(buf.String(), "level=WARN") ||
		!strings.Contains(buf.String(), "even spread") || !strings.Contains(buf.String(), "refused") {
		t.Errorf("Report: %q, want one Warn naming the even spread and the refusal", buf.String())
	}
	setsockoptFprog = old
	counts := count(t, fds, port, 300)
	for i, c := range counts {
		if c == 0 {
			t.Errorf("listener %d got nothing: %v (the even spread gives each a share)", i, counts)
		}
	}
	for _, fd := range fds {
		Leave(fd)
		_ = unix.Close(fd)
	}
}
