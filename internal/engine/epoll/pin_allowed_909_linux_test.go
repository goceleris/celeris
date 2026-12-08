//go:build linux

package epoll

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/platform"
	"github.com/goceleris/celeris/internal/platform/pintest"
	"github.com/goceleris/celeris/internal/resource"
)

// lockedBuf is a bytes.Buffer the engine's goroutines can log into.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// logSink is where start909's engine logs and its caller reads back.
type logSink interface {
	Write(p []byte) (int, error)
	String() string
}

// start909 starts an epoll engine with the given worker count, logging into
// log, and returns it with its stop function.
func start909(t *testing.T, workers int, log logSink) (*Engine, func()) {
	t.Helper()
	eng, stop, err := launch909(workers, log)
	if err != nil {
		t.Fatal(err)
	}
	return eng, func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	}
}

// launch909 is start909 without a *testing.T, so that a goroutine other than
// the test's may start an engine and report why it could not.
func launch909(workers int, log logSink) (*Engine, func() error, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, fmt.Errorf("pick port: %w", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	eng, err := New(resource.Config{
		Addr:      addr,
		Protocol:  celerisengine.HTTP1,
		Resources: resource.Resources{Workers: workers},
		Logger:    slog.New(slog.NewTextHandler(log, nil)),
	}, respondingHandler{})
	if err != nil {
		return nil, nil, fmt.Errorf("New: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Listen(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); eng.Addr() == nil; {
		select {
		case err := <-done:
			cancel()
			return nil, nil, fmt.Errorf("Listen returned before it bound: %w", err)
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			return nil, nil, errors.New("the epoll engine did not bind within 10s")
		}
		time.Sleep(time.Millisecond)
	}
	// Listen publishes the address and only then logs its listening line
	// (celeris#890): a caller that reads the log on return must find it.
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(log.String(), "epoll engine listening"); {
		if time.Now().After(deadline) {
			cancel()
			return nil, nil, errors.New("the epoll engine did not log its listening line within 10s")
		}
		time.Sleep(time.Millisecond)
	}
	return eng, func() error {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("Listen: %w", err)
			}
			return nil
		case <-time.After(15 * time.Second):
			return errors.New("the epoll engine did not stop within 15s")
		}
	}, nil
}

// celeris#909: with the process restricted to a mask that leaves out its lowest
// CPU (as taskset -c 1-N does), every loop pins inside the mask. The old code
// pinned loop 0 to CPU 0.
func TestLoopsPinInsideTheAllowedSet909(t *testing.T) {
	if !pintest.InOwnProcess(t) {
		pintest.RunInOwnProcessOn(t, 2*time.Minute, pintest.MaskWithoutTheLowestCPU(t))
		return
	}
	// Four loops whatever the mask: in the child, NumCPU is the narrowed mask,
	// and on a 4-CPU host (mask 1-3) min(NumCPU, 4) loops would put one on
	// every member, where the order of the CPUs (fastest first under a
	// capacity fixture) shows in which CPU takes the fourth.
	pintest.LoopsStayInsideTheMask(t, "epoll", func(t *testing.T) (int, func()) {
		return startEpollWorkers905(t, 4)
	})
}

// A plan entry of -1 (the planner plans none; a test plan can) is honoured:
// those loops keep the process's mask, report CPU -1, and the engine does not
// call them a pin failure.
func TestUnpinnedLoopsStayUnpinned909(t *testing.T) {
	if !pintest.InOwnProcess(t) {
		pintest.RunInOwnProcess(t, 2*time.Minute)
		return
	}
	cpus, err := pintest.AllowedCPUs()
	if err != nil || len(cpus) < 3 {
		t.Skipf("needs 3 allowed CPUs, have %v (%v)", cpus, err)
	}
	base, _ := pintest.StartupMask()
	a, b := cpus[len(cpus)-1], cpus[len(cpus)-2]
	old := planWorkerCPUs
	planWorkerCPUs = func(n int, _ bool) platform.CPUPlan {
		return platform.CPUPlan{CPUs: []int{a, -1, b, -1}[:n], Allowed: cpus}
	}
	defer func() { planWorkerCPUs = old }()

	var log lockedBuf
	eng, stop := start909(t, 4, &log)
	defer stop()
	for i, want := range []int{a, -1, b, -1} {
		if got := eng.loops[i].CPUID(); got != want {
			t.Errorf("loop %d: CPUID() = %d, want %d", i, got, want)
		}
	}
	running, err := pintest.Census()
	if err != nil {
		t.Fatal(err)
	}
	var single []string
	for _, th := range pintest.Off(running, base) {
		if th.Single() {
			single = append(single, th.CPUs)
		}
	}
	if len(single) != 2 {
		t.Errorf("%d thread(s) pinned to one CPU while 2 loops are planned pinned (the others must keep mask %s): %v",
			len(single), base, pintest.Off(running, base))
	}
	if strings.Contains(log.String(), "could not pin") {
		t.Errorf("an unpinned-by-plan loop was reported as a pin failure:\n%s", log.String())
	}
}

// A pin the kernel refuses is logged once for the engine, the loop reports
// that it is not pinned, and the engine still serves.
func TestFailedPinIsLoggedOnceAndNotPretended909(t *testing.T) {
	if !pintest.InOwnProcess(t) {
		pintest.RunInOwnProcess(t, 2*time.Minute)
		return
	}
	base, _ := pintest.StartupMask()
	old := pinThreadToCPU
	pinThreadToCPU = func(int) error { return unix.EINVAL }
	defer func() { pinThreadToCPU = old }()

	var log lockedBuf
	eng, stop := start909(t, 3, &log)
	defer stop()
	for i, l := range eng.loops {
		if got := l.CPUID(); got != -1 {
			t.Errorf("loop %d: CPUID() = %d after a failed pin, want -1", i, got)
		}
	}
	out := log.String()
	if n := strings.Count(out, "could not pin their thread"); n != 1 {
		t.Errorf("%d warning(s) about the failed pins, want exactly 1:\n%s", n, out)
	}
	if !strings.Contains(out, "failed=3") || !strings.Contains(out, "invalid argument") || !strings.Contains(out, "allowed=") {
		t.Errorf("the warning should name the 3 failures, the error and the allowed set:\n%s", out)
	}
	running, err := pintest.Census()
	if err != nil {
		t.Fatal(err)
	}
	if off := pintest.Off(running, base); len(off) != 0 {
		t.Errorf("%d thread(s) off the mask %s although every pin failed: %v", len(off), base, off)
	}
	conn, err := net.DialTimeout("tcp", (*eng.addr.Load()).String(), 5*time.Second)
	if err != nil {
		t.Fatalf("the engine does not accept after failed pins: %v", err)
	}
	_ = conn.Close()
}

// gatedLog holds the write of the engine's listening line until gate is
// closed.
type gatedLog struct {
	lockedBuf
	gate chan struct{}
}

func (g *gatedLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("epoll engine listening")) {
		<-g.gate
	}
	return g.lockedBuf.Write(p)
}

// celeris#890 (TestNICIRQReportAddsNoLoop1036 failed in CI with a log that had
// the pinning lines and no "epoll engine listening" line): Listen publishes
// the address and only then logs that line, and start909 returned as soon as
// the address was there, so a test that read the log on return could read it
// before the line was written. start909 returns once the line is in the log.
func TestStart909ReturnsOnlyOnceTheListeningLineIsLogged(t *testing.T) {
	g := &gatedLog{gate: make(chan struct{})}
	type started struct {
		eng  *Engine
		stop func() error
		err  error
	}
	ret := make(chan started, 1)
	go func() {
		eng, stop, err := launch909(2, g)
		ret <- started{eng, stop, err}
	}()
	select {
	case r := <-ret:
		logged := g.String()
		close(g.gate)
		if r.err != nil {
			t.Fatalf("launch909: %v", r.err)
		}
		_ = r.stop()
		t.Fatalf("launch909 returned (address %v) before the listening line was in the log: %q", r.eng.Addr(), logged)
	case <-time.After(300 * time.Millisecond):
	}
	close(g.gate)
	select {
	case r := <-ret:
		if r.err != nil {
			t.Fatalf("launch909: %v", r.err)
		}
		defer func() {
			if err := r.stop(); err != nil {
				t.Error(err)
			}
		}()
		if !strings.Contains(g.String(), "epoll engine listening") {
			t.Fatalf("launch909 returned without the listening line in the log: %q", g.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("launch909 did not return once the listening line was logged")
	}
}
