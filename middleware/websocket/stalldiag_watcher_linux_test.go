//go:build linux

// The watcher process of the recorder (test code only). See
// stalldiag_linux_test.go.
//
// The watcher process writes NOTHING unless it triggers, and ends when the
// test process closes the stop pipe or dies (the kernel closes it then).
package websocket

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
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
	return time.Second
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
		reason := fmt.Sprintf("trigger=%d oracle=%s pid=%d thresholdMs=%d watcherAgeMs=%d tickerAgeMs=%d loopAgeMs=%d loopTid=%d watcherProcSelfGapMs=%d detectedAt=%d utc=%s",
			n, os.Getenv("CELERIS_STALLDIAG_ORACLE"), pid, thr.Milliseconds(), wa.Milliseconds(), ta.Milliseconds(),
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
