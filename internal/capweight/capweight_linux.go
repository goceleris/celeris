//go:build linux

// Package capweight shares a listening address's new connections among the
// native engines' loops in proportion to the capacity of each loop's CPU, on
// a host whose CPUs differ in capacity (arm64 big.LITTLE).
//
// Each loop of the epoll and io_uring engines listens on its own socket of
// one SO_REUSEPORT group, and the kernel spreads new connections evenly over
// the group. A classic BPF program attached to the group with
// SO_ATTACH_REUSEPORT_CBPF chooses the socket instead: it draws a fresh random
// u32 (SKF_AD_RANDOM) and returns the group index i with probability
// w_i / sum(w), 2N instructions for N sockets. Classic BPF needs no privilege
// (an eBPF SK_REUSEPORT program would need CAP_BPF or CAP_SYS_ADMIN on most
// distributions). TCP reuseport groups take the option from Linux 4.6; on an
// older kernel, or on any error, the attach fails, the even spread stays, and
// the engine logs one line.
//
// The program addresses sockets by their index in the kernel's group, so this
// package keeps an exact model of each registered address's group:
//
//   - a socket joins at listen(2), appended at the end (net/ipv4/
//     inet_hashtables.c inet_reuseport_add_sock, net/core/sock_reuseport.c
//     __reuseport_add_sock);
//   - a socket leaves when the kernel unhashes it, and the LAST member takes
//     its index (__reuseport_detach_sock: socks[i] = socks[num_socks-1]);
//   - an index the program returns that is not below the group's size falls
//     back to the kernel's hash (run_bpf_filter, reuseport_select_sock's
//     select_by_hash), so a model that drifted gives a wrong weight, never a
//     connection to a socket that has left;
//   - an empty group is freed with its program; the next listen(2) makes a new
//     group with none.
//
// Every listen(2) of the engines (Listen) and every leave (Leave) of a socket
// of a registered address goes through one mutex, so the order the model
// records is the kernel's. A leave unhashes the socket itself, under that
// mutex, with shutdown(SHUT_RD): on a listening TCP socket it stops listening
// and unhashes it at once (inet_shutdown, tcp_disconnect), whatever other
// references to its file remain (an io_uring accept still armed, a forked
// child's copy), where a close(2) unhashes only at the last reference. The
// caller closes the descriptor afterwards. After every join and every leave
// the program is rebuilt from the members that are left and attached again on
// one of them (an attach replaces the program of the whole group), never
// "once every loop has joined": a loop that exits and never rejoins would
// leave the group unweighted, and a join after start-up would never be
// counted. Weights are taken over the members that exist: a loop's weight is
// its CPU's capacity divided by the members on that CPU, so several loops on
// one CPU split its weight, and an adaptive switch, which has both engines'
// loops in the group for its overlap, shares each CPU among them.
//
// Nothing here runs on the request path: Listen at an engine's start and at a
// listener's re-create (a resume), Leave at a listener's close (a pause, a
// loop's exit, the shutdown), Register and Report in the engines' Listen. With
// no address registered, Listen is one atomic load and listen(2), and Leave
// one atomic load.
package capweight

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/platform"
)

const (
	// randomK is SKF_AD_OFF + SKF_AD_RANDOM: a load from it gives a fresh
	// random u32 (the kernel's bpf_user_rnd_u32).
	randomK = 0xfffff000 + 56
	// MaxMembers is the largest group a program can index: 2N instructions
	// within BPF_MAXINSNS (4096).
	MaxMembers = 2048
	// hashIndex is an index no group reaches: a program that returns it sends
	// every connection to the kernel's hash, the even spread.
	hashIndex = math.MaxUint32
)

// member is one socket of a registered address's group, in the kernel's
// order.
type member struct {
	fd  int    // its descriptor, while it is open
	ino uint64 // its inode: who the descriptor is, checked before each use
	tid int    // the thread that called listen(2), the loop's
	cpu int    // that thread's CPU (-1: not pinned to exactly one)
}

// group is the model of one registered address's SO_REUSEPORT group.
type group struct {
	addr    string
	regs    int         // engines registered on addr (Register, End)
	caps    map[int]int // capacity per CPU, from the registrations' plans
	members []member
	gen     uint64 // goes up at every change of members
	logger  *slog.Logger
	// even is why the last program sent every connection to the hash ("" for
	// a weighted program); evenLogged keeps the Warn to one line per group.
	even       string
	evenLogged bool
	// reported is set by the first Report: until then the start-up line says
	// what attach found, and attach writes no line of its own.
	reported bool
	// refused is the kernel's answer to an attach that failed: from then on
	// nothing is attached to this group, the even spread stays.
	refused error
	// weights and order are those of the last weighted program (for Report).
	weights []float64
	order   []int
	// logs are the lines attach decided to write, written once state.mu is
	// released (unlock): a Logger that blocks must not hold up the listen and
	// the leave of every loop, a pause among them.
	logs []func()
}

var state struct {
	live   atomic.Int32 // groups registered: Listen and Leave look no further while 0
	mu     sync.Mutex   // every listen(2) and leave of a registered address, and every group
	groups map[string]*group
}

// unlock releases state.mu, then writes the lines attach decided on while it
// was held.
func unlock() {
	var logs []func()
	for _, g := range state.groups {
		logs = append(logs, g.logs...)
		g.logs = nil
	}
	state.mu.Unlock()
	for _, f := range logs {
		f()
	}
}

// Registration is one engine's hold on an address's model, from before its
// first loop listens to its Listen's return.
type Registration struct {
	g      *group
	engine string
	ended  bool
}

// Register is called by an engine's Listen before any loop listens. It
// decides from the plan whether new connections on addr are weighted, logs
// one line when they are not for a reason the operator can act on, and
// returns nil then. Hosts whose CPUs are alike, and engines asked not to
// (enabled false: resource.Config.CapacityWeighted, which the caller's
// ReusePort turns off), are silent. A
// host that exports no capacity at all (most x86 hosts) logs at Debug.
func Register(addr string, plan platform.CPUPlan, enabled bool, logger *slog.Logger, engine string) *Registration {
	if !enabled || plan.Capacity == platform.CapacityNotAsked || plan.Capacity == platform.CapacityAlike {
		return nil
	}
	const evenMsg = ": new connections keep the kernel's even spread (no capacity weighting)"
	switch {
	case plan.Capacity == platform.CapacityAbsent:
		if logger != nil {
			logger.Debug(engine+evenMsg, "why", plan.Capacity.String())
		}
		return nil
	case plan.Capacity != platform.CapacityDiffer:
		if logger != nil {
			logger.Info(engine+evenMsg, "why", plan.Capacity.String())
		}
		return nil
	case len(plan.CPUs) < 2:
		return nil
	case len(plan.CPUs) > MaxMembers:
		if logger != nil {
			logger.Warn(engine+evenMsg, "why",
				fmt.Sprintf("%d loops, more than the %d a classic BPF program can index", len(plan.CPUs), MaxMembers))
		}
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.groups == nil {
		state.groups = make(map[string]*group)
	}
	g := state.groups[addr]
	if g == nil {
		g = &group{addr: addr, caps: make(map[int]int), logger: logger}
		state.groups[addr] = g
		state.live.Add(1)
	}
	g.regs++
	for c, v := range plan.Capacities {
		g.caps[c] = v
	}
	return &Registration{g: g, engine: engine}
}

// End drops the registration; the last one on an address ends its model
// (its members have left by then: an engine's Listen returns after its loops
// closed their listeners). Idempotent; nil-safe.
func (r *Registration) End() {
	if r == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if r.ended {
		return
	}
	r.ended = true
	r.g.regs--
	if r.g.regs == 0 && state.groups[r.g.addr] == r.g {
		delete(state.groups, r.g.addr)
		state.live.Add(-1)
	}
}

// Report logs the one start-up line of a registration, once the engine's
// loops listen: the shares of new connections by group index, or why the even
// spread stays. Nil-safe.
func (r *Registration) Report() {
	if r == nil {
		return
	}
	state.mu.Lock()
	g := r.g
	refused, even := g.refused, g.even
	g.reported = true
	if even != "" {
		g.evenLogged = true
	}
	order := slices.Clone(g.order)
	weights := slices.Clone(g.weights)
	n := len(g.members)
	logger := g.logger
	state.mu.Unlock()
	if logger == nil {
		return
	}
	const evenMsg = ": new connections keep the kernel's even spread (no capacity weighting)"
	switch {
	case refused != nil:
		logger.Warn(r.engine+evenMsg, "addr", g.addr, "why", "the kernel refused the program", "err", refused)
	case even != "":
		logger.Warn(r.engine+evenMsg, "addr", g.addr, "why", even)
	case n == 0 || len(weights) == 0:
		logger.Warn(r.engine+evenMsg, "addr", g.addr, "why", "no listener of the address was recorded")
	default:
		var sum float64
		for _, w := range weights {
			sum += w
		}
		shares := make([]string, len(weights))
		for i, w := range weights {
			shares[i] = strconv.FormatFloat(100*w/sum, 'f', 2, 64)
		}
		logger.Info(r.engine+": new connections shared by CPU capacity (SO_ATTACH_REUSEPORT_CBPF)",
			"addr", g.addr, "listeners", n, "group_order_cpus", fmt.Sprint(order),
			"share_percent", strings.Join(shares, " "))
	}
}

// Listen is listen(2) of a native engine's listen socket fd, bound to addr.
// When addr is registered it runs under the mutex, records the join and
// attaches the program again; the attach's errors are the model's, never the
// caller's: Listen fails only when listen(2) does.
func Listen(fd, backlog int, addr string) error {
	if state.live.Load() == 0 {
		return unix.Listen(fd, backlog)
	}
	state.mu.Lock()
	defer unlock()
	if err := unix.Listen(fd, backlog); err != nil {
		return err
	}
	if g := state.groups[addr]; g != nil {
		g.join(fd)
	}
	return nil
}

// Leave takes the listen socket fd out of its group when it is a member of a
// registered address: under the mutex it unhashes the socket
// (shutdown(SHUT_RD)), records the leave and attaches the program again. The
// caller closes fd afterwards, and has already done what it does before a
// close (cancelled an io_uring accept, accepted what the accept queue holds):
// what is still queued is reset here instead of at the close. A socket that is
// not a member (no address registered, or Leave already called) is left
// alone. fd must be open.
func Leave(fd int) {
	if fd < 0 || state.live.Load() == 0 {
		return
	}
	ino, ok := inodeOf(fd)
	if !ok {
		return
	}
	state.mu.Lock()
	defer unlock()
	for _, g := range state.groups {
		for i := range g.members {
			if g.members[i].ino != ino || g.members[i].fd != fd {
				continue
			}
			// The kernel unhashes it now: the last member takes index i.
			_ = unix.Shutdown(fd, unix.SHUT_RD)
			g.sweep()
			if i = g.index(ino); i >= 0 {
				g.remove(i)
			}
			g.gen++
			g.attach(-1)
			return
		}
	}
}

// Sweep drops the members whose socket was closed without a Leave, and
// attaches the program again if it dropped one. Every Listen and Leave sweeps
// too, before it records its own change.
//
// The closes that need it are epoll's, both of a listener re-created at a
// resume and closed inside the loop, which then runs its shutdown (epoll
// calls Sweep first thing there): one whose epoll registration fails, and one
// that finds the abandon mark of celeris#1573 (recreateListenSocket). Until
// then (microseconds) the model holds a member that has left: its index is
// past the kernel's group after the swap, so the program's weights are
// skewed, and no connection goes to a closed socket. A Listen or Leave that
// STARTS after that close sweeps first and stays exact.
//
// Two paths of celeris#1573 take a member out of the kernel's group with
// shutdown(2) and keep its descriptor open, so Sweep does not drop it: its
// own Leave follows in the shutdown of its loop or worker. They are the
// abandon's shutdown of the listeners from outside the loops (the engines'
// Abandon, through abandon.Shutdown) and the io_uring worker's shutdown of its
// listen socket before it closes the accept completions left in the CQ ring
// (closeAcceptsInCQ). Between that shutdown and the Leave the model holds a
// member that has left, with the same skew. All of these happen only while an
// engine is shutting down or abandoning, so the weights skew then and not
// otherwise.
//
// The order can still differ from the kernel's in two
// ways, both of which skew weights only: the close lands inside another
// loop's locked step (after its listen(2) or shutdown, before its sweep), so
// the kernel and the model apply the two changes in opposite orders; or two
// such closes happen before one sweep, which removes by descending index
// where the kernel removed by time.
func Sweep() {
	if state.live.Load() == 0 {
		return
	}
	state.mu.Lock()
	defer unlock()
	for _, g := range state.groups {
		if g.sweep() {
			g.gen++
			g.attach(-1)
		}
	}
}

// join records fd, which has just listened, as the group's last member, and
// attaches the program on it. Under state.mu.
func (g *group) join(fd int) {
	g.sweep()
	ino, _ := inodeOf(fd)
	g.members = append(g.members, member{fd: fd, ino: ino, tid: unix.Gettid(), cpu: threadCPU()})
	g.gen++
	g.attach(fd)
}

// sweep removes the members whose descriptor no longer holds their socket,
// by the kernel's rule (the last takes the hole), and reports whether it
// removed any. A close made without Leave happened at some point before this
// call; if nothing else changed the group in between, the model is exact
// again. Under state.mu.
func (g *group) sweep() bool {
	swept := false
	for i := len(g.members) - 1; i >= 0; i-- {
		if ino, ok := inodeOf(g.members[i].fd); !ok || ino != g.members[i].ino {
			g.remove(i)
			swept = true
		}
	}
	return swept
}

func (g *group) index(ino uint64) int {
	for i := range g.members {
		if g.members[i].ino == ino {
			return i
		}
	}
	return -1
}

// remove is the kernel's __reuseport_detach_sock on the model.
func (g *group) remove(i int) {
	last := len(g.members) - 1
	g.members[i] = g.members[last]
	g.members = g.members[:last]
}

// attach builds the program from the members and attaches it on target, or,
// with target -1, on the first member whose descriptor still holds its
// socket. A set that cannot be weighted (a member whose thread is not pinned
// to one CPU, or whose CPU has no capacity; more than MaxMembers) gets the
// program that sends everything to the hash, so that no program of an earlier
// set stays. Under state.mu.
func (g *group) attach(target int) {
	if len(g.members) == 0 || g.refused != nil {
		// An empty group is freed with its program by the kernel.
		return
	}
	weights, why := g.weightsOf()
	var prog []unix.SockFilter
	if why == "" {
		prog = weightedProgram(weights)
	} else {
		prog = hashProgram()
	}
	if target < 0 {
		for _, m := range g.members {
			if ino, ok := inodeOf(m.fd); ok && ino == m.ino {
				target = m.fd
				break
			}
		}
		if target < 0 {
			return
		}
	}
	if err := attachProgram(target, prog); err != nil {
		g.refused = err
		// A program of an earlier, larger set may still be attached: replace
		// it by the hash program if the kernel takes that one.
		_ = attachProgram(target, hashProgram())
		if log, addr := g.logger, g.addr; log != nil && g.reported {
			g.logs = append(g.logs, func() {
				log.Warn("new connections keep the kernel's even spread from now on (no capacity weighting)",
					"addr", addr, "why", "the kernel refused the program", "err", err)
			})
		}
		return
	}
	if why != "" {
		if log, addr := g.logger, g.addr; !g.evenLogged && g.reported && log != nil {
			g.logs = append(g.logs, func() {
				log.Warn("new connections keep the kernel's even spread while the listeners are these (no capacity weighting)",
					"addr", addr, "why", why)
			})
			g.evenLogged = true
		}
		g.even, g.weights, g.order = why, nil, nil
		return
	}
	g.even = ""
	g.weights = weights
	g.order = g.order[:0]
	for _, m := range g.members {
		g.order = append(g.order, m.cpu)
	}
}

// weightsOf returns each member's weight, its CPU's capacity divided by the
// members on that CPU, or why the set cannot be weighted.
func (g *group) weightsOf() ([]float64, string) {
	if len(g.members) > MaxMembers {
		return nil, fmt.Sprintf("%d listeners, more than the %d a classic BPF program can index", len(g.members), MaxMembers)
	}
	onCPU := make(map[int]int, len(g.members))
	for _, m := range g.members {
		if m.cpu < 0 {
			return nil, "a loop's thread is not pinned to one CPU"
		}
		if _, ok := g.caps[m.cpu]; !ok {
			return nil, "CPU " + strconv.Itoa(m.cpu) + " has no capacity in the plan"
		}
		onCPU[m.cpu]++
	}
	w := make([]float64, len(g.members))
	for i, m := range g.members {
		w[i] = float64(g.caps[m.cpu]) / float64(onCPU[m.cpu])
	}
	return w, ""
}

// threadCPU is the one CPU the calling thread may run on, or -1. The engines'
// loops call listen(2) on their own thread after pinning it.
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

func inodeOf(fd int) (uint64, bool) {
	if fd < 0 {
		return 0, false
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, false
	}
	return st.Ino, true
}

// weightedProgram returns the classic BPF program that picks index i with
// probability weights[i] / sum(weights):
//
//	ld  [SKF_AD_OFF+SKF_AD_RANDOM]  ; A = a fresh random u32
//	jge #T(0), jt 1, jf 0          ; A >= T(0): skip the ret
//	ret #0
//	...
//	jge #T(N-2), jt 1, jf 0
//	ret #N-2
//	ret #N-1
//
// with T(k) = floor(2^32 * (w0+...+wk) / sum(w)), so index i is drawn for A in
// [T(i-1), T(i)). 2N instructions for N weights.
func weightedProgram(weights []float64) []unix.SockFilter {
	n := len(weights)
	prog := make([]unix.SockFilter, 0, 2*n)
	prog = append(prog, unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: randomK})
	for i, t := range thresholds(weights) {
		prog = append(prog,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, Jt: 1, Jf: 0, K: t},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: uint32(i)})
	}
	return append(prog, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: uint32(n - 1)})
}

// thresholds returns T(0)..T(N-2) of weightedProgram.
func thresholds(weights []float64) []uint32 {
	var sum float64
	for _, w := range weights {
		sum += w
	}
	th := make([]uint32, 0, max(len(weights)-1, 0))
	var cum float64
	for i := 0; i < len(weights)-1; i++ {
		cum += weights[i]
		th = append(th, uint32(min(math.Floor(cum/sum*4294967296.0), math.MaxUint32)))
	}
	return th
}

// hashProgram returns an index no group reaches: every connection goes to the
// kernel's hash.
func hashProgram() []unix.SockFilter {
	return []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: hashIndex}}
}

// IndexProgram returns a program that returns index k for every connection:
// the probe of the mapping tests.
func IndexProgram(k uint32) []unix.SockFilter {
	return []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: k}}
}

// setsockoptFprog is the attach's setsockopt(2); a test stands in a kernel
// that refuses the option.
var setsockoptFprog = unix.SetsockoptSockFprog

func attachProgram(fd int, prog []unix.SockFilter) error {
	fp := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	err := setsockoptFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_REUSEPORT_CBPF, &fp)
	runtime.KeepAlive(prog)
	if err != nil {
		return fmt.Errorf("setsockopt SO_ATTACH_REUSEPORT_CBPF: %w", err)
	}
	return nil
}

// Member is one socket of a registered address's model, for the tests.
type Member struct {
	FD, TID, CPU int
	Weight       float64 // 0 when the set is not weighted
}

// Snapshot returns the model of addr in the kernel's order and its
// generation, which goes up at every change. For the tests.
func Snapshot(addr string) (members []Member, gen uint64, ok bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	g := state.groups[addr]
	if g == nil {
		return nil, 0, false
	}
	w, _ := g.weightsOf()
	for i, m := range g.members {
		mm := Member{FD: m.fd, TID: m.tid, CPU: m.cpu}
		if w != nil {
			mm.Weight = w[i]
		}
		members = append(members, mm)
	}
	return members, g.gen, true
}

// ErrChanged is AttachProbe's answer when the model changed since the
// snapshot it was given.
var ErrChanged = errors.New("capweight: the group changed")

// AttachProbe attaches prog to addr's group if the model is still at
// generation gen, on a member whose descriptor still holds its socket. The
// next change of the group replaces it with the weighted program, and so does
// Restore. For the mapping tests.
func AttachProbe(addr string, gen uint64, prog []unix.SockFilter) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	g := state.groups[addr]
	if g == nil || g.gen != gen {
		return ErrChanged
	}
	for _, m := range g.members {
		if ino, ok := inodeOf(m.fd); ok && ino == m.ino {
			return attachProgram(m.fd, prog)
		}
	}
	return ErrChanged
}

// Restore attaches addr's program again, as the next change would. For the
// tests.
func Restore(addr string) {
	state.mu.Lock()
	defer unlock()
	if g := state.groups[addr]; g != nil {
		g.attach(-1)
	}
}
