//go:build linux

package adaptive

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"regexp"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// celeris#886, box "a Listen started AFTER Shutdown has begun is not guarded".
//
// The contract these tests pin: once Shutdown has returned, no Listen of the
// adaptive engine is left running, whatever the order of the two was. A Listen
// that comes after a Shutdown, or that raced one and published its cancel after
// Shutdown had read it, must not bring a sub-engine up and leave it serving
// until the caller's context ends: Shutdown is the call that stops the engine,
// and nothing would stop that Listen but a context the caller may never cancel.
//
// What a Listen that lost the race returns: nil, as an ordinary stop (the
// std engine's Listen after its own Shutdown also returns nil, and so does
// adaptive's Listen when Shutdown cancels it while it waits for the bind).

// engineFrames886 are the stack frames that mark a goroutine as the engine's.
var engineFrames886 = []string{
	"internal/engine/epoll.",
	"internal/engine/iouring.",
	"internal/adaptive.(*Engine).",
}

var goroutineHeader886 = regexp.MustCompile(`^goroutine (\d+) \[`)

// engineGoroutines886 returns the goroutines that have an engine frame in
// their stack, by id, with their stack.
func engineGoroutines886() map[int]string {
	var buf bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&buf, 2)
	out := map[int]string{}
	for _, block := range strings.Split(buf.String(), "\n\n") {
		m := goroutineHeader886.FindStringSubmatch(block)
		if m == nil {
			continue
		}
		for _, f := range engineFrames886 {
			if strings.Contains(block, f) {
				id, _ := strconv.Atoi(m[1])
				out[id] = block
				break
			}
		}
	}
	return out
}

// newEngineGoroutines886 waits (polling, up to 5 s: only a leak runs it out)
// for every engine goroutine that was not in base to end, and returns the
// stacks of those that did not.
func newEngineGoroutines886(base map[int]string) []string {
	var left []string
	for deadline := time.Now().Add(5 * time.Second); ; {
		left = left[:0]
		for id, stack := range engineGoroutines886() {
			if _, ok := base[id]; !ok {
				left = append(left, stack)
			}
		}
		if len(left) == 0 || time.Now().After(deadline) {
			return left
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// served886 reports whether a connection to addr is accepted and answered.
func served886(addr string) (bool, error) {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false, err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		return false, err
	}
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	if n > 0 && bytes.HasPrefix(buf[:n], []byte("HTTP/1.1 200")) {
		return true, nil
	}
	return false, err
}

// refused886 waits, polling up to 2 s, for a dial of addr to be refused, and
// returns the last dial error if one was not.
func refused886(addr string) error {
	var last error
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return nil
		}
		_ = c.Close()
		last = fmt.Errorf("a dial to %s was accepted", addr)
	}
	return last
}

// spin886 yields n times: a deterministic offset between the two sides of a
// race, with no sleep.
func spin886(n int) {
	for range n {
		runtime.Gosched()
	}
}

// endsOnItsOwn886 waits for a Listen result that comes with no cancel of its
// context. It returns the result, or ok=false after bound, with the engine
// still serving: the caller then reports what was served, and must cancel the
// context itself and read ch.
func endsOnItsOwn886(ch <-chan error, bound time.Duration) (ok bool, err error) {
	select {
	case err = <-ch:
		return true, err
	case <-time.After(bound):
		return false, nil
	}
}

// checkNothingLeft886 is what must hold once Shutdown and Listen have both
// returned: the address no longer accepts, the engine's goroutines are gone,
// and the port hold is given back.
func checkNothingLeft886(t *testing.T, e *Engine, addr string, base map[int]string) {
	t.Helper()
	if err := refused886(addr); err != nil {
		t.Errorf("after Shutdown and Listen returned, %s still listens: %v", addr, err)
	}
	if left := newEngineGoroutines886(base); len(left) > 0 {
		t.Errorf("after Shutdown and Listen returned, %d engine goroutine(s) are still running; first:\n%s", len(left), left[0])
	}
	if e.portHold.Load() != nil {
		t.Errorf("the port hold is still held after Shutdown and Listen returned")
	}
}

// TestAdaptiveListenAfterShutdown886: a Listen called after Shutdown has
// returned, with a context that stays live, must return by itself (nil) and
// leave nothing: no listener, no goroutine, no served request. On the start
// engines epoll and io_uring, whose own Listen after their own Shutdown binds
// and serves until its context ends.
func TestAdaptiveListenAfterShutdown886(t *testing.T) {
	for _, se := range startEngines {
		t.Run(se.env, func(t *testing.T) {
			base := engineGoroutines886()
			e, addr, _ := newGapEngine(t, se.env, se.want)

			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			if err := e.Shutdown(shutCtx); err != nil {
				t.Fatalf("Shutdown before any Listen: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch := make(chan error, 1)
			go func() { ch <- e.Listen(ctx) }()

			// The engine's own signals: Listen returns, or it publishes an
			// address (it is serving). 25 s only bounds a hang.
			var lerr error
			returned := false
		wait:
			for deadline := time.After(25 * time.Second); ; {
				select {
				case lerr = <-ch:
					returned = true
					break wait
				case <-deadline:
					break wait
				case <-time.After(2 * time.Millisecond):
					if e.Addr() != nil {
						break wait
					}
				}
			}
			if !returned {
				ok, serr := served886(addr)
				t.Errorf("Listen after Shutdown did not return: it brought the engine up (addr published=%v) and it serves until its context ends; request served=%v (%v)",
					e.Addr() != nil, ok, serr)
				cancel()
				lerr = <-ch
				if lerr != nil {
					t.Logf("Listen returned %v once its context was cancelled", lerr)
				}
				checkNothingLeft886(t, e, addr, base)
				return
			}
			if lerr != nil {
				t.Errorf("Listen after Shutdown returned %v, want nil (an ordinary stop, as std's does)", lerr)
			}
			checkNothingLeft886(t, e, addr, base)
			// A second Shutdown stays a no-op.
			if err := e.Shutdown(shutCtx); err != nil {
				t.Errorf("second Shutdown: %v", err)
			}
		})
	}
}

// TestAdaptiveListenRacesShutdown886: Listen and Shutdown started together, in
// every offset of a spread, on both start engines. Whatever order they took,
// Shutdown returning must leave a Listen that ends by itself (no cancel of its
// context), nil, with no listener, no goroutine and no hold left.
func TestAdaptiveListenRacesShutdown886(t *testing.T) {
	rounds := 24
	if testing.Short() {
		rounds = 6
	}
	for _, se := range startEngines {
		t.Run(se.env, func(t *testing.T) {
			base := engineGoroutines886()
			for i := 0; i < rounds; i++ {
				e, addr, _ := newGapEngine(t, se.env, se.want)
				ctx, cancel := context.WithCancel(context.Background())
				gate := make(chan struct{})
				listenErr := make(chan error, 1)
				shutErr := make(chan error, 1)
				// Offsets: how far each side runs before it starts, so the
				// spread covers Shutdown first, Listen first and the overlap.
				lSpin, sSpin := i%6*40, (i/6%4)*60
				if i%2 == 1 {
					lSpin, sSpin = sSpin, lSpin
				}
				go func() {
					<-gate
					spin886(lSpin)
					listenErr <- e.Listen(ctx)
				}()
				go func() {
					<-gate
					spin886(sSpin)
					sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer scancel()
					shutErr <- e.Shutdown(sctx)
				}()
				close(gate)

				if err := <-shutErr; err != nil {
					t.Errorf("round %d: Shutdown: %v", i, err)
				}
				ok, lerr := endsOnItsOwn886(listenErr, 5*time.Second)
				if !ok {
					served, serr := served886(addr)
					t.Errorf("round %d (listen offset %d, shutdown offset %d): Shutdown returned and Listen is still running with its context live; request served=%v (%v)",
						i, lSpin, sSpin, served, serr)
					cancel()
					<-listenErr
					checkNothingLeft886(t, e, addr, base)
					cancel()
					if t.Failed() {
						return
					}
					continue
				}
				cancel()
				if lerr != nil {
					t.Errorf("round %d: Listen returned %v, want nil", i, lerr)
				}
				checkNothingLeft886(t, e, addr, base)
				if t.Failed() {
					return
				}
			}
		})
	}
}

// liveSub886 is a sub-engine that counts how many of its Listen calls are
// running and how many were ever started.
type liveSub886 struct {
	engine.Engine
	running atomic.Int32
	started atomic.Int32
}

func (s *liveSub886) Listen(ctx context.Context) error {
	s.started.Add(1)
	s.running.Add(1)
	defer s.running.Add(-1)
	<-ctx.Done()
	return nil
}

// TestAdaptiveListenAfterShutdownStartsNothing886: with sub-engines that only
// count, a Listen after a returned Shutdown starts neither of them, returns nil
// by itself, and a Listen that raced Shutdown leaves none of them running. It
// is the cheap form of the two tests above and runs many rounds.
func TestAdaptiveListenAfterShutdownStartsNothing886(t *testing.T) {
	newRig := func() (*Engine, *liveSub886, *liveSub886) {
		p := &liveSub886{Engine: newMockEngine(engine.Epoll)}
		s := &liveSub886{Engine: newMockEngine(engine.IOUring)}
		return newFromEngines(p, s, newSyntheticSampler(), resource.Config{}), p, s
	}

	t.Run("after", func(t *testing.T) {
		e, p, s := newRig()
		if err := e.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ch := make(chan error, 1)
		go func() { ch <- e.Listen(ctx) }()
		ok, lerr := endsOnItsOwn886(ch, 5*time.Second)
		if !ok {
			t.Errorf("Listen after Shutdown did not return: the active sub-engine runs on its own (started %d)", p.started.Load())
			cancel()
			<-ch
		} else if lerr != nil {
			t.Errorf("Listen after Shutdown returned %v, want nil", lerr)
		}
		if n := p.started.Load() + s.started.Load(); n != 0 {
			t.Errorf("Listen after Shutdown started %d sub-engine Listen(s): the engine was brought up after its shutdown", n)
		}
		if n := p.running.Load() + s.running.Load(); n != 0 {
			t.Errorf("%d sub-engine Listen(s) still running after Shutdown and Listen returned", n)
		}
	})

	t.Run("race", func(t *testing.T) {
		rounds := 400
		if testing.Short() {
			rounds = 50
		}
		for i := 0; i < rounds; i++ {
			e, p, s := newRig()
			ctx, cancel := context.WithCancel(context.Background())
			var wg sync.WaitGroup
			gate := make(chan struct{})
			listenErr := make(chan error, 1)
			lSpin, sSpin := i%7*30, (i/7%5)*45
			if i%2 == 1 {
				lSpin, sSpin = sSpin, lSpin
			}
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-gate
				spin886(lSpin)
				listenErr <- e.Listen(ctx)
			}()
			go func() {
				defer wg.Done()
				<-gate
				spin886(sSpin)
				_ = e.Shutdown(context.Background())
			}()
			close(gate)
			// Both calls are made; Shutdown has returned when its goroutine ends,
			// and Listen must end by itself.
			ok, lerr := endsOnItsOwn886(listenErr, 5*time.Second)
			if !ok {
				t.Errorf("round %d (listen offset %d, shutdown offset %d): Shutdown returned and Listen runs on with its context live (sub-engine Listens started %d, running %d)",
					i, lSpin, sSpin, p.started.Load()+s.started.Load(), p.running.Load()+s.running.Load())
				cancel()
				<-listenErr
				wg.Wait()
				return
			}
			wg.Wait()
			cancel()
			if lerr != nil {
				t.Fatalf("round %d: Listen returned %v, want nil", i, lerr)
			}
			if n := p.running.Load() + s.running.Load(); n != 0 {
				t.Fatalf("round %d: %d sub-engine Listen(s) still running after both returned", i, n)
			}
		}
	})
}

// parked886 reports whether a goroutine with all of the given frames in its
// stack exists: the engine's own state, read from the stacks, with no sleep to
// stand in for it.
func parked886(frames ...string) bool {
	var buf bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&buf, 2)
	for _, block := range strings.Split(buf.String(), "\n\n") {
		all := true
		for _, f := range frames {
			if !strings.Contains(block, f) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// waitParked886 waits (up to 10 s: only a rig that does not reach its window
// runs it out) until parked886(frames...) holds, and fails the test otherwise.
func waitParked886(t *testing.T, what string, release func(), frames ...string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !parked886(frames...); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			if release != nil {
				release()
			}
			t.Fatalf("not exercised: %s never reached its window", what)
		}
	}
}

// TestAdaptiveListenQueuedBehindShutdown886 is the one interleaving of the race
// that a check at the top of Listen alone does not close, made deterministic:
// Shutdown has read Listen's cancel (none yet) and queued for e.mu; Listen then
// publishes its cancel and queues behind it; Shutdown runs first, finds nothing
// to cancel in what it read, and returns; Listen gets e.mu after it. Listen must
// still end by itself, as it does in every other order.
func TestAdaptiveListenQueuedBehindShutdown886(t *testing.T) {
	p := &liveSub886{Engine: newMockEngine(engine.Epoll)}
	s := &liveSub886{Engine: newMockEngine(engine.IOUring)}
	e := newFromEngines(p, s, newSyntheticSampler(), resource.Config{})

	e.mu.Lock() // a switch's hold of e.mu, in the test's hands
	shutDone := make(chan error, 1)
	go func() { shutDone <- e.Shutdown(context.Background()) }()
	unlock := func() { e.mu.Unlock() }
	waitParked886(t, "Shutdown parked on e.mu", unlock, "(*Engine).lockForShutdown", "sync.(*Mutex).")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan error, 1)
	go func() { ch <- e.Listen(ctx) }()
	waitParked886(t, "Listen parked on e.mu", unlock, "(*Engine).Listen", "sync.(*Mutex).")

	e.mu.Unlock()
	if err := <-shutDone; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	ok, lerr := endsOnItsOwn886(ch, 5*time.Second)
	if !ok {
		t.Errorf("Shutdown returned and the Listen that queued behind it runs on with its context live (sub-engine Listens started %d, running %d)",
			p.started.Load()+s.started.Load(), p.running.Load()+s.running.Load())
		cancel()
		<-ch
		return
	}
	if lerr != nil {
		t.Errorf("Listen returned %v, want nil", lerr)
	}
	if n := p.running.Load() + s.running.Load(); n != 0 {
		t.Errorf("%d sub-engine Listen(s) still running after both returned", n)
	}
}

// TestAdaptiveListenStartsBetweenShutdownsReadAndLock886 is the reverse order,
// made deterministic through lateIdle: Shutdown has read Listen's cancel (none
// yet) and is held in lockForShutdown; Listen then publishes its cancel, takes
// e.mu while the flag is still down, and starts its sub-engine; Shutdown goes on,
// sets the flag and returns with the nil cancel it read. A check inside Listen
// cannot see this one: Shutdown must find the cancel Listen published after
// Shutdown's first read.
func TestAdaptiveListenStartsBetweenShutdownsReadAndLock886(t *testing.T) {
	p := &liveSub886{Engine: newMockEngine(engine.Epoll)}
	s := &liveSub886{Engine: newMockEngine(engine.IOUring)}
	e := newFromEngines(p, s, newSyntheticSampler(), resource.Config{})

	idle := make(chan struct{})
	e.listenMu.Lock()
	e.lateIdle = idle // lockForShutdown waits for it before it takes e.mu
	e.listenMu.Unlock()
	release := func() {
		e.listenMu.Lock()
		e.lateIdle = nil
		e.listenMu.Unlock()
		close(idle)
	}
	shutDone := make(chan error, 1)
	go func() { shutDone <- e.Shutdown(context.Background()) }()
	waitParked886(t, "Shutdown parked before e.mu", release, "(*Engine).lockForShutdown", "[select")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan error, 1)
	go func() { ch <- e.Listen(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); p.started.Load() == 0; time.Sleep(time.Millisecond) {
		select {
		case lerr := <-ch:
			// Listen refused to start (its own check of the flag cannot be what
			// returned: Shutdown has not set it). Not the window under test.
			release()
			<-shutDone
			t.Fatalf("not exercised: Listen returned %v before it started its sub-engine", lerr)
		default:
		}
		if time.Now().After(deadline) {
			release()
			t.Fatal("not exercised: Listen never started its sub-engine")
		}
	}

	release()
	if err := <-shutDone; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	ok, lerr := endsOnItsOwn886(ch, 5*time.Second)
	if !ok {
		t.Errorf("Shutdown returned and the Listen that started between its read and its lock runs on with its context live (running %d)",
			p.running.Load()+s.running.Load())
		cancel()
		<-ch
		return
	}
	if lerr != nil {
		t.Errorf("Listen returned %v, want nil", lerr)
	}
	if n := p.running.Load() + s.running.Load(); n != 0 {
		t.Errorf("%d sub-engine Listen(s) still running after both returned", n)
	}
}

// TestAdaptiveLateShutdownStopsAListenThatCameAfterTheGiveUp886 is the give-up
// path: a Shutdown whose ctx ended in lockForShutdown read no cancel (Listen had
// not published one) and left a goroutine queued for e.mu; a Listen then
// publishes its cancel, takes e.mu first (a Go mutex lets a goroutine that
// arrives take it ahead of the queued one) and starts its sub-engine; the late
// goroutine finishes the shutdown. finishShutdownLate must stop that Listen: the
// give-up had nothing to cancel.
func TestAdaptiveLateShutdownStopsAListenThatCameAfterTheGiveUp886(t *testing.T) {
	p := &liveSub886{Engine: newMockEngine(engine.Epoll)}
	s := &liveSub886{Engine: newMockEngine(engine.IOUring)}
	e := newFromEngines(p, s, newSyntheticSampler(), resource.Config{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan error, 1)
	go func() { ch <- e.Listen(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); p.started.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not exercised: Listen never started its sub-engine")
		}
	}

	// The state a give-up leaves: one late shutdown counted, its idle channel up.
	e.listenMu.Lock()
	e.lateShutdowns = 1
	e.lateIdle = make(chan struct{})
	e.listenMu.Unlock()
	// The late goroutine, now holding e.mu, finishes the shutdown.
	e.mu.Lock()
	e.finishShutdownLate(context.Background())

	ok, lerr := endsOnItsOwn886(ch, 5*time.Second)
	if !ok {
		t.Errorf("the late shutdown finished and the Listen that started after the give-up runs on with its context live (running %d)",
			p.running.Load()+s.running.Load())
		cancel()
		<-ch
		return
	}
	if lerr != nil {
		t.Errorf("Listen returned %v, want nil", lerr)
	}
	if n := p.running.Load() + s.running.Load(); n != 0 {
		t.Errorf("%d sub-engine Listen(s) still running after both returned", n)
	}
}
