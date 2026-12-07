//go:build linux

package epoll

// DIAG PROTOTYPE, branch ab/lpweight-20612b71: not for merge. It measures one
// question on msr1 (arm64 big.LITTLE): with one loop per allowed CPU (the plan
// of celeris #1581, pinned at 20612b71), do the closed-loop cells recover if
// new connections are shared out by CPU capacity instead of evenly? Start-up
// and accept path only; the request path is instruction-identical to 20612b71.
//
// WHAT IT DOES. The kernel hands each new connection of a port to one socket of
// the port's SO_REUSEPORT group, by a hash of the 4-tuple: an even spread. A
// classic BPF program attached to the group (SO_ATTACH_REUSEPORT_CBPF) can
// return the INDEX of the socket instead. At Listen, when every loop is pinned,
// the epoll engine was chosen (never adaptive's sub-engine), and the loops'
// CPUs report capacities (/sys/devices/system/cpu/cpuN/cpu_capacity) that are
// not all equal, the engine attaches a program that draws a random number and
// returns index i with probability weight(i) / sum of weights, where weight(i)
// is the capacity of the CPU of the loop at index i, divided by the number of
// loops on that CPU. Capacities all equal, a file absent or unreadable, a loop
// not pinned, an engine other than epoll: nothing is attached and the start-up
// is today's (createListenSocket takes no lock and makes no extra syscall; see
// lpwListen).
//
// HOW AN INDEX MAPS TO A LOOP. A TCP socket joins its port's group at listen()
// (v7.0 net/ipv4/inet_hashtables.c inet_hash -> inet_reuseport_add_sock ->
// reuseport_add_sock, or reuseport_alloc for the first), and it is appended:
// socks[num_socks++] (net/core/sock_reuseport.c __reuseport_add_sock). So index
// i is the i-th socket to call listen(). The loops call it from their own
// goroutines and race, so while a start-up is registered (lpwBegin to
// lpwReg.end) every listen() of this package is made under lpw.mu, and the
// socket records the CPU its thread is pinned to (the loop's locked thread,
// pinned before createListenSocket runs) in the same order. The socket whose
// listen() completes the set attaches the program, on its own descriptor,
// which is certainly open then. The port-0 hold (bindiag.ResolvePort0) is
// bound but never listens, so it is never in the group. Sockets of ANOTHER
// process or engine on the same port (same uid, SO_REUSEPORT) are in the same
// group and are not seen here: adaptive's io_uring workers are the in-process
// case, and adaptive never attaches.
//
// WHAT THE KERNEL DOES WHEN A SOCKET LEAVES OR REJOINS (written down, not
// solved; the prototype attaches once and never again):
//
//   - An index the program returns that is not below the group's current
//     num_socks falls back to the kernel's hash (sock_reuseport.c
//     run_bpf_filter returns NULL for index >= socks; reuseport_select_sock
//     then goes to select_by_hash). So no connection is ever sent to a socket
//     that has left: the selection is always one of the live listeners.
//   - A socket leaves by close() of a listener (inet_unhash ->
//     reuseport_stop_listen_sock -> reuseport_detach_sock) unless
//     net.ipv4.tcp_migrate_req is 1 (then it moves to the group's closed
//     section, still out of the selection). The hole is filled by the LAST
//     socket: socks[i] = socks[num_socks-1]; num_socks--
//     (__reuseport_detach_sock). So after a leave the last socket serves
//     index i's share, and the last index's share goes to the hash, spread
//     evenly over the live sockets: correct, weights permuted.
//   - PauseAccept (and adaptive's BeginPauseAccept on a switch): every loop
//     closes its listener (closeListenerAfterDrain, after the linger), each a
//     leave as above, staggered over the linger: weights permuted meanwhile.
//     When the last one leaves the group is empty and is freed WITH its
//     program (reuseport_detach_sock -> reuseport_free_rcu ->
//     sk_reuseport_prog_free). ResumeAccept: each loop re-creates its socket
//     (Loop.run, SUSPENDED -> ACTIVE) and they form a NEW group with no
//     program: the even spread, for the rest of the process. Correct, falls
//     back to the even spread (TestLPWeightPauseResume shows it).
//   - A pause withdrawn by ResumeAccept during the linger: no listener was
//     closed, the group and its program stay as they were.
//   - A pause that closed some listeners but not all, then a resume: the
//     re-created sockets are appended to the old group in the order they
//     listen(); the program stays; weights permuted. Correct.
//   - A loop that exits (reportLoopExit, celeris#848) closes its listener: a
//     leave as above, for good. Correct, weights permuted.
//   - A listener re-create that fails (Loop.run logs it and the loop shuts
//     down): that loop has already left; same as an exit.
//   - Shutdown: every listener closes, the group and program are freed.
//   - A pause or re-create DURING start-up, before every loop is listening
//     (a registration still live): the re-created socket is recorded as a
//     join, so the record may no longer be the group's order; not guarded.
//
// KERNEL VERSION. SO_ATTACH_REUSEPORT_CBPF is in Linux 4.5; TCP sockets form a
// reuseport group (sk_reuseport_cb) at listen() from 4.6. Before 4.5 the option
// is unknown and setsockopt returns ENOPROTOOPT; on 4.5 a listening TCP socket
// has no group and it returns EINVAL. A program larger than net.core.optmem_max
// returns ENOMEM. SKF_AD_RANDOM is from 3.18. In every failure the engine logs
// a Warn and goes on with nothing attached: the kernel's even spread.
//
// THE PROGRAM (2N classic BPF instructions for N sockets; T(k) is
// floor(2^32 * (w(0)+...+w(k)) / sum(w))):
//
//	ld  #rand                 ; A = a fresh random u32 (SKF_AD_OFF + SKF_AD_RANDOM)
//	jge #T(0), +1, +0         ; A >= T(0): skip the next instruction
//	ret #0                    ; A < T(0): socket 0
//	jge #T(1), +1, +0
//	ret #1
//	...
//	jge #T(N-2), +1, +0
//	ret #N-2
//	ret #N-1                  ; the rest: the last socket

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

const (
	// lpwRandomK is the k of "ld #rand": SKF_AD_OFF (-0x1000) + SKF_AD_RANDOM
	// (56), as the unsigned k field (include/uapi/linux/filter.h).
	lpwRandomK = 0xfffff000 + 56
	// lpwMaxSockets keeps the program within BPF_MAXINSNS (4096): 2N
	// instructions.
	lpwMaxSockets = 2048
	// listenBacklog is createListenSocket's listen(2) backlog.
	listenBacklog = 4096
)

// cpuCapacityOf reads a CPU's capacity; ok is false when the kernel does not
// export one. A variable so a test can stand in a big.LITTLE host.
var cpuCapacityOf = func(cpu int) (int, bool) {
	b, err := os.ReadFile("/sys/devices/system/cpu/cpu" + strconv.Itoa(cpu) + "/cpu_capacity")
	if err != nil {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return v, err == nil && v > 0
}

// lpw is the registry of the start-ups that weight their listeners. live is
// the only thing createListenSocket reads while none is registered.
var lpw struct {
	live atomic.Int32
	mu   sync.Mutex // serialises listen() while live > 0; guards regs and every lpwReg
	regs map[string]*lpwReg
}

// lpwReg is one start-up's weighting: what it wants and, once the last of its
// sockets has joined, what happened.
type lpwReg struct {
	addr   string
	want   int             // the sockets this start-up creates: one per loop
	weight map[int]float64 // CPU -> the weight of one loop on it
	cpus   []int           // the CPU of each joined socket, in group order
	done   bool
	// Set when done.
	attached   bool
	err        error
	weights    []float64
	thresholds []uint32
}

// lpwPlan decides whether a start-up of the given engine type with loops on
// cpus weights its listeners. It returns the weight of one loop on each CPU,
// or nil and why not. quiet reports a reason that is today's case (no log):
// not the epoll engine, fewer than two loops, capacities absent or alike.
func lpwPlan(et engine.EngineType, cpus []int, capOf func(int) (int, bool)) (weight map[int]float64, why string, quiet bool) {
	if et != engine.Epoll {
		return nil, "not the epoll engine", true
	}
	if len(cpus) < 2 {
		return nil, "fewer than two loops", true
	}
	if len(cpus) > lpwMaxSockets {
		return nil, fmt.Sprintf("%d loops, more than the %d a classic BPF program can index", len(cpus), lpwMaxSockets), false
	}
	caps := make(map[int]int)
	count := make(map[int]int)
	for _, c := range cpus {
		if c < 0 {
			return nil, "a loop is not pinned to a CPU", false
		}
		count[c]++
		if _, seen := caps[c]; seen {
			continue
		}
		v, ok := capOf(c)
		if !ok {
			return nil, "no cpu_capacity for CPU " + strconv.Itoa(c), true
		}
		caps[c] = v
	}
	alike := true
	for _, v := range caps {
		if v != caps[cpus[0]] {
			alike = false
			break
		}
	}
	if alike {
		return nil, "the loops' CPUs have one capacity", true
	}
	weight = make(map[int]float64, len(caps))
	for c, v := range caps {
		weight[c] = float64(v) / float64(count[c])
	}
	return weight, "", false
}

// lpwBegin registers the start-up of e on cpus when lpwPlan says it weights
// its listeners; it returns nil otherwise (and logs why, unless that is
// today's case). Called before any loop starts.
func lpwBegin(cfg resource.Config, cpus []int) *lpwReg {
	weight, why, quiet := lpwPlan(cfg.Engine, cpus, cpuCapacityOf)
	if weight == nil {
		if !quiet && cfg.Logger != nil {
			cfg.Logger.Warn("epoll: capacity weighting of new connections not attached; the kernel's even spread stays", "why", why)
		}
		return nil
	}
	r := &lpwReg{addr: cfg.Addr, want: len(cpus), weight: weight}
	lpw.mu.Lock()
	defer lpw.mu.Unlock()
	if lpw.regs == nil {
		lpw.regs = make(map[string]*lpwReg)
	}
	if lpw.regs[r.addr] != nil {
		if cfg.Logger != nil {
			cfg.Logger.Warn("epoll: capacity weighting of new connections not attached; the kernel's even spread stays",
				"why", "another start-up on "+r.addr+" is registered")
		}
		return nil
	}
	lpw.regs[r.addr] = r
	lpw.live.Add(1)
	return r
}

// end unregisters r; idempotent, nil-safe.
func (r *lpwReg) end() {
	if r == nil {
		return
	}
	lpw.mu.Lock()
	if lpw.regs[r.addr] == r {
		delete(lpw.regs, r.addr)
		lpw.live.Add(-1)
	}
	lpw.mu.Unlock()
}

// finish unregisters r once every loop is listening and logs what happened.
func (r *lpwReg) finish(cfg resource.Config) {
	if r == nil {
		return
	}
	r.end()
	lpw.mu.Lock()
	done, attached, err, cpus := r.done, r.attached, r.err, append([]int(nil), r.cpus...)
	weights, th := r.weights, r.thresholds
	lpw.mu.Unlock()
	if cfg.Logger == nil {
		return
	}
	switch {
	case attached:
		var sum float64
		for _, w := range weights {
			sum += w
		}
		shares := make([]string, len(weights))
		for i, w := range weights {
			shares[i] = strconv.FormatFloat(100*w/sum, 'f', 2, 64)
		}
		cfg.Logger.Info("epoll: new connections shared out by CPU capacity (lpweight DIAG prototype, SO_ATTACH_REUSEPORT_CBPF)",
			"group_order_cpus", fmt.Sprint(cpus), "weights", fmt.Sprint(weights),
			"share_percent", strings.Join(shares, " "), "thresholds", fmt.Sprint(th))
	case !done:
		cfg.Logger.Warn("epoll: capacity weighting of new connections not attached; the kernel's even spread stays",
			"why", fmt.Sprintf("%d of %d sockets joined while registered", len(cpus), r.want))
	default:
		cfg.Logger.Warn("epoll: capacity weighting of new connections not attached; the kernel's even spread stays",
			"why", err.Error(), "group_order_cpus", fmt.Sprint(cpus))
	}
}

// lpwListen is createListenSocket's listen(2). With no start-up registered it
// is exactly listen(2). Otherwise the call is made under lpw.mu, so that the
// order of the joins below is the kernel's group order, and a socket of a
// registered address records its CPU; the one that completes the set
// attaches the program.
func lpwListen(fd int, addr string) error {
	if lpw.live.Load() == 0 {
		return unix.Listen(fd, listenBacklog)
	}
	lpw.mu.Lock()
	defer lpw.mu.Unlock()
	if err := unix.Listen(fd, listenBacklog); err != nil {
		return err
	}
	if r := lpw.regs[addr]; r != nil && !r.done {
		r.join(fd)
	}
	return nil
}

// join records the socket fd that has just joined the group (lpw.mu held).
func (r *lpwReg) join(fd int) {
	r.cpus = append(r.cpus, threadCPU())
	if len(r.cpus) < r.want {
		return
	}
	r.done = true
	w := make([]float64, len(r.cpus))
	for i, c := range r.cpus {
		x, ok := r.weight[c]
		if !ok {
			r.err = fmt.Errorf("the socket at group index %d was created on a thread pinned to CPU %d, which holds no loop of the plan (-1: not pinned to one CPU)", i, c)
			return
		}
		w[i] = x
	}
	prog, th := weightedReuseportProgram(w)
	if err := attachReuseportProgram(fd, prog); err != nil {
		r.err = err
		return
	}
	r.attached, r.weights, r.thresholds = true, w, th
}

// threadCPU is the one CPU the calling thread may run on, or -1.
func threadCPU() int {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil || set.Count() != 1 {
		return -1
	}
	for c := range len(set) * 64 {
		if set.IsSet(c) {
			return c
		}
	}
	return -1
}

// weightedReuseportProgram returns the classic BPF program that gives index i
// of the group the share weights[i] / sum(weights) of new connections, and its
// N-1 thresholds (see the file comment). len(weights) is 2 to lpwMaxSockets.
func weightedReuseportProgram(weights []float64) ([]unix.SockFilter, []uint32) {
	n := len(weights)
	var sum float64
	for _, w := range weights {
		sum += w
	}
	th := make([]uint32, n-1)
	var cum float64
	for i := range n - 1 {
		cum += weights[i]
		t := math.Floor(cum / sum * 4294967296.0)
		th[i] = uint32(min(t, 4294967295))
	}
	prog := make([]unix.SockFilter, 0, 2*n)
	prog = append(prog, unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: lpwRandomK})
	for i, t := range th {
		prog = append(prog,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, Jt: 1, Jf: 0, K: t},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: uint32(i)})
	}
	prog = append(prog, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: uint32(n - 1)})
	return prog, th
}

// attachReuseportProgram attaches prog to the SO_REUSEPORT group of the
// listening socket fd (the whole group, whichever member fd is).
func attachReuseportProgram(fd int, prog []unix.SockFilter) error {
	fp := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	err := unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_REUSEPORT_CBPF, &fp)
	runtime.KeepAlive(prog)
	if err != nil {
		return fmt.Errorf("setsockopt SO_ATTACH_REUSEPORT_CBPF: %w", err)
	}
	return nil
}
