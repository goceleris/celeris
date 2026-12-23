//go:build linux

package epoll

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/capweight/capweighttest"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// The capacity weighting on the epoll engine (internal/capweight): after
// every change of the SO_REUSEPORT group (the start, a pause, a resume, a
// pause withdrawn half way, a loop's exit) the model's index i is the
// listener the kernel picks for i (the mapping test, with an out-of-range
// index served by the hash), and new connections are shared by weight.

const capWeightShares = 1200

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func startCapWeight(t *testing.T, cfg resource.Config) (e *Engine, key, dial string, logs *syncBuf, stop func()) {
	t.Helper()
	logs = &syncBuf{}
	cfg.Addr = "127.0.0.1:0"
	cfg.Engine = celerisengine.Epoll
	cfg.Protocol = celerisengine.HTTP1
	cfg.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e, err := New(cfg, capweighttest.Handler{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Listen(ctx) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Listen: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("Listen did not return within 15 s of cancel")
		}
	}
	t.Cleanup(stop)
	for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl) && e.Addr() == nil; time.Sleep(time.Millisecond) {
	}
	if e.Addr() == nil {
		t.Fatal("the engine never published an address")
	}
	return e, e.cfg.Addr, e.Addr().String(), logs, stop
}

// TestCapWeightEpollFollowsEveryChange: Workers not set, so one loop per
// CPU that is not little (the CPUs are Big, Mid and Little in turn, and the
// Little ones hold no loop). The model is checked after the start, a full
// pause and the resume (every listener re-created into a new group), three
// pauses begun and withdrawn at once (whatever closed in them is re-created
// into the group the others kept; the log says how many changes there were,
// possibly none), a loop's exit (the last member takes its index) and a
// resume after it. After each, the shares are measured with the program the
// engine attached, then the mapping.
func TestCapWeightEpollFollowsEveryChange(t *testing.T) {
	_, loopCPUs := capweighttest.Capacities(t)
	n := capweighttest.Loops(loopCPUs)
	e, key, dial, logs, stop := startCapWeight(t, resource.Config{
		DisableDeferAccept: true, // a pause closes each listener at once
	})
	capweighttest.WaitMembers(t, key, n)
	capweighttest.Check(t, "start", key, dial, capWeightShares)
	if !bytes.Contains([]byte(logs.String()), []byte("new connections shared by CPU capacity")) {
		t.Errorf("no Info line with the shares: %s", logs.String())
	}

	if err := e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	capweighttest.WaitMembers(t, key, 0)
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	capweighttest.WaitMembers(t, key, n)
	capweighttest.Check(t, "resume after a full pause", key, dial, capWeightShares)

	for i := range 3 {
		_, gen0, _ := capweight.Snapshot(key)
		e.BeginPauseAccept()
		time.Sleep(time.Duration(i) * time.Millisecond)
		if err := e.ResumeAccept(); err != nil {
			t.Fatalf("ResumeAccept: %v", err)
		}
		capweighttest.WaitMembers(t, key, n)
		// Whether a listener closed and joined again before the resume is up
		// to the loops; the generation says how many changes there were.
		_, gen1, _ := capweight.Snapshot(key)
		t.Logf("pause withdrawn after %d ms: %d change(s) of the group", i, gen1-gen0)
		capweighttest.Check(t, "pause withdrawn half way", key, dial, capWeightShares)
	}

	gone := capweighttest.Exit(t, key, dial, 0)
	m := capweighttest.WaitMembers(t, key, n-1)
	for _, x := range m {
		if x.TID == gone {
			t.Fatalf("the loop that exited (thread %d) is still in the model %v", gone, m)
		}
	}
	capweighttest.Check(t, "a loop's exit", key, dial, capWeightShares)

	if err := e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	capweighttest.WaitMembers(t, key, 0)
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	capweighttest.WaitMembers(t, key, n-1)
	capweighttest.Check(t, "resume after a loop's exit", key, dial, capWeightShares)

	stop()
	if _, _, ok := capweight.Snapshot(key); ok {
		t.Error("the address is still registered after Listen returned")
	}
}

// TestCapWeightEpollOff: no program is attached on a host whose CPUs are
// alike, with DisableCapacityWeighting, with ReusePort (the group may hold
// other processes' listeners) and with a Workers the user set: the kernel's
// detach answers ENOENT on a loop's listener. With DisableCapacityWeighting and
// ReusePort the address is not registered at all; on the host whose CPUs are
// alike and with a Workers set it is modelled for its pauses only (fix A of
// item 98), and a server that never pauses has NO PROGRAM ATTACHED: the model,
// the package's counter and the kernel all say so.
func TestCapWeightEpollOff(t *testing.T) {
	cases := []struct {
		name       string
		cfg        resource.Config
		alike      bool
		pauseModel bool // modelled for its pauses, no program
	}{
		{name: "alike CPUs", alike: true, pauseModel: true},
		{name: "DisableCapacityWeighting", cfg: resource.Config{DisableCapacityWeighting: true}},
		{name: "ReusePort", cfg: resource.Config{ReusePort: true}},
		{name: "Workers set", cfg: resource.Config{Resources: resource.Resources{Workers: 2}}, pauseModel: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.alike {
				capweighttest.AlikeCapacities(t)
			} else {
				capweighttest.Capacities(t)
			}
			e, key, dial, logs, _ := startCapWeight(t, c.cfg)
			gi, registered := capweight.Info(key)
			if registered != c.pauseModel {
				t.Fatalf("%s: the address is registered %v, want %v", c.name, registered, c.pauseModel)
			}
			if registered && (!gi.PauseOnly || gi.Program != capweight.ProgramNone || capweight.Totals().Programs != 0) {
				t.Errorf("%s: group %+v, totals %+v: a server that never pauses has a program attached", c.name, gi, capweight.Totals())
			}
			if _, err := capweighttest.Get(dial, "/"); err != nil {
				t.Fatalf("request: %v", err)
			}
			fd := e.loopSnapshot()[0].listenFD
			if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0); !errors.Is(err, unix.ENOENT) {
				t.Errorf("%s: detach answered %v, want ENOENT (no program)", c.name, err)
			}
			if l := logs.String(); bytes.Contains([]byte(l), []byte("CPU capacity")) || bytes.Contains([]byte(l), []byte("capacity weighting")) {
				t.Errorf("%s: a line about the weighting was logged: %s", c.name, logs.String())
			}
		})
	}
}
