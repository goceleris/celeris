//go:build linux

package epoll

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// lpweight DIAG prototype tests (lpweight_linux.go).

// lpwListeners opens n SO_REUSEPORT listeners on one loopback port, in order
// (socket i calls listen() i-th, so it is index i of the group), without
// TCP_DEFER_ACCEPT, non-blocking.
func lpwListeners(t *testing.T, n int) (fds []int, port int) {
	t.Helper()
	for i := range n {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("socket: %v", err)
		}
		if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
			t.Fatalf("SO_REUSEPORT: %v", err)
		}
		if err := unix.Bind(fd, &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			t.Fatalf("bind %d: %v", i, err)
		}
		if err := unix.Listen(fd, 4096); err != nil {
			t.Fatalf("listen %d: %v", i, err)
		}
		if port == 0 {
			sa, err := unix.Getsockname(fd)
			if err != nil {
				t.Fatalf("getsockname: %v", err)
			}
			port = sa.(*unix.SockaddrInet4).Port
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

// lpwCounter accepts on every open listener of fds (a closed one is -1) until
// stopped, closing each accepted connection at once, and counts per listener.
type lpwCounter struct {
	mu     sync.Mutex
	counts []int
	total  int
	stop   chan struct{}
	done   chan struct{}
}

func lpwCount(fds []int) *lpwCounter {
	c := &lpwCounter{counts: make([]int, len(fds)), stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		for {
			select {
			case <-c.stop:
				return
			default:
			}
			var pfds []unix.PollFd
			var idx []int
			for i, fd := range fds {
				if fd >= 0 {
					pfds = append(pfds, unix.PollFd{Fd: int32(fd), Events: unix.POLLIN})
					idx = append(idx, i)
				}
			}
			if _, err := unix.Poll(pfds, 20); err != nil && !errors.Is(err, unix.EINTR) {
				return
			}
			for j, p := range pfds {
				if p.Revents&unix.POLLIN == 0 {
					continue
				}
				for {
					nfd, _, err := unix.Accept4(int(p.Fd), unix.SOCK_CLOEXEC)
					if err != nil {
						break
					}
					_ = unix.Close(nfd)
					c.mu.Lock()
					c.counts[idx[j]]++
					c.total++
					c.mu.Unlock()
				}
			}
		}
	}()
	return c
}

// wait waits until n connections were accepted (or 10 s), stops, and returns
// the counts.
func (c *lpwCounter) wait(t *testing.T, n int) []int {
	t.Helper()
	for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
		c.mu.Lock()
		got := c.total
		c.mu.Unlock()
		if got >= n {
			break
		}
	}
	close(c.stop)
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.total != n {
		t.Fatalf("accepted %d connections of %d dialled (per listener %v)", c.total, n, c.counts)
	}
	return append([]int(nil), c.counts...)
}

// lpwDial makes n connections to port and resets each at close (SO_LINGER 0),
// so that no TIME_WAIT is left to use up the ephemeral ports.
func lpwDial(t *testing.T, port, n int) {
	t.Helper()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	for i := range n {
		c, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatalf("dial %d of %d: %v", i, n, err)
		}
		_ = c.(*net.TCPConn).SetLinger(0)
		_ = c.Close()
	}
}

// TestLPWeightShares: N=6 listeners joined in a known order get a program with
// known, position-dependent weights (an msr1-like mix of big and little
// capacities), and 20,000 connections land on each listener in proportion to
// its weight. TOLERANCE: each listener's share is within 5 binomial standard
// deviations of its expected share, 5*sqrt(p(1-p)/n): at n = 20,000 that is
// 0.6 to 1.5 percentage points (false-failure chance about 6e-7 per listener).
// The even spread (16.67 % each) is 4 to 23 such deviations away from every
// expected share, so the test cannot pass without the program. It also
// confirms on the test kernel that index i is the i-th socket to listen().
func TestLPWeightShares(t *testing.T) {
	weights := []float64{1024, 279, 984, 279, 905, 866}
	const n = 20000
	fds, port := lpwListeners(t, len(weights))
	prog, th := weightedReuseportProgram(weights)
	if len(prog) != 2*len(weights) || len(th) != len(weights)-1 {
		t.Fatalf("program of %d instructions, %d thresholds", len(prog), len(th))
	}
	if err := attachReuseportProgram(fds[0], prog); err != nil {
		t.Fatalf("attach: %v", err)
	}
	c := lpwCount(fds)
	lpwDial(t, port, n)
	counts := c.wait(t, n)
	var sum float64
	for _, w := range weights {
		sum += w
	}
	for i, w := range weights {
		p := w / sum
		got := float64(counts[i]) / n
		tol := 5 * math.Sqrt(p*(1-p)/n)
		t.Logf("LPW-SHARE listener %d weight %.0f expected %.2f %% got %.2f %% (%d) tolerance %.2f points", i, w, 100*p, 100*got, counts[i], 100*tol)
		if math.Abs(got-p) > tol {
			t.Errorf("listener %d: share %.4f, want %.4f within %.4f", i, got, p, tol)
		}
	}
}

// TestLPWeightOutOfRangeFallsBackToHash: a program that returns an index past
// the group sends no connection astray: the kernel falls back to its hash
// (sock_reuseport.c run_bpf_filter: index >= socks returns NULL).
func TestLPWeightOutOfRangeFallsBackToHash(t *testing.T) {
	fds, port := lpwListeners(t, 3)
	prog := []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: 7}}
	if err := attachReuseportProgram(fds[0], prog); err != nil {
		t.Fatalf("attach: %v", err)
	}
	c := lpwCount(fds)
	lpwDial(t, port, 600)
	counts := c.wait(t, 600)
	t.Logf("LPW-OUTOFRANGE index 7 of 3: per listener %v", counts)
	for i, k := range counts {
		if k == 0 {
			t.Errorf("listener %d got no connection: the fallback is not the hash spread (%v)", i, counts)
		}
	}
}

// TestLPWeightLeaveMovesTheLast: when a socket leaves the group, the LAST one
// takes its index (sock_reuseport.c __reuseport_detach_sock), and the old last
// index is out of range (the hash). Four listeners; the program always says 1;
// listener 1 closes: every connection goes to listener 3. Then a program that
// always says 3 (now past the three left) spreads by the hash.
func TestLPWeightLeaveMovesTheLast(t *testing.T) {
	fds, port := lpwListeners(t, 4)
	if err := attachReuseportProgram(fds[0], []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: 1}}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	c := lpwCount(fds)
	lpwDial(t, port, 50)
	if counts := c.wait(t, 50); counts[1] != 50 {
		t.Fatalf("before the leave, index 1 is listener 1: per listener %v", counts)
	}
	_ = unix.Close(fds[1])
	fds[1] = -1 // the Cleanup must not close the number again
	live := fds
	c = lpwCount(live)
	lpwDial(t, port, 50)
	counts := c.wait(t, 50)
	t.Logf("LPW-LEAVE listener 1 closed, program says 1: per listener %v", counts)
	if counts[3] != 50 {
		t.Fatalf("after listener 1 left, index 1 should be listener 3 (the last moved into the hole): per listener %v", counts)
	}
	if err := attachReuseportProgram(fds[0], []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: 3}}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	c = lpwCount(live)
	lpwDial(t, port, 300)
	counts = c.wait(t, 300)
	t.Logf("LPW-LEAVE program says 3 of 3 left: per listener %v", counts)
	if counts[0] == 0 || counts[2] == 0 || counts[3] == 0 {
		t.Fatalf("index 3 of a 3-socket group should fall back to the hash over all three: %v", counts)
	}
}

// TestLPWeightPlan: lpwPlan attaches nothing when the CPUs are alike, when
// a capacity is absent, for an engine other than epoll (adaptive's sub-engine)
// or with a loop unpinned; otherwise one loop's weight is its CPU's capacity
// over the loops on that CPU.
func TestLPWeightPlan(t *testing.T) {
	caps := map[int]int{0: 1024, 1: 1024, 2: 279, 3: 279, 4: 984}
	capOf := func(c int) (int, bool) { v, ok := caps[c]; return v, ok }
	for _, tc := range []struct {
		name  string
		et    celerisengine.EngineType
		cpus  []int
		nilW  bool
		quiet bool
	}{
		{"alike", celerisengine.Epoll, []int{0, 1}, true, true},
		{"alike-little", celerisengine.Epoll, []int{2, 3}, true, true},
		{"absent", celerisengine.Epoll, []int{0, 7}, true, true},
		{"adaptive", celerisengine.Adaptive, []int{0, 2}, true, true},
		{"iouring", celerisengine.IOUring, []int{0, 2}, true, true},
		{"one-loop", celerisengine.Epoll, []int{2}, true, true},
		{"unpinned", celerisengine.Epoll, []int{0, -1, 2}, true, false},
		{"big-little", celerisengine.Epoll, []int{0, 1, 2, 3, 4}, false, false},
		{"two-on-one", celerisengine.Epoll, []int{0, 2, 0}, false, false},
	} {
		w, why, quiet := lpwPlan(tc.et, tc.cpus, capOf)
		if (w == nil) != tc.nilW || quiet != tc.quiet {
			t.Errorf("%s: weights %v why %q quiet %v; want nil %v quiet %v", tc.name, w, why, quiet, tc.nilW, tc.quiet)
		}
		if tc.name == "two-on-one" && (w[0] != 512 || w[2] != 279) {
			t.Errorf("two loops on CPU 0 should each weigh 1024/2: %v", w)
		}
	}
	prog, th := weightedReuseportProgram([]float64{3, 1})
	if th[0] != 3<<30 || len(prog) != 4 || prog[0].K != 0xfffff038 || prog[1].Jt != 1 || prog[2].K != 0 || prog[3].K != 1 {
		t.Errorf("program for weights 3,1: %+v thresholds %v", prog, th)
	}
}

// lpwBuf is a goroutine-safe log sink.
type lpwBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lpwBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lpwBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// startLPW starts an epoll engine of loops loops on 127.0.0.1:0 with the CPU
// capacities capOf, and returns it with its log.
func startLPW(t *testing.T, loops int, capOf func(int) (int, bool)) (*Engine, *lpwBuf) {
	t.Helper()
	old := cpuCapacityOf
	cpuCapacityOf = capOf
	t.Cleanup(func() { cpuCapacityOf = old })
	logs := &lpwBuf{}
	e, err := New(resource.Config{
		Addr:               "127.0.0.1:0",
		Engine:             celerisengine.Epoll,
		Protocol:           celerisengine.HTTP1,
		Logger:             slog.New(slog.NewTextHandler(logs, nil)),
		DisableDeferAccept: true,
		Resources:          resource.Resources{Workers: loops},
	}, respondingHandler{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Listen(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	for dl := time.Now().Add(5 * time.Second); e.Addr() == nil; time.Sleep(time.Millisecond) {
		if time.Now().After(dl) {
			t.Fatalf("engine did not publish an address in 5 s; log:\n%s", logs)
		}
	}
	if n := lpw.live.Load(); n != 0 {
		t.Fatalf("%d start-ups still registered after Listen published its address", n)
	}
	return e, logs
}

// lpwDetach asks the kernel whether the engine's listen group has a program:
// SO_DETACH_REUSEPORT_BPF (Linux 5.3) returns 0 and removes it if it has one,
// ENOENT if not. It removes the program, so it is a test's last look.
func lpwDetach(t *testing.T, port int) error {
	t.Helper()
	for _, k := range census895(t).socks[port] {
		if k.listening {
			return unix.SetsockoptInt(k.fd, unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0)
		}
	}
	t.Fatalf("no listening socket on port %d", port)
	return nil
}

func lpwGets(t *testing.T, port, n int) {
	t.Helper()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	for range n {
		get895(t, addr)
	}
}

// TestLPWeightAlikeAttachesNothing: with every loop's CPU at one capacity the
// engine attaches nothing (the kernel says ENOENT to a detach), logs nothing
// about it, and serves.
func TestLPWeightAlikeAttachesNothing(t *testing.T) {
	e, logs := startLPW(t, 4, func(int) (int, bool) { return 1024, true })
	port := portOf895(t, e.Addr())
	lpwGets(t, port, 20)
	if s := logs.String(); strings.Contains(s, "capacity") {
		t.Errorf("alike CPUs logged about capacity weighting:\n%s", s)
	}
	if err := lpwDetach(t, port); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("alike CPUs: detach says %v, want ENOENT (no program attached)", err)
	}
	// And a capacity file absent: the same.
	e2, logs2 := startLPW(t, 4, func(int) (int, bool) { return 0, false })
	port2 := portOf895(t, e2.Addr())
	if s := logs2.String(); strings.Contains(s, "capacity") {
		t.Errorf("absent capacities logged about capacity weighting:\n%s", s)
	}
	if err := lpwDetach(t, port2); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("absent capacities: detach says %v, want ENOENT", err)
	}
}

// lpwBigLittle is a capacity map on the CPUs the loops are planned on: even
// CPUs big, odd CPUs little.
func lpwBigLittle(c int) (int, bool) {
	if c%2 == 0 {
		return 1024, true
	}
	return 279, true
}

// TestLPWeightPauseResume: with capacities that differ the engine attaches the
// program (its Info line names the group order; the kernel's detach finds a
// program), serves; after a full PauseAccept and ResumeAccept new connections
// still land on live loops (every GET answered), and the group the resume built
// has no program: the even spread, as lpweight_linux.go says.
func TestLPWeightPauseResume(t *testing.T) {
	e, logs := startLPW(t, 4, lpwBigLittle)
	port := portOf895(t, e.Addr())
	s := logs.String()
	if !strings.Contains(s, "new connections shared out by CPU capacity") {
		t.Fatalf("no attach line; log:\n%s", s)
	}
	for _, ln := range strings.Split(s, "\n") {
		if strings.Contains(ln, "CPU capacity") {
			t.Logf("LPW-ATTACH %s", ln)
		}
	}
	lpwGets(t, port, 200)
	if err := e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	if n := census895(t).listening[port]; n != 0 {
		t.Fatalf("%d listeners after PauseAccept, want 0", n)
	}
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	for dl := time.Now().Add(3 * time.Second); census895(t).listening[port] < 4; time.Sleep(time.Millisecond) {
		if time.Now().After(dl) {
			t.Fatalf("%d listeners 3 s after ResumeAccept, want 4", census895(t).listening[port])
		}
	}
	lpwGets(t, port, 400)
	if err := lpwDetach(t, port); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("after pause and resume: detach says %v, want ENOENT (the new group has no program)", err)
	}
	lpwGets(t, port, 20)
}

// TestLPWeightAttached: the same start-up, and the kernel confirms the group
// has a program before any pause (a separate engine: the detach removes it).
func TestLPWeightAttached(t *testing.T) {
	e, _ := startLPW(t, 4, lpwBigLittle)
	port := portOf895(t, e.Addr())
	lpwGets(t, port, 50)
	if err := lpwDetach(t, port); err != nil {
		t.Fatalf("detach says %v, want 0 (a program is attached)", err)
	}
	lpwGets(t, port, 20)
}
