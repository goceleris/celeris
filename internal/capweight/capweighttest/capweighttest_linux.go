//go:build linux

// Package capweighttest holds what the engines' capacity weighting tests
// share: a plan with capacities on the host's own CPUs, a handler that names
// the thread that served a request, and the two checks every test makes after
// a change of the group (a start, a pause, a resume, a loop's exit, a
// re-create, an adaptive switch): the mapping test and the shares test. Only
// tests import it.
package capweighttest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/platform"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// Big, Mid and Little are the capacities Capacities gives the CPUs. Big and
// Little are those of the host the plan was measured on (msr1: 1024 for its
// fastest CPU, 279 for a little one); Mid is a non-little CPU of a lower
// capacity (520 is just above half of 1024), so that the loops, which stay off
// the little CPUs, are weighed unequally.
const (
	Big    = 1024
	Mid    = 520
	Little = 279
)

// Capacities makes the planner (platform.PlanWorkerCPUsFor) read the calling
// thread's allowed CPUs as a host with little CPUs, until the test ends: in
// mask order the first is Big, the second Mid, the third Little, the fourth
// Big again, and so on. It returns the allowed CPUs and the CPUs that hold a
// loop (the ones that are not Little, in mask order). The engines then start,
// with Workers not set, one loop on each of those CPUs (up to GOMAXPROCS),
// pinned to the host's real CPUs, and weigh them as on a big.LITTLE host. A
// mask of fewer than three CPUs has no little CPU: the test is skipped.
func Capacities(t *testing.T) (allowed, loopCPUs []int) {
	t.Helper()
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		t.Fatalf("sched_getaffinity: %v", err)
	}
	for c := range len(set) * 64 {
		if set.IsSet(c) {
			allowed = append(allowed, c)
		}
	}
	if len(allowed) < 3 {
		t.Skipf("PREMISE: the mask holds %d CPUs; a Big, a Mid and a Little CPU need three", len(allowed))
	}
	caps := make(map[int]int, len(allowed))
	for j, c := range allowed {
		switch j % 3 {
		case 0:
			caps[c] = Big
		case 1:
			caps[c] = Mid
		default:
			caps[c] = Little
		}
		if caps[c] != Little {
			loopCPUs = append(loopCPUs, c)
		}
	}
	writeCapacities(t, caps)
	hostCaps = caps
	t.Cleanup(func() { hostCaps = nil })
	return allowed, loopCPUs
}

// Loops is how many loops an engine starts under Capacities with Workers not
// set: one per non-little CPU, at most the default worker count (GOMAXPROCS,
// at least resource.MinWorkers, 2).
func Loops(loopCPUs []int) int {
	return min(len(loopCPUs), max(runtime.GOMAXPROCS(0), 2))
}

// MaxLoops is the most loops any test of Capacities starts on this host: one
// per CPU of the mask that Capacities does not make Little, at most the
// default worker count. 0 when the mask holds fewer than three CPUs (the
// tests skip). A test that skips for want of io_uring workers asks for this
// many at its top level, where the CI step's allow-list sees the skip.
func MaxLoops() int {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return 0
	}
	var n, j int
	for c := range len(set) * 64 {
		if set.IsSet(c) {
			if j%3 != 2 {
				n++
			}
			j++
		}
	}
	if j < 3 {
		return 0
	}
	return min(n, max(runtime.GOMAXPROCS(0), 2))
}

// writeCapacities makes the planner read caps, a capacity for every allowed
// CPU, from a temporary tree of cpuN/cpu_capacity files until the test ends.
func writeCapacities(t *testing.T, caps map[int]int) {
	t.Helper()
	dir := t.TempDir()
	for c, v := range caps {
		d := filepath.Join(dir, "cpu"+strconv.Itoa(c))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "cpu_capacity"), []byte(strconv.Itoa(v)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(platform.SetCPUDirForTest(dir))
}

// hostCaps is the capacity Capacities gave each CPU: CheckShares takes its
// expected weights from here, never from the model under test.
var hostCaps map[int]int

// AlikeCapacities makes the planner read every allowed CPU as Big until the
// test ends: a host whose CPUs are alike, whatever the test host exports.
func AlikeCapacities(t *testing.T) {
	t.Helper()
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		t.Fatalf("sched_getaffinity: %v", err)
	}
	caps := map[int]int{}
	for c := range len(set) * 64 {
		if set.IsSet(c) {
			caps[c] = Big
		}
	}
	writeCapacities(t, caps)
}

// Handler answers GET / with the id of the thread that ran it (a handler
// runs inline on the loop's own thread), and ends the loop's goroutine with
// runtime.Goexit on GET /exit (celeris#848: the engine takes the loop's
// listener out of the group).
type Handler struct{}

// HandleStream implements stream.Handler.
func (Handler) HandleStream(_ context.Context, s *stream.Stream) error {
	if s.Path == "/exit" {
		runtime.Goexit()
	}
	if s.ResponseWriter == nil {
		return nil
	}
	body := strconv.Itoa(unix.Gettid())
	return s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", strconv.Itoa(len(body))}}, []byte(body))
}

// Get makes one request on a new connection and returns the id of the thread
// that served it.
func Get(dial, path string) (int, error) {
	c, err := net.DialTimeout("tcp", dial, 3*time.Second)
	if err != nil {
		return 0, err
	}
	defer func() {
		// A reset, not a FIN: no TIME_WAIT is left behind by the thousands
		// of connections of a shares test.
		_ = c.(*net.TCPConn).SetLinger(0)
		_ = c.Close()
	}()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")); err != nil {
		return 0, err
	}
	b, err := io.ReadAll(c)
	if err != nil && len(b) == 0 {
		return 0, err
	}
	s := string(b)
	if !strings.HasPrefix(s, "HTTP/1.1 200") {
		return 0, fmt.Errorf("answer %q", s)
	}
	i := strings.Index(s, "\r\n\r\n")
	if i < 0 {
		return 0, fmt.Errorf("answer %q", s)
	}
	return strconv.Atoi(strings.TrimSpace(s[i+4:]))
}

// Exit sends GET /exit on a new connection, after attaching the probe that
// sends it to index k of key's group, and returns the thread id of the member
// it went to. The connection gets no answer: its loop's goroutine ends.
func Exit(t *testing.T, key, dial string, k int) int {
	t.Helper()
	members, gen, ok := capweight.Snapshot(key)
	if !ok || k >= len(members) {
		t.Fatalf("no member %d in the model of %s (%d members)", k, key, len(members))
	}
	if err := capweight.AttachProbe(key, gen, capweight.IndexProgram(uint32(k))); err != nil {
		t.Fatalf("probe: %v", err)
	}
	c, err := net.DialTimeout("tcp", dial, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	_, _ = c.Write([]byte("GET /exit HTTP/1.1\r\nHost: x\r\n\r\n"))
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.ReadAll(c)
	return members[k].TID
}

// WaitMembers waits until key's model holds n members and has not changed
// for 100 ms, and returns them. n 0 waits for the model to be empty (or gone:
// the last registration ended).
func WaitMembers(t *testing.T, key string, n int) []capweight.Member {
	t.Helper()
	var (
		last  uint64
		since time.Time
		got   int
	)
	for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
		m, gen, _ := capweight.Snapshot(key)
		got = len(m)
		if got != n {
			since = time.Time{}
			continue
		}
		if since.IsZero() || gen != last {
			since, last = time.Now(), gen
			continue
		}
		if time.Since(since) >= 100*time.Millisecond {
			return m
		}
	}
	t.Fatalf("the model of %s holds %d members, want %d", key, got, n)
	return nil
}

// CheckMapping is the mapping test: for every index i of key's model, a
// probe program that returns i is attached to the group and a request on a
// new connection to dial must be served by the thread that model[i] names. A
// change of the group between the probe and the answer (the generation moved)
// repeats that index. Then a probe that returns the group's size (out of
// range) must still be served: the kernel falls back to its hash. The
// weighted program is attached again at the end.
func CheckMapping(t *testing.T, what, key, dial string) []capweight.Member {
	t.Helper()
	return CheckMappingHandedOver(t, what, key, dial, nil)
}

// CheckMappingHandedOver is CheckMapping for an adaptive switch's overlap:
// the engine it leaves hands the connections its listeners still accept to
// the arriving engine (celeris#383), so a connection that model[i] names, for
// a member whose thread is in handedOver, is served by another thread. For
// those indices the request must be served by a member of the model; every
// other index must be served by the thread model[i] names.
func CheckMappingHandedOver(t *testing.T, what, key, dial string, handedOver map[int]bool) []capweight.Member {
	t.Helper()
	defer capweight.Restore(key)
	var members []capweight.Member
	for k := 0; ; k++ {
		var (
			done  bool
			tries int
		)
		for ; tries < 50 && !done; tries++ {
			m, gen, ok := capweight.Snapshot(key)
			if !ok {
				t.Fatalf("%s: %s is not registered", what, key)
			}
			members = m
			if k > len(m) {
				return members
			}
			if err := capweight.AttachProbe(key, gen, capweight.IndexProgram(uint32(k))); err != nil {
				if errors.Is(err, capweight.ErrChanged) {
					continue
				}
				t.Fatalf("%s: probe %d: %v", what, k, err)
			}
			tid, err := Get(dial, "/")
			if err != nil {
				t.Fatalf("%s: request with the probe at index %d of %d: %v", what, k, len(m), err)
			}
			if _, gen2, _ := capweight.Snapshot(key); gen2 != gen {
				continue
			}
			done = true
			switch {
			case k == len(m):
				// Out of range: served by some member, through the hash.
				if !slices.ContainsFunc(m, func(x capweight.Member) bool { return x.TID == tid }) {
					t.Errorf("%s: index %d (out of range) was served by thread %d, no member of %v", what, k, tid, m)
				}
			case handedOver[m[k].TID]:
				if !slices.ContainsFunc(m, func(x capweight.Member) bool { return x.TID == tid }) {
					t.Errorf("%s: index %d (a member of the engine the switch leaves) was served by thread %d, no member of %v", what, k, tid, m)
				}
			case tid != m[k].TID:
				t.Errorf("%s: index %d of the model is thread %d (CPU %d), the kernel gave the connection to thread %d (model %v)",
					what, k, m[k].TID, m[k].CPU, tid, m)
			}
		}
		if !done {
			t.Fatalf("%s: the group kept changing under index %d", what, k)
		}
		if k == len(members) {
			t.Logf("%s: mapping of %d members checked, out-of-range index served by the hash", what, len(members))
			return members
		}
	}
}

// CheckShares makes n requests, each on a new connection, with the program
// the ENGINE attached at its last change (it attaches nothing itself: a
// helper that attached the program it then measures would hide an engine
// that does not attach again after a leave), and checks that each loop's
// share is within 5 binomial standard deviations of its weight's share,
// 5*sqrt(p(1-p)/n). The expected weights come from Capacities' map (a CPU's
// capacity divided by the loops on it), not from the model, whose weights
// must equal them. Big 1024 and Mid 520 put a Mid loop's share 5 or more
// deviations away from the even spread at n = 1200 and up to 8 loops, so the
// check cannot pass without the program. A member that is paused and weighs 0
// (Member.Zeroed) is expected to serve nothing at all (its share is exactly 0,
// the program never returns a member of weight 0), and the CPU it sits on is
// shared among the members that are not paused. Run it before any probe of the same state:
// CheckMapping attaches probes and then the model's program itself.
func CheckShares(t *testing.T, what, key, dial string, n int) {
	t.Helper()
	m, gen, _ := capweight.Snapshot(key)
	if hostCaps == nil {
		t.Fatalf("%s: CheckShares needs Capacities", what)
	}
	// Each loop's CPU is its thread's own pin, read from the kernel, never the
	// CPU the model recorded, which must equal it.
	pin := make([]int, len(m))
	onCPU := map[int]int{}
	for i, x := range m {
		c, err := ThreadPin(x.TID)
		if err != nil {
			t.Fatalf("%s: the pin of loop thread %d: %v", what, x.TID, err)
		}
		if c != x.CPU {
			t.Errorf("%s: the model puts loop thread %d on CPU %d, the thread is pinned to CPU %d", what, x.TID, x.CPU, c)
		}
		pin[i] = c
		// A paused member that weighs 0 (Zeroed) leaves its CPU's count: the
		// capacity is shared among the members that are not paused.
		if !x.Zeroed {
			onCPU[c]++
		}
	}
	var sum float64
	want := map[int]float64{}
	for i, x := range m {
		c := pin[i]
		if hostCaps[c] == 0 {
			t.Fatalf("%s: loop thread %d is pinned to CPU %d, which the fixture %v does not list", what, x.TID, c, hostCaps)
		}
		var w float64
		if !x.Zeroed {
			w = float64(hostCaps[c]) / float64(onCPU[c])
		}
		if x.Weight != w {
			t.Errorf("%s: the model weighs the loop on CPU %d %v, want %v (capacity %d over %d loop(s), paused %v)",
				what, c, x.Weight, w, hostCaps[c], onCPU[c], x.Paused)
		}
		sum += w
		want[x.TID] += w
	}
	got := map[int]int{}
	for range n {
		tid, err := Get(dial, "/")
		if err != nil {
			t.Fatalf("%s: request: %v", what, err)
		}
		got[tid]++
	}
	if _, gen2, _ := capweight.Snapshot(key); gen2 != gen {
		t.Fatalf("%s: the group changed during the shares test", what)
	}
	for tid, w := range want {
		p := w / sum
		share := float64(got[tid]) / float64(n)
		tol := 5 * math.Sqrt(p*(1-p)/float64(n))
		if math.Abs(share-p) > tol {
			t.Errorf("%s: thread %d: share %.4f of %d connections, want %.4f within %.4f (model %v, counts %v)",
				what, tid, share, n, p, tol, m, got)
		}
	}
	for tid := range got {
		if _, ok := want[tid]; !ok {
			t.Errorf("%s: thread %d served connections and is no member of the model %v", what, tid, m)
		}
	}
	t.Logf("%s: %d connections over %d loops shared by weight (counts by thread %v)", what, n, len(m), got)
}

// ThreadPin is the one CPU thread tid of this process may run on, read from
// /proc/self/task/<tid>/status (Cpus_allowed_list), as pintest reads it; an
// error when the thread is not pinned to exactly one CPU.
func ThreadPin(tid int) (int, error) {
	b, err := os.ReadFile("/proc/self/task/" + strconv.Itoa(tid) + "/status")
	if err != nil {
		return -1, err
	}
	for _, ln := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(ln, "Cpus_allowed_list:"); ok {
			v = strings.TrimSpace(v)
			c, err := strconv.Atoi(v)
			if err != nil {
				return -1, fmt.Errorf("thread %d is allowed CPUs %q, not one", tid, v)
			}
			return c, nil
		}
	}
	return -1, fmt.Errorf("no Cpus_allowed_list for thread %d", tid)
}

// Check runs CheckShares, then CheckMapping, after a change: the shares
// first, with the program the engine attached, before any probe.
func Check(t *testing.T, what, key, dial string, n int) {
	t.Helper()
	CheckShares(t, what, key, dial, n)
	CheckMapping(t, what, key, dial)
}

// WaitPaused waits until exactly paused members of key's model carry the pause
// mark and have not changed for 100 ms, and returns the model. A member that
// weighs 0 for its mark is Zeroed; zeroed says how many are expected (-1: do not
// check).
func WaitPaused(t *testing.T, key string, paused, zeroed int) []capweight.Member {
	t.Helper()
	var (
		last  uint64
		since time.Time
		got   []capweight.Member
	)
	for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
		m, gen, _ := capweight.Snapshot(key)
		got = m
		p, z := 0, 0
		for _, x := range m {
			if x.Paused {
				p++
			}
			if x.Zeroed {
				z++
			}
		}
		if p != paused || (zeroed >= 0 && z != zeroed) {
			since = time.Time{}
			continue
		}
		if since.IsZero() || gen != last {
			since, last = time.Now(), gen
			continue
		}
		if time.Since(since) >= 100*time.Millisecond {
			return m
		}
	}
	t.Fatalf("the model of %s is %+v, want %d paused and %d zeroed", key, got, paused, zeroed)
	return nil
}

// StandIn is a listener of the engine's SO_REUSEPORT group that is not an
// engine's: it stands for the incoming engine of an adaptive switch, a member
// that is not paused. It joins through capweight.Listen on a thread pinned to
// cpu, like a loop, and Accepted counts (and closes) what its queue holds.
type StandIn struct {
	t        *testing.T
	fd       int
	accepted int
}

// NewStandIn binds a listener to dial's port and joins key's group.
func NewStandIn(t *testing.T, key, dial string, cpu int) *StandIn {
	t.Helper()
	_, ps, err := net.SplitHostPort(dial)
	if err != nil {
		t.Fatalf("dial %q: %v", dial, err)
	}
	port, _ := strconv.Atoi(ps)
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
	done := make(chan error)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		var set unix.CPUSet
		set.Set(cpu)
		if err := unix.SchedSetaffinity(0, &set); err != nil {
			done <- err
			return
		}
		done <- capweight.Listen(fd, 4096, key)
	}()
	if err := <-done; err != nil {
		t.Fatalf("stand-in listen on CPU %d: %v", cpu, err)
	}
	s := &StandIn{t: t, fd: fd}
	t.Cleanup(s.Close)
	return s
}

// FD is the stand-in's descriptor, which is its Member.FD in the model.
func (s *StandIn) FD() int { return s.fd }

// Accepted accepts and closes every connection the stand-in's queue holds and
// returns how many it has accepted in all.
func (s *StandIn) Accepted() int {
	for s.fd >= 0 {
		nfd, _, err := unix.Accept4(s.fd, unix.SOCK_CLOEXEC)
		if err != nil {
			break
		}
		_ = unix.Close(nfd)
		s.accepted++
	}
	return s.accepted
}

// Close leaves the group and closes the listener. Idempotent.
func (s *StandIn) Close() {
	if s.fd < 0 {
		return
	}
	capweight.Leave(s.fd)
	_ = unix.Close(s.fd)
	s.fd = -1
}

// Dials opens n connections to dial at once and keeps them open until the
// returned function closes them (the kernel completes their handshakes on
// whichever listener the group picks).
func Dials(t *testing.T, dial string, n int) (closeAll func()) {
	t.Helper()
	conns := make([]net.Conn, 0, n)
	for range n {
		c, err := net.DialTimeout("tcp", dial, 3*time.Second)
		if err != nil {
			for _, c := range conns {
				_ = c.Close()
			}
			t.Fatalf("dial: %v", err)
		}
		conns = append(conns, c)
	}
	return func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}
}
