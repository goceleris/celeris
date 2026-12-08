//go:build linux

package iouring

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
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// The capacity weighting on the io_uring engine (internal/capweight): after
// every change of the SO_REUSEPORT group (the start, a pause, a resume, a
// pause withdrawn half way, a worker's exit) the model's index i is the
// listener the kernel picks for i (the mapping test, with an out-of-range
// index served by the hash), and new connections are shared by weight. A
// worker's leave runs after its multishot accept is cancelled and its last
// completion handled, and unhashes the socket under the model's mutex whatever
// reference the ring still holds.
//
// These tests need one worker per allowed CPU, more than the CI runner's 8 MiB
// RLIMIT_MEMLOCK funds: they skip there, and the step "capacity weighting,
// every engine (memlock raised, skipping forbidden)" runs them.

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
	needWorkers895(t, cfg.Resources.Workers)
	logs = &syncBuf{}
	cfg.Addr = "127.0.0.1:0"
	cfg.Engine = engine.IOUring
	cfg.Protocol = engine.HTTP1
	cfg.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var (
		cancel context.CancelFunc
		done   chan error
	)
	_, _, err := retryRingENOMEM(func() error {
		var nerr error
		e, nerr = New(cfg, capweighttest.Handler{})
		if nerr != nil {
			skipOrFail656(t, "New: %v", nerr)
		}
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		done = make(chan error, 1)
		go func() { done <- e.Listen(ctx) }()
		for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); {
			if e.Addr() != nil {
				return nil
			}
			select {
			case lerr := <-done:
				cancel()
				return lerr
			case <-time.After(time.Millisecond):
			}
		}
		cancel()
		<-done
		t.Fatal("the engine never published an address")
		return nil
	})
	if err != nil {
		if ioUringUnavailable639(err) {
			skipUnlessIOUringUnusable(t, err)
		}
		t.Fatalf("engine start: %v", err)
	}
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
	if got := e.Metrics().Workers; got != cfg.Resources.Workers {
		skipOrFail656(t, "%d workers started of %d (RLIMIT_MEMLOCK)", got, cfg.Resources.Workers)
	}
	return e, e.cfg.Addr, e.Addr().String(), logs, stop
}

// TestCapWeightIOUringFollowsEveryChange: one worker per allowed CPU, the
// CPUs alternately Big and Little. The model is checked after the start, a
// full pause and the resume, three pauses begun and withdrawn at once (a
// worker may not see such a pause at all: the log says how many changes there
// were), a worker's exit and a resume after it. After each, the shares are
// measured with the program the engine attached, then the mapping.
func TestCapWeightIOUringFollowsEveryChange(t *testing.T) {
	allowed := capweighttest.Capacities(t)
	n := len(allowed)
	e, key, dial, logs, stop := startCapWeight(t, resource.Config{
		DisableDeferAccept: true, // a pause closes each listener at once
		Resources:          resource.Resources{Workers: n},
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
		time.Sleep(time.Duration(10*i) * time.Millisecond)
		if err := e.ResumeAccept(); err != nil {
			t.Fatalf("ResumeAccept: %v", err)
		}
		capweighttest.WaitMembers(t, key, n)
		// Whether a listener closed and joined again before the resume is up
		// to the loops; the generation says how many changes there were.
		_, gen1, _ := capweight.Snapshot(key)
		t.Logf("pause withdrawn after %d ms: %d change(s) of the group", 10*i, gen1-gen0)
		capweighttest.Check(t, "pause withdrawn half way", key, dial, capWeightShares)
	}

	gone := capweighttest.Exit(t, key, dial, 0)
	m := capweighttest.WaitMembers(t, key, n-1)
	for _, x := range m {
		if x.TID == gone {
			t.Fatalf("the worker that exited (thread %d) is still in the model %v", gone, m)
		}
	}
	capweighttest.Check(t, "a worker's exit", key, dial, capWeightShares)

	if err := e.PauseAccept(); err != nil {
		t.Fatalf("PauseAccept: %v", err)
	}
	capweighttest.WaitMembers(t, key, 0)
	if err := e.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	capweighttest.WaitMembers(t, key, n-1)
	capweighttest.Check(t, "resume after a worker's exit", key, dial, capWeightShares)

	stop()
	if _, _, ok := capweight.Snapshot(key); ok {
		t.Error("the address is still registered after Listen returned")
	}
}

// TestCapWeightIOUringOff: no program on a host whose CPUs are alike, with
// DisableCapacityWeighting, and with ReusePort.
func TestCapWeightIOUringOff(t *testing.T) {
	// At the top level: a skip of a subtest is not matched by the CI step's
	// allow-list, which names top-level tests.
	needWorkers895(t, 2)
	cases := []struct {
		name  string
		cfg   resource.Config
		alike bool
	}{
		{name: "alike CPUs", alike: true},
		{name: "DisableCapacityWeighting", cfg: resource.Config{DisableCapacityWeighting: true}},
		{name: "ReusePort", cfg: resource.Config{ReusePort: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.alike {
				capweighttest.AlikeCapacities(t)
			} else {
				capweighttest.Capacities(t)
			}
			c.cfg.Resources.Workers = 2
			e, key, dial, logs, _ := startCapWeight(t, c.cfg)
			if _, _, ok := capweight.Snapshot(key); ok {
				t.Fatalf("%s: the address is registered", c.name)
			}
			if _, err := capweighttest.Get(dial, "/"); err != nil {
				t.Fatalf("request: %v", err)
			}
			e.mu.Lock()
			fd := e.workers[0].listenFD
			e.mu.Unlock()
			if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_DETACH_REUSEPORT_BPF, 0); !errors.Is(err, unix.ENOENT) {
				t.Errorf("%s: detach answered %v, want ENOENT (no program)", c.name, err)
			}
			if l := logs.String(); bytes.Contains([]byte(l), []byte("CPU capacity")) || bytes.Contains([]byte(l), []byte("capacity weighting")) {
				t.Errorf("%s: a line about the weighting was logged: %s", c.name, l)
			}
		})
	}
}
