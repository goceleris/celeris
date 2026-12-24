//go:build linux

// TEST-ONLY DIAGNOSTIC for celeris#1792: the watcher process, and the
// injected stalls that prove the trigger. See stalldiag_linux_test.go.
//
// The watcher process writes NOTHING unless it triggers, and ends when the
// test process closes the stop pipe or dies (the kernel closes it then).
package websocket

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	sdRoleEnv     = "CELERIS_STALLDIAG_ROLE"
	sdPoll        = 100 * time.Millisecond
	sdMaxTriggers = 2
	// sdRecoverCap: how long after a trigger the third snapshot and the
	// trace wait for everything to run again.
	sdRecoverCap = 30 * time.Second
)

func init() {
	if os.Getenv(sdRoleEnv) != "watcher" {
		return
	}
	sdWatcherMain()
	os.Exit(0)
}

func sdThreshold() time.Duration {
	if v, err := strconv.Atoi(os.Getenv("CELERIS_STALLDIAG_MS")); err == nil && v >= 200 {
		return time.Duration(v) * time.Millisecond
	}
	return 2 * time.Second
}

// sdRead is a /proc file as one string; an error is the text, so that it is
// on record.
func sdRead(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "error: " + err.Error() + "\n"
	}
	if len(b) > 0 && b[len(b)-1] != '\n' {
		b = append(b, '\n')
	}
	return string(b)
}

// sdThreads is stat, status, schedstat, wchan and syscall of every thread of
// pid. Each thread's block starts with "== thread <tid> at=<monotonic ns>".
func sdThreads(pid int) string {
	var b strings.Builder
	dir := fmt.Sprintf("/proc/%d/task", pid)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "error: " + err.Error() + "\n"
	}
	fmt.Fprintf(&b, "== snapshot at=%d utc=%s\n", sdMono(), time.Now().UTC().Format(time.RFC3339Nano))
	for _, e := range ents {
		td := dir + "/" + e.Name()
		fmt.Fprintf(&b, "== thread %s at=%d\n", e.Name(), sdMono())
		// schedstat and stat first: they are what moves.
		for _, f := range []string{"schedstat", "stat", "wchan", "syscall", "status"} {
			for _, l := range strings.Split(strings.TrimRight(sdRead(td+"/"+f), "\n"), "\n") {
				b.WriteString(f + ": " + l + "\n")
			}
		}
	}
	return b.String()
}

// sdHost is the host's side: counters, pressure, interrupts, frequencies,
// and for every other process only its name and scheduling figures (never a
// command line or an environment).
func sdHost(pid int) string {
	var b strings.Builder
	sec := func(name, body string) { b.WriteString("== " + name + "\n" + body) }
	sec("at", fmt.Sprintf("%d %s\n", sdMono(), time.Now().UTC().Format(time.RFC3339Nano)))
	for _, p := range []string{"/proc/loadavg", "/proc/stat", "/proc/pressure/cpu", "/proc/pressure/io",
		"/proc/pressure/memory", "/proc/meminfo", "/proc/interrupts", "/proc/softirqs",
		fmt.Sprintf("/proc/%d/status", pid)} {
		sec(p, sdRead(p))
	}
	if cg := sdRead(fmt.Sprintf("/proc/%d/cgroup", pid)); strings.HasPrefix(cg, "0::") {
		base := "/sys/fs/cgroup" + strings.TrimSpace(strings.TrimPrefix(strings.SplitN(cg, "\n", 2)[0], "0::"))
		sec("cgroup cpu.stat", sdRead(filepath.Join(base, "cpu.stat")))
		sec("cgroup cpu.pressure", sdRead(filepath.Join(base, "cpu.pressure")))
	}
	freqs, _ := filepath.Glob("/sys/devices/system/cpu/cpu[0-9]*/cpufreq/scaling_cur_freq")
	var fb strings.Builder
	for _, f := range freqs {
		fb.WriteString(strings.Split(f, "/")[5] + " " + sdRead(f))
	}
	sec("cpufreq", fb.String())
	var pb strings.Builder
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		s := sdRead("/proc/" + e.Name() + "/stat")
		i, j := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		if i < 0 || j < i {
			continue
		}
		f := strings.Fields(s[j+1:])
		if len(f) < 39 {
			continue
		}
		// state utime stime priority nice threads processor rt_priority policy
		fmt.Fprintf(&pb, "pid=%s comm=%q state=%s utime=%s stime=%s prio=%s nice=%s threads=%s cpu=%s rtprio=%s policy=%s\n",
			e.Name(), s[i+1:j], f[0], f[11], f[12], f[15], f[16], f[17], f[36], f[37], f[38])
	}
	sec("processes", pb.String())
	return b.String()
}

// sdRan is a thread's schedstat: time on a CPU and number of timeslices.
// Either moving means the thread ran.
func sdRan(pid, tid int) (string, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/schedstat", pid, tid))
	if err != nil {
		return "", false
	}
	f := strings.Fields(string(b))
	if len(f) < 3 {
		return "", false
	}
	return f[0] + " " + f[2], true
}

func sdWatcherMain() {
	shm, _, err := sdMap(3)
	if err != nil {
		os.Exit(3)
	}
	reqW := os.NewFile(4, "req")
	stopR := os.NewFile(5, "stop")
	var stopping atomic.Bool
	go func() {
		_, _ = io.Copy(io.Discard, stopR) // EOF: finish() or the parent died
		stopping.Store(true)
	}()

	pid := os.Getppid()
	out := os.Getenv("CELERIS_STALLDIAG_OUT")
	thr := sdThreshold()
	type loopState struct {
		ran  string
		last int64
	}
	loops := map[int]*loopState{}
	var (
		baseThreads, baseHost string
		baseAt, baseHostAt    int64
		n                     int
		rearm                 = true
	)
	inject := os.Getenv("CELERIS_STALLDIAG_INJECT")
	injected := false
	last := sdMono()
	shm.ready.Store(1)

	// ages reads every heartbeat: the age of each, the oldest loop's tid.
	ages := func(now int64) (watcher, ticker, loop time.Duration, loopTid int) {
		if v := shm.watcherBeat.Load(); v != 0 {
			watcher = time.Duration(now - v)
		}
		if v := shm.tickerBeat.Load(); v != 0 {
			ticker = time.Duration(now - v)
		}
		for i := range int(shm.nLoops.Load()) {
			tid := int(shm.loops[i].Load())
			ran, ok := sdRan(pid, tid)
			if !ok {
				continue
			}
			st := loops[tid]
			if st == nil || st.ran != ran {
				loops[tid] = &loopState{ran: ran, last: now}
				continue
			}
			if a := time.Duration(now - st.last); a > loop {
				loop, loopTid = a, tid
			}
		}
		return watcher, ticker, loop, loopTid
	}
	up := func(v *atomic.Int64, d time.Duration) {
		if int64(d) > v.Load() {
			v.Store(int64(d))
		}
	}

	for !stopping.Load() {
		time.Sleep(sdPoll)
		now := sdMono()
		self := time.Duration(now-last) - sdPoll
		last = now
		if shm.armed.Load() == 0 {
			continue
		}
		if inject != "" && !injected {
			injected = true
			go sdInjectRemote(inject, pid, int(shm.loops[0].Load()))
		}
		wa, ta, la, lt := ages(now)
		if stopping.Load() || shm.armed.Load() == 0 {
			break
		}
		up(&shm.maxWatcher, wa)
		up(&shm.maxTicker, ta)
		up(&shm.maxLoop, la)
		up(&shm.maxSelf, self)
		worst := max(wa, ta, la, self)
		if worst < 500*time.Millisecond {
			rearm = true
			if now-baseAt > int64(500*time.Millisecond) {
				// Its own threads twice a second; the whole host, which is
				// hundreds of files, only every 5 s.
				baseThreads, baseAt = sdThreads(pid), now
				if now-baseHostAt > int64(5*time.Second) {
					baseHost, baseHostAt = sdHost(pid), now
				}
				last = sdMono() // the snapshot's own time is not a gap
			}
			continue
		}
		if worst < thr || !rearm || n >= sdMaxTriggers {
			continue
		}

		n++
		rearm = false
		shm.triggers.Store(int32(n))
		reason := fmt.Sprintf("trigger=%d arm=%s pid=%d thresholdMs=%d watcherAgeMs=%d tickerAgeMs=%d loopAgeMs=%d loopTid=%d watcherProcSelfGapMs=%d detectedAt=%d utc=%s",
			n, os.Getenv("CELERIS_STALLDIAG_ARMNAME"), pid, thr.Milliseconds(), wa.Milliseconds(), ta.Milliseconds(),
			la.Milliseconds(), lt, self.Milliseconds(), now, time.Now().UTC().Format(time.RFC3339Nano))
		s1, h1 := sdThreads(pid), sdHost(pid)
		time.Sleep(time.Second)
		s2, h2 := sdThreads(pid), sdHost(pid)

		dir := filepath.Join(out, fmt.Sprintf("trigger%d", n))
		write := func(name, body string) {
			_ = os.MkdirAll(dir, 0o755)
			_ = os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)
		}
		tids := make([]string, 0, shm.nLoops.Load())
		for i := range int(shm.nLoops.Load()) {
			tids = append(tids, strconv.Itoa(int(shm.loops[i].Load())))
		}
		meta := reason + "\nloopTids=" + strings.Join(tids, ",") + "\nnproc=" + strconv.Itoa(runtime.NumCPU()) + "\n"
		write("meta.txt", meta)
		write("base-threads.txt", baseThreads)
		write("base-host.txt", baseHost)
		write("s1-threads.txt", s1)
		write("s1-host.txt", h1)
		write("s2-threads.txt", s2)
		write("s2-host.txt", h2)

		// Wait until everything runs again, or the test ends, or the cap.
		recovered := false
		for start := time.Now(); time.Since(start) < sdRecoverCap && !stopping.Load() && shm.armed.Load() == 1; {
			time.Sleep(sdPoll)
			wa, ta, la, _ = ages(sdMono())
			up(&shm.maxWatcher, wa)
			up(&shm.maxTicker, ta)
			up(&shm.maxLoop, la)
			if max(wa, ta, la) < 500*time.Millisecond {
				recovered = true
				break
			}
		}
		write("s3-threads.txt", sdThreads(pid))
		write("s3-host.txt", sdHost(pid))
		write("meta.txt", meta+fmt.Sprintf("recovered=%v afterMs=%d\n", recovered, (sdMono()-now)/1e6))
		_, _ = fmt.Fprintf(reqW, "dump trace-trigger%d.out\n", n)
		baseAt = 0
		baseHostAt = 0
		last = sdMono()
	}
}

// ---- injected stalls (local proof only; CELERIS_STALLDIAG_INJECT unset in
// every real run) ----

func sdInjectDelays() (after, dur time.Duration) {
	after, dur = 3*time.Second, 4*time.Second
	if v, err := strconv.Atoi(os.Getenv("CELERIS_STALLDIAG_INJECT_AFTER_MS")); err == nil {
		after = time.Duration(v) * time.Millisecond
	}
	if v, err := strconv.Atoi(os.Getenv("CELERIS_STALLDIAG_INJECT_MS")); err == nil {
		dur = time.Duration(v) * time.Millisecond
	}
	return after, dur
}

// sdInjectRemote runs in the watcher process:
//
//	process  SIGSTOP the whole test process
//	thread   ptrace-stop ONE event loop thread
//	starve   a SCHED_FIFO hog on that loop thread's CPU (needs CAP_SYS_NICE)
func sdInjectRemote(mode string, pid, tid int) {
	after, dur := sdInjectDelays()
	time.Sleep(after)
	note := func(err error) {
		if err != nil {
			_ = os.WriteFile(os.Getenv("CELERIS_STALLDIAG_OUT")+".inject-error", []byte(mode+": "+err.Error()+"\n"), 0o644)
		}
	}
	switch mode {
	case "process":
		note(syscall.Kill(pid, syscall.SIGSTOP))
		time.Sleep(dur)
		note(syscall.Kill(pid, syscall.SIGCONT))
	case "thread":
		runtime.LockOSThread() // every ptrace call from the tracer thread
		defer runtime.UnlockOSThread()
		if err := unix.PtraceAttach(tid); err != nil {
			note(err)
			return
		}
		var ws unix.WaitStatus
		_, err := unix.Wait4(tid, &ws, unix.WALL, nil)
		note(err)
		time.Sleep(dur)
		note(unix.PtraceDetach(tid))
	case "starve":
		var set unix.CPUSet
		if err := unix.SchedGetaffinity(tid, &set); err != nil {
			note(err)
			return
		}
		var one unix.CPUSet
		for c := range 1024 {
			if set.IsSet(c) {
				one.Set(c)
				break
			}
		}
		// The loop thread is put on that CPU alone (in the pinned arm it
		// already is).
		note(unix.SchedSetaffinity(tid, &one))
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
			if err := unix.SchedSetaffinity(0, &one); err != nil {
				note(err)
				return
			}
			if err := unix.SchedSetAttr(0, &unix.SchedAttr{Size: unix.SizeofSchedAttr, Policy: unix.SCHED_FIFO, Priority: 1}, 0); err != nil {
				note(err)
				return
			}
			for end := sdMono() + int64(dur); sdMono() < end; {
			}
		}()
		<-done
		note(unix.SchedSetaffinity(tid, &set))
	}
}

// sdInjectLocal runs in the test process:
//
//	gostw    a goroutine blocks in a raw read, holding its P and not
//	         preemptible, then a GC asks for a stop-the-world: Go runs
//	         nothing until the read returns, and the kernel is not involved
//	watcher  the rig's watch goroutine alone cannot run (its mutex is held)
func sdInjectLocal(t *testing.T, mode string) (wait func()) {
	after, dur := sdInjectDelays()
	done := make(chan struct{})
	switch mode {
	case "gostw":
		var p [2]int
		if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
			t.Fatalf("stalldiag inject: %v", err)
		}
		w := os.NewFile(uintptr(p[1]), "w")
		sh := exec.Command("sh", "-c", fmt.Sprintf("sleep %.3f; printf x >&3", (after+dur).Seconds()))
		sh.ExtraFiles = []*os.File{w}
		if err := sh.Start(); err != nil {
			t.Fatalf("stalldiag inject: %v", err)
		}
		_ = w.Close()
		go func() {
			defer close(done)
			time.Sleep(after)
			go func() {
				time.Sleep(50 * time.Millisecond)
				runtime.GC()
			}()
			var buf [1]byte
			// SA_RESTART (Go's handlers) restarts the read after each
			// preemption signal, so the goroutine never leaves it.
			_, _, _ = unix.RawSyscall(unix.SYS_READ, uintptr(p[0]), uintptr(unsafe.Pointer(&buf[0])), 1)
			_ = unix.Close(p[0])
			_ = sh.Wait()
		}()
	default:
		close(done)
	}
	return func() { <-done }
}

// sdInjectRig is the "watcher" injection: it holds the rig's mutex, which the
// watch goroutine takes on every pass.
func sdInjectRig(g *wsoRig) {
	if os.Getenv("CELERIS_STALLDIAG_INJECT") != "watcher" {
		return
	}
	after, dur := sdInjectDelays()
	go func() {
		time.Sleep(after)
		g.mu.Lock()
		time.Sleep(dur)
		g.mu.Unlock()
	}()
}
