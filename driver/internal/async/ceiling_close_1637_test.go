package async

import (
	"context"
	"errors"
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

// TestCeilingCloseDuringDialAgain1637: a server that refuses every login,
// three first calls; Close runs while the last refused caller waits to dial
// again (retrying), with the other two waiting on it.
func TestCeilingCloseDuringDialAgain1637(t *testing.T) {
	for round := range 20 {
		srv := &startServer{limit: 0, startup: time.Millisecond, exit: time.Millisecond}
		p, c := newStartPool(t, srv, 4) // HealthCheck 0: no health check
		if p.hcStop != nil {
			t.Fatal("the pool runs a health check; the test needs it off")
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 3)
		for i := range 3 {
			wg.Go(func() {
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, errs[i] = p.Acquire(ctx, i)
			})
		}
		close(start)
		// Wait for the dial again's wait, with the others waiting on it.
		deadline := time.Now().Add(5 * time.Second)
		for {
			c.mu.Lock()
			ready := c.retrying && c.waiting == 2
			c.mu.Unlock()
			if ready {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("round %d: no dial again with two waiters within 5 s", round)
			}
			time.Sleep(100 * time.Microsecond)
		}
		closed := time.Now()
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if el := time.Since(closed); el > time.Second {
			t.Errorf("round %d: the callers returned %v after Close", round, el)
		}
		closeResults(t, errs)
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
