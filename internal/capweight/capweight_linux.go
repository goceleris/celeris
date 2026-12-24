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
// A listener that has begun a pause (Pause: its loop keeps accepting for the
// pause's linger, or for a hand-over's wait, then closes) weighs 0 in the
// program for as long as it is paused, while at least one member of the group
// is not: new connections go to the members that stay, and what the paused
// listener has accepted or queued is served as before. With every member
// paused (a pause of the whole server, or the incoming engine of an adaptive
// switch not yet listening) the weights are the normal ones. A CPU's capacity
// is shared among its members that are not paused. Resume ends a pause
// withdrawn before its deadline; a pause that ends in the listener's close
// takes the member out of the model, and its mark with it.
//
// On a host whose CPUs do not differ in capacity (Register with no
// CapacityDiffer) nothing is weighted by capacity: the group is modelled from
// its first listen with equal weights, no program is attached while no member
// is paused, the program of a pause is 1 for each member that is not paused and
// 0 for each that is, and after the last pause ends the group goes back to the
// state it was in with no program: the program is detached
// (SO_DETACH_REUSEPORT_BPF, which like the attach acts on the whole group),
// or, on a kernel that does not know the option, replaced by the hash program,
// which picks the same socket as the kernel does with none.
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
	"unsafe"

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
	// paused is set by Pause, from the loop's thread, once its listener has
	// begun a pause linger, and cleared by Resume; it dies with the member.
	paused bool
}

// Program is what the model believes is attached to a group.
type Program int

// The programs a group can hold.
const (
	ProgramNone     Program = iota // nothing of ours
	ProgramWeighted                // a weighted program
	ProgramHash                    // the hash program (everything to the kernel's hash)
)

func (p Program) String() string {
	switch p {
	case ProgramWeighted:
		return "weighted"
	case ProgramHash:
		return "hash"
	}
	return "none"
}

// group is the model of one registered address's SO_REUSEPORT group.
type group struct {
	addr string
	// pauseOnly is the regime of a host with no capacity difference: no
	// weights by CPU, no program unless a member is paused (weightsOf).
	pauseOnly bool
	regs      int         // engines registered on addr (Register, End)
	caps      map[int]int // capacity per CPU, from the registrations' plans
	members   []member
	gen       uint64 // goes up at every change of members
	logger    *slog.Logger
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
	// giveUps counts the attaches that reached no member the kernel counts in
	// the group (attachLive): each left the group with the program it had.
	// giveUpLogged keeps the Warn to one line per group.
	giveUps      int
	giveUpLogged bool
	// prog is what the model believes the kernel's group holds of ours, last
	// is the program it attached last (for the tests). An empty group is freed
	// with its program, so both are cleared when the model empties.
	prog Program
	last []unix.SockFilter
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
	// attaches and detaches count the programs the package put on a group and
	// took off one, for Totals (the tests' leak check).
	attaches, detaches uint64
	// giveUps counts the attaches that found no member the kernel counts (liveFrom,
	// attachLive), for Totals.
	giveUps uint64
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
// decides from the plan whether new connections on addr are weighted by
// capacity, logs one line when they are not for a reason the operator can act
// on, and returns nil when the address is not modelled at all: engines asked
// not to (enabled false: resource.Config.CapacityWeighted, which the caller's
// ReusePort turns off, and DisableCapacityWeighting turns off for everyone), a
// plan of fewer than 2 loops or more than MaxMembers. Hosts whose CPUs are
// alike, or that export no capacity (most x86 hosts), are silent but for a
// Debug line (absent) or an Info line (partial), as before; they are modelled
// without weights by capacity (the pause-only regime of the package comment:
// no program is attached unless a member is paused).
func Register(addr string, plan platform.CPUPlan, enabled bool, logger *slog.Logger, engine string) *Registration {
	if !enabled {
		return nil
	}
	const evenMsg = ": new connections keep the kernel's even spread (no capacity weighting)"
	pauseOnly := plan.Capacity != platform.CapacityDiffer
	switch {
	case plan.Capacity == platform.CapacityNotAsked || plan.Capacity == platform.CapacityAlike:
	case plan.Capacity == platform.CapacityAbsent:
		if logger != nil {
			logger.Debug(engine+evenMsg, "why", plan.Capacity.String())
		}
	case pauseOnly:
		if logger != nil {
			logger.Info(engine+evenMsg, "why", plan.Capacity.String())
		}
	}
	switch {
	case len(plan.CPUs) < 2:
		return nil
	case len(plan.CPUs) > MaxMembers:
		if !pauseOnly && logger != nil {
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
		g = &group{addr: addr, caps: make(map[int]int), pauseOnly: pauseOnly}
		if !pauseOnly {
			g.logger = logger // the pause-only regime writes no line of its own
		}
		state.groups[addr] = g
		state.live.Add(1)
	}
	if !pauseOnly {
		g.pauseOnly = false
		if g.logger == nil {
			g.logger = logger
		}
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
	if g.pauseOnly {
		state.mu.Unlock()
		return // modelled for its pauses only: no start-up line
	}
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
			// The kernel unhashes it in a moment: the last member takes index i.
			// The program of the group is built for the layout before, and
			// until the attach below the kernel's group has N-1 sockets: a
			// bridge program, right for both layouts, goes on first.
			g.bridge(ino)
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

// Pause records that the loop owning listen socket fd has begun a pause linger
// (its deferlinger.Enter returned a deadline) or a hand-over's wait
// (celeris#1794): from now, while another member of the group is not paused,
// no new connection goes to it (weight 0), and the CPU's capacity is shared
// among the members that are not paused. The socket stays in the group and
// keeps accepting; the linger's close takes it out (Leave). Under the mutex,
// from any thread; a socket that is not a member is left alone. It attaches
// the program again, which is one setsockopt: a pause is cold.
func Pause(fd int) { setPaused(fd, true) }

// Resume undoes Pause for a pause withdrawn before its deadline (the same
// socket serves again): its weight is back, at once, in the model and in the
// program.
func Resume(fd int) { setPaused(fd, false) }

func setPaused(fd int, paused bool) {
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
			m := &g.members[i]
			if m.ino != ino || m.fd != fd {
				continue
			}
			if m.paused == paused {
				return
			}
			m.paused = paused
			g.sweep()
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
// The close that needs it is epoll's, of a listener re-created at a resume
// that finds the abandon mark of celeris#1573 (recreateListenSocket): it is
// closed inside the loop, which then runs its shutdown (epoll calls Sweep
// first thing there). Until then (microseconds) the model holds a member that
// has left: its index is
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
// member that has left. That is not the same skew as a close's: the kernel has
// already moved its last member into the hole, so the model's slot i is a
// different socket from the kernel's (it can be a paused member, which the
// program then picks), and an index the program returns that is past the
// kernel's smaller group is answered by the kernel's hash over the members that
// are left, a paused one among them. The gap lasts from the outside shutdown
// (closeAcceptsInCQ, Abandon) to that member's own Leave, milliseconds
// (INFERENCE, not measured), and it is left as it is on purpose: the model's
// membership is not changed on the listening test, because the kernel's removal
// order is the order of the outside shutdowns, which the model cannot discover.
// All of these happen only while an engine is shutting down or abandoning, so
// the weights skew then and not otherwise. Such a member is kept in the model,
// but no attach goes through it: attachLive takes a member the kernel still
// counts (SO_ACCEPTCONN), and tests it again after the attach.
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
// with target -1, through a member the kernel still counts in the group (see
// attachLive). A set that cannot be weighted (a member whose thread is not
// pinned to one CPU, or whose CPU has no capacity; more than MaxMembers) gets
// the program that sends everything to the hash, so that no program of an
// earlier set stays; while such a set has a paused member and a member that is
// not, and no more than MaxMembers, it gets the program of the pause instead
// (pauseWeights), so that the paused listener still takes no new connection
// (celeris#1794). A pause-only group gets a program only while it has a
// paused member and a member that is not, and none (releaseProgram)
// otherwise. Under state.mu.
func (g *group) attach(target int) {
	if len(g.members) == 0 {
		// An empty group is freed with its program by the kernel.
		g.prog, g.last = ProgramNone, nil
		return
	}
	if g.refused != nil {
		return
	}
	if g.pauseOnly {
		w := g.pauseWeights()
		if w == nil {
			g.releaseProgram()
			return
		}
		prog := weightedProgram(w)
		if g.put(target, prog) {
			g.prog, g.last = ProgramWeighted, prog
		}
		return
	}
	weights, why := g.weightsOf()
	var prog []unix.SockFilter
	kind := ProgramWeighted
	switch w := g.pauseWeights(); {
	case why == "":
		prog = weightedProgram(weights)
	case w != nil && len(w) <= MaxMembers:
		prog = weightedProgram(w)
	default:
		prog = hashProgram()
		kind = ProgramHash
	}
	if !g.put(target, prog) {
		return
	}
	g.prog, g.last = kind, prog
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

// put attaches prog on target (a descriptor that has just listened: the join's),
// or, with target -1, through a member the kernel still counts in the group
// (attachLive), and reports whether the program landed. A kernel's refusal is
// recorded as refuse does, with a Warn line when the group has a logger and its
// start-up line was written. Nothing landing without a refusal (no member the
// kernel counts, or a give-up, which attachLive records) leaves the group as it
// was. Under state.mu.
func (g *group) put(target int, prog []unix.SockFilter) bool {
	var err error
	if target < 0 {
		target, err = g.attachLive(prog)
		if err == nil && target < 0 {
			return false
		}
	} else {
		err = attachProgram(target, prog)
	}
	if err == nil {
		state.attaches++
		return true
	}
	g.refuse(target, err)
	if log, addr := g.logger, g.addr; log != nil && g.reported {
		g.logs = append(g.logs, func() {
			log.Warn("new connections keep the kernel's even spread from now on (no capacity weighting)",
				"addr", addr, "why", "the kernel refused the program", "err", err)
		})
	}
	return false
}

// attachLive attaches prog through the first member the kernel still counts in
// the group (liveFrom), and tests that member again after the setsockopt: the
// test and the setsockopt are not atomic, and a member shut down from outside
// in between (Abandon, the io_uring worker's closeAcceptsInCQ) takes the
// attach into a private group of one, where it succeeds and changes nothing of
// the real group's program (net/core/sock_reuseport.c reuseport_attach_prog on
// an unhashed socket). A member found not counted afterwards is passed over and
// the next one that passes is tried, each member at most once. When none
// takes the program the attach is given up and recorded (giveUp); the group
// keeps its earlier program until the next change. It returns the descriptor
// the program landed on with a nil error, the descriptor and the kernel's
// answer when the kernel refused the attach, or -1 and nil when nothing was
// attached (no member passes the test, or a give-up). Under state.mu.
func (g *group) attachLive(prog []unix.SockFilter) (int, error) {
	missed := false
	for i := g.liveFrom(0); i >= 0; i = g.liveFrom(i + 1) {
		fd := g.members[i].fd
		if err := attachProgram(fd, prog); err != nil {
			return fd, err
		}
		if listening(fd) {
			return fd, nil
		}
		missed = true
	}
	if missed {
		g.giveUp()
	}
	return -1, nil
}

// giveUp records an attach that no member the kernel counts took: the counter
// of the group and of Totals, and one Warn line per group when it has a logger
// and its start-up line was written (as a refusal does). Under state.mu.
func (g *group) giveUp() {
	g.giveUps++
	state.giveUps++
	if log, addr := g.logger, g.addr; log != nil && g.reported && !g.giveUpLogged {
		g.giveUpLogged = true
		g.logs = append(g.logs, func() {
			log.Warn("capacity weighting: a program could not be attached through any listener the kernel counts in the group; the group keeps its earlier program until the next change",
				"addr", addr)
		})
	}
}

// bridge is the step before the shutdown of the member with inode ino: it
// attaches a program that is right for the kernel's group both before the
// shutdown (N sockets, the leaving member at index i) and after it (N-1
// sockets, the last member at index i). It is the weights of the program that
// is attached with 0 for index i and for the last index, so the program
// returns neither the socket that leaves nor the one that moves, and never an
// index past the group's size (which the kernel answers with the hash over the
// members that are left, a paused one among them). The attach that follows
// the shutdown puts the program of the members that stay.
//
// Nothing is attached when the group holds no weighted program of ours, when
// the kernel refused an attach before, when the program never returns either
// index (both weigh 0 already, and no closed member was swept here), or when
// no other index weighs above 0 (a program with nothing left to draw would
// draw everyone). It sweeps first, so that the members that were closed without
// a Leave are out of the layout it is built for. That makes the layout the
// kernel's only if the model holds no member that was shut down from outside and
// is not closed yet (closeAcceptsInCQ, Abandon; see Sweep): until that member's
// own Leave the model's slots differ from the kernel's, the bridge is built for
// the model's, and the gap is left as it is. The model's program (prog, last)
// is not changed, and neither is g.last: the bridge's program is not recorded
// (the next attach that lands rebuilds from the members and replaces it). Under
// state.mu.
func (g *group) bridge(ino uint64) {
	if g.refused != nil || g.prog != ProgramWeighted {
		return
	}
	swept := g.sweep()
	i := g.index(ino)
	if i < 0 {
		return
	}
	var w []float64
	if !g.pauseOnly {
		if weights, why := g.weightsOf(); why == "" {
			w = weights
		}
	}
	if w == nil {
		w = g.pauseWeights() // a pause-only group, or a set that cannot be weighted
	}
	last := len(g.members) - 1
	if w == nil || (!swept && !(w[i] > 0 || w[last] > 0)) {
		return
	}
	w = slices.Clone(w)
	w[i], w[last] = 0, 0
	if !slices.ContainsFunc(w, func(x float64) bool { return x > 0 }) {
		return
	}
	g.put(-1, weightedProgram(w))
}

// refuse is an attach the kernel refused: from then on nothing is attached to
// the group, the even spread stays. A program of an earlier, larger set may
// still be attached (the kernel keeps the old program when a replacement
// fails): replace it by the hash program if the kernel takes that one, else
// take it off, so that a weight 0 never outlives the model that set it. Under
// state.mu.
func (g *group) refuse(target int, err error) {
	g.refused = err
	if herr := attachProgram(target, hashProgram()); herr == nil {
		g.prog, g.last = ProgramHash, hashProgram()
		state.attaches++
		return
	}
	if _, derr := g.detachAny(); derr == nil || errors.Is(derr, unix.ENOENT) || errors.Is(derr, errNoLiveMember) {
		g.prog, g.last = ProgramNone, nil
		if derr == nil {
			state.detaches++
		}
	}
}

// errNoLiveMember is detachAny's answer when no member holds its socket.
var errNoLiveMember = errors.New("capweight: no member holds its socket")

// detachAny takes the group's program off through the first live member the
// kernel still counts in the group. A member that stopped listening (shut down
// by Abandon, #1573, or by the accept CQ's close) still holds its descriptor
// and inode, but it left the group: it is skipped without a call and counts as
// an ENOENT answer (the kernel answers its detach with ENOENT, or, if an attach
// went through it into a private group of one, with that group's program: not
// the group's). So an ENOENT is not the answer of the group until every live
// member has given it.
// It returns the member that answered other than ENOENT (nil: detached) with
// that answer, ENOENT when every live member said so (nothing attached), or
// errNoLiveMember. Under state.mu.
func (g *group) detachAny() (int, error) {
	last := -1
	for _, m := range g.members {
		if ino, ok := inodeOf(m.fd); !ok || ino != m.ino {
			continue
		}
		if !listening(m.fd) {
			// The kernel dropped it from the group: a detach through it answers
			// ENOENT, or, when an attach that went through it just after the
			// shutdown gave it a private group of one, takes that group's
			// program off and leaves the real group's in place. It counts as
			// the ENOENT answer, without asking.
			last = m.fd
			continue
		}
		err := detachProgram(m.fd)
		if err == nil || !errors.Is(err, unix.ENOENT) {
			return m.fd, err
		}
		last = m.fd
	}
	if last < 0 {
		return -1, errNoLiveMember
	}
	return last, fmt.Errorf("every live member answered: %w", unix.ENOENT)
}

// liveFrom is the index of the first member from index start that still holds
// its socket (its inode is the recorded one) and that the kernel still counts
// in the group (SO_ACCEPTCONN reads 1: sk_state is TCP_LISTEN), or -1 (attach
// nothing). liveFrom(0) is the first member an attach goes through. A
// member shut down from outside but not closed (Abandon, #1573, or the accept
// CQ's close) passes the first test and fails the second: the kernel unhashed
// it, so an attach through it does not reach the group. Members are not
// dropped on this test: the model's remove order keeps mirroring the kernel's.
func (g *group) liveFrom(start int) int {
	for i := max(start, 0); i < len(g.members); i++ {
		m := g.members[i]
		if ino, ok := inodeOf(m.fd); ok && ino == m.ino && listening(m.fd) {
			return i
		}
	}
	return -1
}

// listening reports whether the kernel still holds fd as a listener
// (getsockopt SO_ACCEPTCONN: sk_state == TCP_LISTEN, which a shutdown(SHUT_RD)
// of a listener ends).
func listening(fd int) bool {
	v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
	return err == nil && v == 1
}

// releaseProgram takes the program of a pause-only group off, so that the
// group is as it was before any pause: the kernel's own hash picks again. The
// detach acts on the whole group, so any live member will do; ENOENT (nothing
// attached) is the same answer as success. A kernel that does not know the
// option (it came after the attach's 4.6; ENOPROTOOPT or EINVAL) gets the hash
// program instead, which sends every connection to the kernel's hash. Under
// state.mu.
func (g *group) releaseProgram() {
	if g.prog == ProgramNone {
		return
	}
	target, err := g.detachAny()
	switch {
	case errors.Is(err, errNoLiveMember):
		return
	case err == nil:
		state.detaches++
		g.prog, g.last = ProgramNone, nil
	case errors.Is(err, unix.ENOENT):
		g.prog, g.last = ProgramNone, nil
	case g.prog == ProgramHash:
		// Already the hash program: nothing left to try.
	default:
		if herr := attachProgram(target, hashProgram()); herr != nil {
			g.refused = herr
			return
		}
		g.prog, g.last = ProgramHash, hashProgram()
		state.attaches++
	}
}

// pauseWeights is the program of a pause-only group: 1 for each member that
// is not paused, 0 for each that is, or nil when no program is wanted (no
// member paused, or every member paused). It needs no CPU and no pin.
func (g *group) pauseWeights() []float64 {
	paused := 0
	for _, m := range g.members {
		if m.paused {
			paused++
		}
	}
	if paused == 0 || paused == len(g.members) {
		return nil
	}
	w := make([]float64, len(g.members))
	for i, m := range g.members {
		if !m.paused {
			w[i] = 1
		}
	}
	return w
}

// weightsOf returns each member's weight, its CPU's capacity divided by the
// members on that CPU that are not paused, or why the set cannot be weighted.
// A paused member weighs 0 while some member is not paused; with every member
// paused the weights are the normal ones, and a CPU's capacity is shared among
// all its members. The zero is computed here, from the members' marks, at every
// call, so that a member that joins or leaves turns it on or off. A
// pause-only group has no weights by capacity: it returns the weights of its
// pause, or nil.
func (g *group) weightsOf() ([]float64, string) {
	if len(g.members) > MaxMembers {
		return nil, fmt.Sprintf("%d listeners, more than the %d a classic BPF program can index", len(g.members), MaxMembers)
	}
	if g.pauseOnly {
		if w := g.pauseWeights(); w != nil {
			return w, ""
		}
		return nil, "no member is paused"
	}
	paused := 0
	for _, m := range g.members {
		if m.paused {
			paused++
		}
	}
	zero := paused > 0 && paused < len(g.members)
	onCPU := make(map[int]int, len(g.members))
	for _, m := range g.members {
		if m.cpu < 0 {
			return nil, "a loop's thread is not pinned to one CPU"
		}
		if _, ok := g.caps[m.cpu]; !ok {
			return nil, "CPU " + strconv.Itoa(m.cpu) + " has no capacity in the plan"
		}
		if !zero || !m.paused {
			onCPU[m.cpu]++
		}
	}
	w := make([]float64, len(g.members))
	for i, m := range g.members {
		if zero && m.paused {
			continue
		}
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
//	ret #L
//
// with T(k) = floor(2^32 * (w0+...+wk) / sum(w)), so index i is drawn for A in
// [T(i-1), T(i)), and L the last index whose weight is above 0 (N-1 when every
// weight is): a member of weight 0 is never returned, not even for the one
// value of A that the clamped last threshold lets fall through. 2N
// instructions for N weights. Weights that are all 0 (or not numbers) are
// taken as equal: a program that has no one to draw is a program that draws
// everyone, never one with NaN thresholds.
func weightedProgram(weights []float64) []unix.SockFilter {
	weights = usable(weights)
	n := len(weights)
	prog := make([]unix.SockFilter, 0, 2*n)
	prog = append(prog, unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: randomK})
	for i, t := range thresholds(weights) {
		prog = append(prog,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, Jt: 1, Jf: 0, K: t},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: uint32(i)})
	}
	last := n - 1
	for last > 0 && !(weights[last] > 0) {
		last--
	}
	return append(prog, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: uint32(last)})
}

// usable returns weights with every entry that is not a positive finite number
// taken as 0, or all ones when none is positive.
func usable(weights []float64) []float64 {
	out := make([]float64, len(weights))
	found := false
	for i, w := range weights {
		if w > 0 && !math.IsInf(w, 0) {
			out[i] = w
			found = true
		}
	}
	if !found {
		for i := range out {
			out[i] = 1
		}
	}
	return out
}

// thresholds returns T(0)..T(N-2) of weightedProgram.
func thresholds(weights []float64) []uint32 {
	weights = usable(weights)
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

// setsockoptDetach is the detach's setsockopt(2) (SO_DETACH_REUSEPORT_BPF,
// which takes the program off the whole group the socket is in); a test stands
// in a kernel that refuses it or counts it.
var setsockoptDetach = func(fd int) error {
	return unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0)
}

// detachProgram takes the program off fd's group: ENOENT when none is
// attached.
func detachProgram(fd int) error {
	if err := setsockoptDetach(fd); err != nil {
		return fmt.Errorf("setsockopt SO_DETACH_REUSEPORT_BPF: %w", err)
	}
	return nil
}

// SetKernelSeam stands in for the kernel's answer to the package's own attaches
// and detaches, for the engines' tests: attach is called with the descriptor
// and the program before every attach, detach with the descriptor before every
// detach, and an error they return is the kernel's answer (nothing reaches the
// kernel); nil lets the call through, so they can also record. Either may be
// nil. The returned function puts the real ones back. Probes
// (AttachProbe) go through attach too.
func SetKernelSeam(attach func(fd int, prog []unix.SockFilter) error, detach func(fd int) error) (restore func()) {
	state.mu.Lock()
	defer state.mu.Unlock()
	oldA, oldD := setsockoptFprog, setsockoptDetach
	if attach != nil {
		setsockoptFprog = func(fd, level, opt int, fp *unix.SockFprog) error {
			if err := attach(fd, slices.Clone(unsafe.Slice(fp.Filter, fp.Len))); err != nil {
				return err
			}
			return oldA(fd, level, opt, fp)
		}
	}
	if detach != nil {
		setsockoptDetach = func(fd int) error {
			if err := detach(fd); err != nil {
				return err
			}
			return oldD(fd)
		}
	}
	return func() {
		state.mu.Lock()
		defer state.mu.Unlock()
		setsockoptFprog, setsockoptDetach = oldA, oldD
	}
}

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
	Weight       float64 // 0 when the set is not weighted, and for a member Zeroed
	// Paused is the mark Pause set. Zeroed is whether it weighs 0 for it: a
	// paused member does only while another member is not paused.
	Paused, Zeroed bool
}

// Snapshot returns the model of addr in the kernel's order and its
// generation, which goes up at every change (a join, a leave, a pause, a
// resume). For the tests.
func Snapshot(addr string) (members []Member, gen uint64, ok bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	g := state.groups[addr]
	if g == nil {
		return nil, 0, false
	}
	w, _ := g.weightsOf()
	zero := false
	if w != nil {
		paused := 0
		for _, m := range g.members {
			if m.paused {
				paused++
			}
		}
		zero = paused > 0 && paused < len(g.members)
	}
	for i, m := range g.members {
		mm := Member{FD: m.fd, TID: m.tid, CPU: m.cpu, Paused: m.paused, Zeroed: zero && m.paused}
		if w != nil {
			mm.Weight = w[i]
		}
		members = append(members, mm)
	}
	return members, g.gen, true
}

// GroupInfo is what the model of one address holds, for the tests.
type GroupInfo struct {
	Members, Paused int
	Program         Program           // what the model believes the kernel's group holds of ours
	Last            []unix.SockFilter // the program attached last, nil with none
	PauseOnly       bool
	// GiveUps counts the attaches that no member the kernel counts in the
	// group took (a member shut down from outside between the test and the
	// attach): the group kept its earlier program.
	GiveUps int
}

// Info returns the state of addr's model.
func Info(addr string) (GroupInfo, bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	g := state.groups[addr]
	if g == nil {
		return GroupInfo{}, false
	}
	gi := GroupInfo{Members: len(g.members), Program: g.prog, Last: slices.Clone(g.last), PauseOnly: g.pauseOnly, GiveUps: g.giveUps}
	for _, m := range g.members {
		if m.paused {
			gi.Paused++
		}
	}
	return gi, true
}

// Counts is the package's totals over all groups, for the tests that run many
// cycles and check that nothing grows (members, programs).
type Counts struct {
	Groups   int    // addresses registered
	Members  int    // sockets in the models
	Programs int    // groups the models believe hold a program of ours
	Attaches uint64 // programs put on a group, since the process started
	Detaches uint64 // programs taken off a group
	GiveUps  uint64 // attaches that no member the kernel counts in the group took
}

// Totals returns the Counts.
func Totals() Counts {
	state.mu.Lock()
	defer state.mu.Unlock()
	c := Counts{Groups: len(state.groups), Attaches: state.attaches, Detaches: state.detaches, GiveUps: state.giveUps}
	for _, g := range state.groups {
		c.Members += len(g.members)
		if g.prog != ProgramNone {
			c.Programs++
		}
	}
	return c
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
			if err := attachProgram(m.fd, prog); err != nil {
				return err
			}
			// A program of ours is on the group now; the next change or
			// Restore takes it off again in a pause-only group.
			g.prog, g.last = ProgramWeighted, prog
			return nil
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
