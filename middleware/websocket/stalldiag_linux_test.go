//go:build linux

// TEST-ONLY DIAGNOSTIC for celeris#1792. Not for merging.
//
// The question: when something stands still for seconds, did the KERNEL not
// run a thread, or did GO not run a goroutine?
//
// Three pieces, all in _test.go files (no production file changes):
//
//   - A runtime/trace flight recorder runs in the test process.
//   - A WATCHER PROCESS (this test binary, re-executed; see
//     stalldiag_watcher_linux_test.go) reads heartbeats from shared memory
//     (the watcher goroutine of the rig, and a 100 ms ticker goroutine) and
//     the run counters of every event loop thread from /proc. It has its own
//     Go runtime, so it keeps working while this process's Go scheduler, one
//     loop thread, or this whole process stands still. If the kernel does not
//     run the watcher either, its own loop gap says so (selfLag).
//   - When one of them has not run for CELERIS_STALLDIAG_MS (2000), the
//     watcher snapshots /proc/<pid>/task/*/{stat,status,schedstat,wchan,
//     syscall} twice, one second apart, and once more after recovery, then
//     asks this process for the flight recorder's trace.
//
// Arms (CELERIS_STALLDIAG_ARM, else by STRESS_SHARD): "pinned" is the code
// as it is; "unpinned" replaces the epoll engine's pin call with a no-op, so
// the plan, the loop count and the connection steering stay the same and
// only the loop threads' CPU affinity differs.
package websocket

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/trace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	_ "github.com/goceleris/celeris/internal/conn" // for the linkname below
)

// The epoll engine's pin call (internal/engine/epoll/pin_linux.go): the
// "unpinned" arm replaces it.
//
//go:linkname sdPinThreadToCPU github.com/goceleris/celeris/internal/engine/epoll.pinThreadToCPU
var sdPinThreadToCPU func(int) error

// The registry of event loop threads (internal/conn/loopthread_linux.go),
// keyed by thread id: read, never written.
//
//go:linkname sdLoopThreads github.com/goceleris/celeris/internal/conn.loopThreads
var sdLoopThreads sync.Map

const (
	sdMaxLoops = 64
	sdShmSize  = 4096
)

// sdShared is the memory both processes map (a memfd: nothing on disk).
// Times are CLOCK_MONOTONIC nanoseconds.
type sdShared struct {
	watcherBeat atomic.Int64 // the rig's watch goroutine; 0: not watching
	tickerBeat  atomic.Int64 // a plain 100 ms ticker goroutine
	armed       atomic.Int32
	nLoops      atomic.Int32
	loops       [sdMaxLoops]atomic.Int32
	ready       atomic.Int32 // set by the watcher process
	triggers    atomic.Int32 // set by the watcher process
	maxWatcher  atomic.Int64 // longest ages the watcher process saw
	maxTicker   atomic.Int64
	maxLoop     atomic.Int64
	maxSelf     atomic.Int64 // longest gap in the watcher process's own loop
}

func sdMono() int64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return ts.Nano()
}

func sdMap(fd int) (*sdShared, []byte, error) {
	mem, err := unix.Mmap(fd, 0, sdShmSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, nil, err
	}
	return (*sdShared)(unsafe.Pointer(&mem[0])), mem, nil
}

// sdActive is the armed diagnostic, for the rig's watch goroutine.
var sdActive atomic.Pointer[sdShared]

// sdWatcherBeat is called by the rig's watch goroutine on every pass, and
// sdWatcherDone when it stops.
func sdWatcherBeat() {
	if s := sdActive.Load(); s != nil {
		s.watcherBeat.Store(sdMono())
	}
}

func sdWatcherDone() {
	if s := sdActive.Load(); s != nil {
		s.watcherBeat.Store(0)
	}
}

// sdArms maps an arm's name to what it changes before the server starts. It
// returns the undo. A later arm (a network link event) adds a line here.
var sdArms = map[string]func() (undo func()){
	"pinned": func() func() { return func() {} },
	"unpinned": func() func() {
		old := sdPinThreadToCPU
		sdPinThreadToCPU = func(int) error { return nil }
		return func() { sdPinThreadToCPU = old }
	},
}

// sdArmName chooses the arm: CELERIS_STALLDIAG_ARM, else shard n takes
// CELERIS_STALLDIAG_ARMS[(n-1) % len] (default "pinned,unpinned"), so the
// arms alternate shard by shard inside one run.
func sdArmName() string {
	if a := os.Getenv("CELERIS_STALLDIAG_ARM"); a != "" {
		return a
	}
	arms := strings.Split("pinned,unpinned", ",")
	if v := os.Getenv("CELERIS_STALLDIAG_ARMS"); v != "" {
		arms = strings.Split(v, ",")
	}
	n, err := strconv.Atoi(os.Getenv("STRESS_SHARD"))
	if err != nil || n < 1 {
		return arms[0]
	}
	return arms[(n-1)%len(arms)]
}

type sdDiag struct {
	t    *testing.T
	arm  string
	undo func()
	on   bool // recorder and watcher process wanted

	shm       *sdShared
	mem       []byte
	fr        *trace.FlightRecorder
	cmd       *exec.Cmd
	stopW     *os.File
	reqDone   chan struct{}
	tickStop  chan struct{}
	tickDone  chan struct{}
	dir       string
	dumpMu    sync.Mutex
	dumps     []string
	armed     bool
	finished  bool
	injectEnd func()
}

// sdPrepare applies the arm. Call it before the server starts, and defer
// finish() so that it runs before the engine shuts down.
func sdPrepare(t *testing.T) *sdDiag {
	t.Helper()
	d := &sdDiag{t: t, arm: sdArmName(), on: os.Getenv("CELERIS_STALLDIAG") != "0"}
	apply, ok := sdArms[d.arm]
	if !ok {
		t.Fatalf("stalldiag: unknown arm %q", d.arm)
	}
	d.undo = apply()
	// A cleanup runs after every defer of the test, the server's shutdown
	// among them: the pin call is put back once the loops have exited.
	t.Cleanup(d.undo)
	return d
}

func sdOutBase() string {
	if v := os.Getenv("CELERIS_STALLDIAG_DIR"); v != "" {
		return v
	}
	if v := os.Getenv("STRESS_LOG_DIR"); v != "" {
		return filepath.Join(v, "stalldiag") // uploaded with the shard logs
	}
	return filepath.Join(os.TempDir(), "stalldiag")
}

func sdLoopTids() []int {
	var out []int
	sdLoopThreads.Range(func(k, _ any) bool {
		if tid, ok := k.(int); ok {
			out = append(out, tid)
		}
		return true
	})
	slices.Sort(out)
	return out
}

func sdAllowed(tid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/self/task/%d/status", tid))
	if err != nil {
		return "?"
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "Cpus_allowed_list:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return "?"
}

// start arms the recorder, the ticker and the watcher process. Call it once
// the server listens. A failure to arm is logged, never a verdict: the
// reader counts only processes whose log says they were armed.
func (d *sdDiag) start() {
	t := d.t
	tids := sdLoopTids()
	var allowed []string
	for _, tid := range tids {
		allowed = append(allowed, sdAllowed(tid))
	}
	t.Logf("stalldiag: arm=%s loops=%d tids=%v loopCpusAllowed=%s", d.arm, len(tids), tids, strings.Join(allowed, "|"))
	if !d.on {
		t.Logf("stalldiag: disabled (CELERIS_STALLDIAG=0)")
		return
	}
	if err := d.armUp(tids); err != nil {
		t.Logf("stalldiag: NOT ARMED: %v", err)
		d.teardown()
		return
	}
	d.armed = true
	if mode := os.Getenv("CELERIS_STALLDIAG_INJECT"); mode != "" {
		d.injectEnd = sdInjectLocal(t, mode)
	}
}

func (d *sdDiag) armUp(tids []int) error {
	fd, err := unix.MemfdCreate("stalldiag", unix.MFD_CLOEXEC)
	if err != nil {
		return fmt.Errorf("memfd_create: %w", err)
	}
	memf := os.NewFile(uintptr(fd), "stalldiag-shm")
	defer func() { _ = memf.Close() }() // the mapping and the child keep it
	if err := unix.Ftruncate(fd, sdShmSize); err != nil {
		return fmt.Errorf("ftruncate: %w", err)
	}
	if d.shm, d.mem, err = sdMap(fd); err != nil {
		return fmt.Errorf("mmap: %w", err)
	}
	for i, tid := range tids {
		if i == sdMaxLoops {
			break
		}
		d.shm.loops[i].Store(int32(tid))
	}
	d.shm.nLoops.Store(int32(min(len(tids), sdMaxLoops)))

	maxBytes := uint64(256)
	if v, err := strconv.ParseUint(os.Getenv("CELERIS_STALLDIAG_TRACEMB"), 10, 32); err == nil && v > 0 {
		maxBytes = v
	}
	d.fr = trace.NewFlightRecorder(trace.FlightRecorderConfig{MinAge: 40 * time.Second, MaxBytes: maxBytes << 20})
	if err := d.fr.Start(); err != nil {
		d.fr = nil
		return fmt.Errorf("flight recorder: %w", err)
	}

	d.dir = filepath.Join(sdOutBase(), fmt.Sprintf("stall-%s-shard%s-pid%d-%s", runtime.GOARCH,
		os.Getenv("STRESS_SHARD"), os.Getpid(), time.Now().UTC().Format("20060102T150405.000Z")))

	reqR, reqW, err := os.Pipe()
	if err != nil {
		return err
	}
	stopR, stopW, err := os.Pipe()
	if err != nil {
		_ = reqR.Close()
		_ = reqW.Close()
		return err
	}
	cmd := exec.Command("/proc/self/exe")
	cmd.Env = append(os.Environ(),
		sdRoleEnv+"=watcher",
		"CELERIS_STALLDIAG_OUT="+d.dir,
		"CELERIS_STALLDIAG_ARMNAME="+d.arm,
		"GOMAXPROCS=2",
		"GORACE=atexit_sleep_ms=0")
	// stdin, stdout and stderr are /dev/null: go test must never wait on a
	// pipe the watcher process holds.
	cmd.ExtraFiles = []*os.File{memf, reqW, stopR}
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	err = cmd.Start()
	_ = reqW.Close()
	_ = stopR.Close()
	if err != nil {
		_ = reqR.Close()
		_ = stopW.Close()
		return fmt.Errorf("start watcher process: %w", err)
	}
	d.cmd, d.stopW = cmd, stopW
	// So the watcher may read /proc/<tid>/syscall under Yama.
	_ = unix.Prctl(unix.PR_SET_PTRACER, uintptr(cmd.Process.Pid), 0, 0, 0)

	d.reqDone = make(chan struct{})
	go d.serve(reqR)

	d.shm.tickerBeat.Store(sdMono())
	sdActive.Store(d.shm)
	d.tickStop, d.tickDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(d.tickDone)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-d.tickStop:
				return
			case <-tick.C:
				d.shm.tickerBeat.Store(sdMono())
			}
		}
	}()

	for start := time.Now(); d.shm.ready.Load() == 0; {
		if time.Since(start) > 20*time.Second {
			return fmt.Errorf("watcher process not ready after 20s")
		}
		time.Sleep(5 * time.Millisecond)
	}
	d.shm.tickerBeat.Store(sdMono())
	d.shm.armed.Store(1)
	d.t.Logf("stalldiag: armed watcherPid=%d thresholdMs=%d dir=%s", cmd.Process.Pid, sdThreshold().Milliseconds(), d.dir)
	return nil
}

// serve writes a trace when the watcher process asks for one. It ends when
// the watcher process closes the pipe (exits).
func (d *sdDiag) serve(r *os.File) {
	defer close(d.reqDone)
	defer func() { _ = r.Close() }()
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if name, ok := strings.CutPrefix(sc.Text(), "dump "); ok {
			d.dump(name)
		}
	}
}

func (d *sdDiag) dump(name string) {
	d.dumpMu.Lock()
	defer d.dumpMu.Unlock()
	if d.fr == nil {
		return
	}
	start := time.Now()
	path := filepath.Join(d.dir, name)
	err := os.MkdirAll(d.dir, 0o755)
	var n int64
	if err == nil {
		var f *os.File
		if f, err = os.Create(path); err == nil {
			n, err = d.fr.WriteTo(f)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
	}
	d.dumps = append(d.dumps, fmt.Sprintf("%s bytes=%d took=%v err=%v", name, n, time.Since(start).Round(time.Millisecond), err))
}

// finish disarms, ends the watcher process (letting it finish a snapshot and
// its trace request), and logs the summary line.
func (d *sdDiag) finish() {
	if d.finished {
		return
	}
	d.finished = true
	if d.injectEnd != nil {
		d.injectEnd()
	}
	if !d.armed {
		return
	}
	t := d.t
	d.shm.armed.Store(0)
	_ = d.stopW.Close()
	select {
	case <-d.reqDone:
	case <-time.After(60 * time.Second):
		t.Logf("stalldiag: the watcher process did not end in 60s; killing it")
		_ = d.cmd.Process.Kill()
	}
	_ = d.cmd.Wait()
	triggers := d.shm.triggers.Load()
	// A failure the trigger did not see still keeps its trace.
	if (t.Failed() && triggers == 0) || os.Getenv("CELERIS_STALLDIAG_DUMP_ALWAYS") == "1" {
		d.dump("trace-end.out")
	}
	for _, s := range d.dumps {
		t.Logf("stalldiag: trace %s", s)
	}
	ms := func(v *atomic.Int64) int64 { return v.Load() / 1e6 }
	t.Logf("stalldiag: done armed=true arm=%s triggers=%d maxAgeMs watcher=%d ticker=%d loop=%d watcherProcSelfGap=%d traceDumps=%d testFailed=%v dir=%s",
		d.arm, triggers, ms(&d.shm.maxWatcher), ms(&d.shm.maxTicker), ms(&d.shm.maxLoop), ms(&d.shm.maxSelf),
		len(d.dumps), t.Failed(), d.dir)
	d.teardown()
}

func (d *sdDiag) teardown() {
	sdActive.Store(nil)
	if d.tickStop != nil {
		close(d.tickStop)
		<-d.tickDone
		d.tickStop = nil
	}
	if !d.armed && d.cmd != nil {
		_ = d.stopW.Close()
		_ = d.cmd.Process.Kill()
		_ = d.cmd.Wait()
		<-d.reqDone
	}
	if d.fr != nil {
		d.fr.Stop()
		d.fr = nil
	}
	// The mapping stays: the rig's watch goroutine may still hold the
	// pointer (4 KiB, gone with the process).
}
