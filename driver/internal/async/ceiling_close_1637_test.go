package async

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The pool closes while callers wait at the ceiling, with the health check
// OFF (no goroutine marks the ceiling closed at the close): every caller must
// get ErrPoolClosed, never the server's refusal (#1637 round 2). Two
// triggers: the close during a dial again's wait, and a dial in flight at the
// close that fails with another error (the second one also on main before
// #1637).

func closeResults(t *testing.T, errs []error) {
	t.Helper()
	for i, err := range errs {
		if !errors.Is(err, ErrPoolClosed) {
			t.Errorf("caller %d: err = %v, want ErrPoolClosed", i, err)
		}
	}
}

// gateServer is a server that refuses every login, with a gate per dial: the
// n-th dial (from 1) blocks, from the moment it is counted in dials, until
// gate n is released (or its context ends); a dial past the last gate is
// refused at once. The test decides when each answer is given, so the order of
// the pool's events does not depend on how fast goroutines start.
type gateServer struct {
	dials atomic.Int64
	mu    sync.Mutex
	gates []chan struct{}
}

// newBarrierServer holds the first k dials on one gate: release(0) answers
// them all.
func newBarrierServer(k int) *gateServer {
	g := make(chan struct{})
	s := &gateServer{}
	for range k {
		s.gates = append(s.gates, g)
	}
	return s
}

// newGateServer holds the first k dials, each on its own gate.
func newGateServer(k int) *gateServer {
	s := &gateServer{}
	for range k {
		s.gates = append(s.gates, make(chan struct{}))
	}
	return s
}

// release lets the i-th held dial (from 0) be answered with a refusal.
func (s *gateServer) release(i int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.gates[i]:
	default:
		close(s.gates[i])
	}
}

func (s *gateServer) releaseAll() {
	for i := range s.gates {
		s.release(i)
	}
}

func (s *gateServer) dial(ctx context.Context, w int) (*fakeConn, error) {
	n := s.dials.Add(1)
	if int(n) <= len(s.gates) {
		select {
		case <-s.gates[n-1]:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, errLimit
}

// newGatePool is a pool at MaxOpen 4 with the health check off (no goroutine
// marks the ceiling closed at the close), on srv.
func newGatePool(t *testing.T, srv *gateServer) (*Pool[*fakeConn], *ceiling[*fakeConn]) {
	t.Helper()
	p := NewPool[*fakeConn](PoolConfig{NumWorkers: 2, MaxOpen: 4}, srv.dial)
	c := waitAtRefusal(p, isErrLimit, nil)
	ceilings.Store(p, c)
	if p.hcStop != nil {
		t.Fatal("the pool runs a health check; the test needs it off")
	}
	t.Cleanup(func() {
		srv.releaseAll()
		_ = p.Close()
	})
	return p, c
}

// ceilingState reads the ceiling's state for a failure message.
func ceilingState[C Conn](c *ceiling[C], srv *gateServer) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("dials %d, in flight %d, waiting %d, held %d, retrying %v, retries %d, closed %v",
		srv.dials.Load(), c.inflight.Load(), c.waiting, c.held, c.retrying, c.retries, c.closed)
}

// pollFor polls cond (100 us apart) for at most 5 s. The bound only ends a
// test that would otherwise hang: it is not a wait the pool needs. On a miss
// it fails the test with what and the state it saw, so the missing
// precondition names itself, after a dump of every goroutine (only when the
// test is about to fail: a passing test pays nothing).
func pollFor(t *testing.T, what string, cond func() bool, state func() string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			st := state()
			dumpGoroutines(t)
			t.Fatalf("%s within 5 s: %s", what, st)
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// dumpGoroutines logs every goroutine's stack; tests call it only on the way
// to a failure.
func dumpGoroutines(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<20)
	t.Logf("goroutines at the failure:\n%s", buf[:runtime.Stack(buf, true)])
}

// waitCallers waits for the callers to return after the Close, for at most
// 5 s (a bound for a lost wake, not a wait the pool needs): on a miss, the
// state and the goroutines are logged before the test fails, so a caller left
// waiting names its place.
func waitCallers(t *testing.T, wg *sync.WaitGroup, what string, state func() string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		st := state()
		dumpGoroutines(t)
		t.Fatalf("%s: the callers did not return within 5 s after Close: %s", what, st)
	}
}

func startAcquirers(p *Pool[*fakeConn], n int) (*sync.WaitGroup, []error) {
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, errs[i] = p.Acquire(ctx, i)
		})
	}
	return &wg, errs
}

// TestCeilingCloseDuringDialAgain1637: a server that refuses every login,
// three first calls; Close runs while the last refused caller waits to dial
// again (retrying), with the other two waiting on it. The server answers none
// of the three first dials until all three are in flight (a barrier), so the
// state the test waits for (two waiters and a dial again) is forced, not left
// to goroutines that start within a millisecond of each other: a goroutine
// that starts late on a loaded runner would otherwise make the first refusal
// the only one in flight, and nothing would wait.
func TestCeilingCloseDuringDialAgain1637(t *testing.T) {
	for round := range 20 {
		srv := newBarrierServer(3)
		p, c := newGatePool(t, srv)
		wg, errs := startAcquirers(p, 3)
		state := func() string { return fmt.Sprintf("round %d: %s", round, ceilingState(c, srv)) }
		// Precondition 1: all three first dials in flight, none answered.
		pollFor(t, "round "+strconv.Itoa(round)+": the three first dials are not all in flight",
			func() bool { return c.inflight.Load() == 3 }, state)
		srv.release(0)
		// Precondition 2: two refused callers wait on the third, which dials
		// again after its wait (the first dials were all in flight, so the
		// first two refusals have a dial in flight and wait; the last one
		// has none).
		pollFor(t, "round "+strconv.Itoa(round)+": no dial again with two waiters",
			func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.retrying && c.waiting == 2
			}, state)
		if round == 0 {
			t.Logf("state formed before Close: %s", state())
		}
		closed := time.Now()
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		waitCallers(t, wg, "round "+strconv.Itoa(round), state)
		if el := time.Since(closed); el > time.Second {
			t.Errorf("round %d: the callers returned %v after Close", round, el)
		}
		closeResults(t, errs)
		if t.Failed() {
			t.Fatalf("round %d: %v", round, errs)
		}
	}
}

// TestCeilingCloseDuringDialAgainInFlight1637: as above, but Close lands while
// the dial again itself is in flight, and the server then refuses it. The
// caller that made it gets ErrPoolClosed, not the server's refusal, like the
// two waiting on it. The dial again is held by the server until Close has
// run, so the order is fixed.
func TestCeilingCloseDuringDialAgainInFlight1637(t *testing.T) {
	for round := range 20 {
		srv := newGateServer(4) // dials 1 to 3: the first calls; dial 4: the dial again
		p, c := newGatePool(t, srv)
		wg, errs := startAcquirers(p, 3)
		state := func() string { return fmt.Sprintf("round %d: %s", round, ceilingState(c, srv)) }
		pollFor(t, "round "+strconv.Itoa(round)+": the three first dials are not all in flight",
			func() bool { return c.inflight.Load() == 3 }, state)
		// Two refusals with a dial still in flight each: they wait.
		for i := range 2 {
			srv.release(i)
			pollFor(t, "round "+strconv.Itoa(round)+": a refused caller does not wait",
				func() bool {
					c.mu.Lock()
					defer c.mu.Unlock()
					return c.waiting == i+1
				}, state)
		}
		// The third refusal has nothing in flight and two waiting on it: it
		// dials again (dial 4) after its wait, and the server holds that dial.
		srv.release(2)
		pollFor(t, "round "+strconv.Itoa(round)+": the dial again is not in flight",
			func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.retrying && c.waiting == 2 && srv.dials.Load() == 4 && c.inflight.Load() == 1
			}, state)
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		srv.release(3) // the server refuses the dial again, after the close
		waitCallers(t, wg, "round "+strconv.Itoa(round), state)
		closeResults(t, errs)
		for i, err := range errs {
			if errors.Is(err, errLimit) {
				t.Errorf("round %d: caller %d: err = %v carries the server's refusal", round, i, err)
			}
		}
		if t.Failed() {
			t.Fatalf("round %d: %v", round, errs)
		}
	}
}

// gatedFailServer: dial 1 blocks until the gate opens and then fails with an
// error that is not a refusal; every other dial is refused at once.
type gatedFailServer struct {
	n     atomic.Int64
	gate  chan struct{}
	other error
}

func (s *gatedFailServer) dial(ctx context.Context, w int) (*fakeConn, error) {
	if s.n.Add(1) == 1 {
		<-s.gate
		return nil, s.other
	}
	return nil, errLimit
}

// TestCeilingCloseWithADialInFlightFailing1637: one caller's dial is in
// flight, the other's is refused and waits on it; the pool closes, and then
// the dial in flight fails with an error that is not a refusal. Both callers
// get ErrPoolClosed (the one whose dial failed, with its dial's error too).
func TestCeilingCloseWithADialInFlightFailing1637(t *testing.T) {
	srv := &gatedFailServer{gate: make(chan struct{}), other: errors.New("connection reset by peer")}
	p := NewPool[*fakeConn](PoolConfig{NumWorkers: 2, MaxOpen: 4}, srv.dial)
	c := waitAtRefusal(p, isErrLimit, nil)
	ceilings.Store(p, c)
	t.Cleanup(func() { _ = p.Close() })
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, errs[i] = p.Acquire(ctx, i)
		})
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		ready := c.waiting == 1
		c.mu.Unlock()
		if ready && srv.n.Load() == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no waiter with a dial in flight within 5 s")
		}
		time.Sleep(100 * time.Microsecond)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	close(srv.gate)
	wg.Wait()
	closeResults(t, errs)
	for i, err := range errs {
		if errors.Is(err, errLimit) {
			t.Errorf("caller %d: err = %v carries the server's refusal", i, err)
		}
	}
	t.Logf("errors: %v", errs)
}

// TestCeilingRetriesResetWhenTheRaceEnds1637: two first calls against a
// server that refuses everything, with contexts of 10 and 20 ms: the waiter's
// context ends while the other caller waits to dial again, then that one's
// ends in its wait. Nobody waits on the dial again any more, so its count of
// dials again is reset: the next race on the pool gets all three. (When the
// shorter context is the one dialling again, nothingOpen resets it.)
func TestCeilingRetriesResetWhenTheRaceEnds1637(t *testing.T) {
	for round := range 20 {
		srv := &startServer{limit: 0, startup: time.Millisecond, exit: time.Millisecond}
		p, c := newStartPool(t, srv, 4)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, d := range []time.Duration{10 * time.Millisecond, 20 * time.Millisecond} {
			wg.Go(func() {
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), d)
				defer cancel()
				_, _ = p.Acquire(ctx, i)
			})
		}
		close(start)
		wg.Wait()
		c.mu.Lock()
		retrying, retries, waiting := c.retrying, c.retries, c.waiting
		c.mu.Unlock()
		if retrying || retries != 0 || waiting != 0 {
			t.Fatalf("round %d: after both contexts ended: retrying %v, retries %d, waiting %d; want false, 0, 0", round, retrying, retries, waiting)
		}
		_ = p.Close()
	}
}
