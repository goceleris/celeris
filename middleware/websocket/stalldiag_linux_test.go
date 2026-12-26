//go:build linux

// The recorder of the two backpressure oracles: built for celeris#1792, kept
// for the closing run of celeris#633. Test code only, and OFF unless
// CELERIS_STALLDIAG asks for it:
//
//	1     record (the closing run)
//	dump  record, and write the trace of every subtest, passed or not
//	stop  record, and a fault: the first handshake stops the whole process
//	      for sdStopFor (SIGSTOP; a shell sends SIGCONT)
//	slow  record, and a fault: the first handshake sleeps past its own
//	      deadline while the process runs on, a failure no stop explains
//
// stop and slow prove the recorder; no real run sets them.
//
// The question it answers: when something stands still for seconds, did the
// whole process stop, did the kernel not run a thread, or did Go not run a
// goroutine?
//
//   - A runtime/trace flight recorder runs in the test process.
//   - A WATCHER PROCESS (this test binary, re-executed; see
//     stalldiag_watcher_linux_test.go) reads heartbeats from shared memory
//     (the watcher goroutine of the rig, and a 100 ms ticker goroutine) and
//     the run counters of every event loop thread from /proc. It has its own
//     Go runtime, so it keeps working while this process's Go scheduler, one
//     loop thread, or this whole process stands still. If the kernel does not
//     run the watcher either, its own loop gap says so.
//   - When one of them has not run for CELERIS_STALLDIAG_MS (1000), the
//     watcher snapshots the threads and the host twice, one second apart, and
//     once more after recovery, then asks this process for the trace.
//   - Every dial or handshake that fails is written into the trace (category
//     "rec633": elapsed time and timeout), and once every connection has
//     dialled, a process with such a failure writes the trace at once, while
//     its start is still in the recorder.
package websocket

import (
	"bufio"
	"context"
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

// The registry of event loop threads (internal/conn/loopthread_linux.go),
// keyed by thread id: read, never written.
//
//go:linkname sdLoopThreads github.com/goceleris/celeris/internal/conn.loopThreads
var sdLoopThreads sync.Map

const (
	sdMaxLoops = 64
	sdShmSize  = 4096
	// sdCategory is the trace log category of a failed attempt.
	sdCategory = "rec633"
	// sdStopFor is how long the "stop" fault holds the process: longer than
	// the handshake's deadline, so that the deadline falls inside the stop.
	sdStopFor = 7 * time.Second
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

// sdActive is the armed recorder's shared memory, for the rig's watch
// goroutine. nil whenever the recorder is off.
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

// sdHandshakeHook is called by wsHandshakePath between setting its deadline
// and writing the request. It is nil except under CELERIS_STALLDIAG=stop or
// slow.
var sdHandshakeHook func()

type sdDiag struct {
	t    *testing.T
	mode string // the CELERIS_STALLDIAG value

	shm      *sdShared
	fr       *trace.FlightRecorder
	cmd      *exec.Cmd
	stopW    *os.File
	reqDone  chan struct{}
	tickStop chan struct{}
	tickDone chan struct{}
	dir      string
	dumpMu   sync.Mutex
	dumps    []string
	armed    bool

	attempts  sync.WaitGroup // one per connection, until it dialled and upgraded or failed to
	failures  atomic.Int64
	connected chan struct{} // closed once attempts are over and their trace written

	finished bool
}

// sdStart arms the recorder for one oracle subtest with conns connections.
// Call it once the server listens and before the first dial. finish must be
// deferred before anything with a time bound is, so that it runs after it, and
// quiet called once the clients are done. It returns nil when the recorder is off; every method does nothing
// on nil. A value of CELERIS_STALLDIAG it does not know fails the test, so
// that a mistyped run is not taken for a recorded one. A failure to arm is
// logged, never a verdict: the reader of the closing run counts only
// processes whose log says they were armed.
func sdStart(t *testing.T, conns int) *sdDiag {
	t.Helper()
	mode := os.Getenv("CELERIS_STALLDIAG")
	switch mode {
	case "", "0":
		return nil
	case "1", "dump", "stop", "slow":
	default:
		t.Errorf("rec633: unknown CELERIS_STALLDIAG %q", mode)
		return nil
	}
	d := &sdDiag{t: t, mode: mode, connected: make(chan struct{})}
	tids := sdLoopTids()
	var allowed []string
	for _, tid := range tids {
		allowed = append(allowed, sdAllowed(tid))
	}
	if err := d.armUp(tids); err != nil {
		t.Logf("rec633: NOT ARMED oracle=%s: %v", t.Name(), err)
		d.teardown()
	} else {
		d.armed = true
		t.Logf("rec633: armed oracle=%s loops=%d tids=%v loopCpusAllowed=%s watcherPid=%d thresholdMs=%d dir=%s",
			t.Name(), len(tids), tids, strings.Join(allowed, "|"), d.cmd.Process.Pid, sdThreshold().Milliseconds(), d.dir)
		sdHandshakeHook = sdFault(t, mode)
	}
	d.attempts.Add(conns)
	go func() {
		defer close(d.connected)
		d.attempts.Wait()
		if d.failures.Load() > 0 {
			d.dump("trace-connect.out")
		}
	}()
	return d
}

// attempted says one connection is past its dial and handshake.
func (d *sdDiag) attempted() {
	if d != nil {
		d.attempts.Done()
	}
}

// failed records one failed dial or handshake: in the trace, at the time of
// the call, with how long the attempt took and what its timeout was, and in
// the test's log. Call it as soon as the attempt returned, then attempted.
func (d *sdDiag) failed(kind string, conn int, begun time.Time, timeout time.Duration, err error) {
	if d == nil {
		return
	}
	elapsed := time.Since(begun)
	rec := fmt.Sprintf("fail oracle=%s kind=%s conn=%d elapsedNs=%d timeoutNs=%d",
		d.t.Name(), kind, conn, elapsed.Nanoseconds(), timeout.Nanoseconds())
	trace.Log(context.Background(), sdCategory, rec)
	d.failures.Add(1)
	d.t.Logf("rec633: %s err=%q", rec, fmt.Sprint(err))
}

// sdFault returns the handshake hook of the fault mode asks for, nil for none.
// One handshake runs it; the others go on.
func sdFault(t *testing.T, mode string) func() {
	var taken atomic.Bool
	switch mode {
	case "stop":
		return func() {
			if !taken.CompareAndSwap(false, true) {
				return
			}
			sh := exec.Command("sh", "-c", fmt.Sprintf("sleep %d; kill -CONT %d", int(sdStopFor.Seconds()), os.Getpid()))
			if err := sh.Start(); err != nil {
				t.Errorf("rec633: fault stop: %v", err)
				return
			}
			t.Logf("rec633: fault: SIGSTOP of the process for %v", sdStopFor)
			if err := syscall.Kill(os.Getpid(), syscall.SIGSTOP); err != nil {
				t.Errorf("rec633: fault stop: %v", err)
			}
			// Let the overdue deadline timers run before this handshake goes on.
			time.Sleep(50 * time.Millisecond)
			go func() { _ = sh.Wait() }()
		}
	case "slow":
		return func() {
			if !taken.CompareAndSwap(false, true) {
				return
			}
			t.Logf("rec633: fault: one handshake sleeps %v", wsHandshakeTimeout+500*time.Millisecond)
			time.Sleep(wsHandshakeTimeout + 500*time.Millisecond)
		}
	}
	return nil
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
	// The mapping is never unmapped: the rig's watch goroutine may still hold
	// the pointer (4 KiB, gone with the process).
	if d.shm, _, err = sdMap(fd); err != nil {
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
		"CELERIS_STALLDIAG_ORACLE="+d.t.Name(),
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

// quiet stops new triggers: the clients are done, and a server shutting down
// is not a stall. It waits for nothing.
func (d *sdDiag) quiet() {
	if d != nil && d.armed {
		d.shm.armed.Store(0)
	}
}

// disarm ends the watcher process, letting it finish a snapshot and its trace
// request, and waits for every trace being written.
func (d *sdDiag) disarm() {
	sdHandshakeHook = nil
	<-d.connected
	if !d.armed {
		return
	}
	d.shm.armed.Store(0)
	_ = d.stopW.Close()
	select {
	case <-d.reqDone:
	case <-time.After(60 * time.Second):
		d.t.Logf("rec633: the watcher process did not end in 60s; killing it")
		_ = d.cmd.Process.Kill()
		<-d.reqDone // a trace it asked for may still be being written
	}
	_ = d.cmd.Wait()
	sdActive.Store(nil)
	close(d.tickStop)
	<-d.tickDone
}

// finish disarms, writes the trace of a failed subtest and logs the summary.
func (d *sdDiag) finish() {
	if d == nil || d.finished {
		return
	}
	d.finished = true
	d.disarm()
	if !d.armed {
		return
	}
	if d.t.Failed() || d.mode == "dump" {
		d.dump("trace-end.out")
	}
	for _, s := range d.dumps {
		d.t.Logf("rec633: trace %s", s)
	}
	ms := func(v *atomic.Int64) int64 { return v.Load() / 1e6 }
	d.t.Logf("rec633: done oracle=%s armed=true triggers=%d maxAgeMs watcher=%d ticker=%d loop=%d watcherProcSelfGap=%d failures=%d traceDumps=%d testFailed=%v dir=%s",
		d.t.Name(), d.shm.triggers.Load(), ms(&d.shm.maxWatcher), ms(&d.shm.maxTicker), ms(&d.shm.maxLoop), ms(&d.shm.maxSelf),
		d.failures.Load(), len(d.dumps), d.t.Failed(), d.dir)
	d.fr.Stop()
}

// teardown undoes a half-made arming.
func (d *sdDiag) teardown() {
	sdActive.Store(nil)
	if d.tickStop != nil {
		close(d.tickStop)
		<-d.tickDone
		d.tickStop = nil
	}
	if d.cmd != nil {
		_ = d.stopW.Close()
		_ = d.cmd.Process.Kill()
		_ = d.cmd.Wait()
		<-d.reqDone
		d.cmd = nil
	}
	if d.fr != nil {
		d.fr.Stop()
		d.fr = nil
	}
}
