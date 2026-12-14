package async

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// startServer stands in for PostgreSQL at a connection limit as it counts
// logins: a backend is counted from the moment its login starts, before the
// limit is checked, and a refused one stays counted until it has exited. So
// two logins that start together are both refused at a limit of 1, which
// limitServer (it counts only established connections) cannot do (#1637).
type startServer struct {
	limit    int64
	startup  time.Duration // a login's time before the limit check
	exit     time.Duration // a refused backend's time until it is no longer counted
	counted  atomic.Int64  // backends starting or established
	live     atomic.Int64  // established connections
	peak     atomic.Int64
	refusals atomic.Int64
	dials    atomic.Int64
}

type startConn struct {
	*fakeConn
	srv  *startServer
	once sync.Once
}

func (c *startConn) Close() error {
	c.once.Do(func() {
		c.srv.live.Add(-1)
		c.srv.counted.Add(-1)
	})
	return c.fakeConn.Close()
}

func (s *startServer) dial(ctx context.Context, w int) (*startConn, error) {
	s.dials.Add(1)
	s.counted.Add(1)
	time.Sleep(s.startup)
	if err := ctx.Err(); err != nil {
		s.counted.Add(-1)
		return nil, err
	}
	if s.counted.Load() > s.limit {
		s.refusals.Add(1)
		time.AfterFunc(s.exit, func() { s.counted.Add(-1) })
		return nil, errLimit
	}
	n := s.live.Add(1)
	for {
		p := s.peak.Load()
		if n <= p || s.peak.CompareAndSwap(p, n) {
			break
		}
	}
	return &startConn{fakeConn: newFake(w), srv: s}, nil
}

func newStartPool(t *testing.T, srv *startServer, maxOpen int) (*Pool[*startConn], *ceiling[*startConn]) {
	t.Helper()
	p := NewPool[*startConn](PoolConfig{NumWorkers: 2, MaxOpen: maxOpen}, srv.dial)
	c := waitAtRefusal(p, isErrLimit, nil)
	ceilings.Store(p, c)
	t.Cleanup(func() { _ = p.Close() })
	return p, c
}

// TestCeilingTwoFirstLoginsRefusedTogether1637: the shape of #1637 against
// the fake server. A fresh pool, a limit of 1, MaxOpen 4, and two calls at
// the same moment that each hold their connection 30 ms (the conformance
// test's pg_sleep): both logins are refused, and both calls must succeed, one
// after the other, in every round. The open count never goes above MaxOpen
// (PDRV1611's open-peak diagnostic) and the server never holds more than its
// limit. On main both calls return the refusal in every round.
func TestCeilingTwoFirstLoginsRefusedTogether1637(t *testing.T) {
	const rounds = 200
	var bothRefusedFirst, dials int64
	for round := 0; round < rounds; round++ {
		srv := &startServer{limit: 1, startup: 2 * time.Millisecond, exit: time.Millisecond}
		p, _ := newStartPool(t, srv, 4)
		s := startOpenSampler(4)
		s.watch(&p.openCount)
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range 2 {
			wg.Go(func() {
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				conn, err := p.Acquire(ctx, i)
				if err != nil {
					errs[i] = err
					return
				}
				time.Sleep(30 * time.Millisecond)
				p.Release(conn)
			})
		}
		close(start)
		wg.Wait()
		s.end(t)
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d: call %d: %v (refusals %d, dials %d): want both calls to succeed", round, i, err, srv.refusals.Load(), srv.dials.Load())
			}
		}
		if pk := srv.peak.Load(); pk > srv.limit {
			t.Fatalf("round %d: the server held %d connections, above its limit %d", round, pk, srv.limit)
		}
		if srv.refusals.Load() >= 2 {
			bothRefusedFirst++
		}
		dials += srv.dials.Load()
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d rounds: both first logins refused in %d; %d dials in all", rounds, bothRefusedFirst, dials)
	if bothRefusedFirst == 0 {
		t.Fatal("no round had both first logins refused: the fake server did not reproduce the race")
	}
}

// TestCeilingDialAgainIsBounded1637: when the server refuses every login, two
// first calls at the same moment still get the server's refusal, after at
// most ceilingRetryMax dials again (25 + 50 + 100 ms of waits), not after
// their contexts.
func TestCeilingDialAgainIsBounded1637(t *testing.T) {
	srv := &startServer{limit: 0, startup: time.Millisecond, exit: time.Millisecond}
	p, c := newStartPool(t, srv, 4)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	t0 := time.Now()
	for i := range 2 {
		wg.Go(func() {
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_, errs[i] = p.Acquire(ctx, i)
		})
	}
	close(start)
	wg.Wait()
	el := time.Since(t0)
	for i, err := range errs {
		if !errors.Is(err, errLimit) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("call %d: err = %v, want the server's refusal", i, err)
		}
	}
	// Two first dials, at most ceilingRetryMax dials again, and at most one
	// a probe started while a caller waited.
	if d := srv.dials.Load(); d > 2+ceilingRetryMax+1 {
		t.Fatalf("%d dials for 2 calls: want at most %d", d, 2+ceilingRetryMax+1)
	}
	if el > 2*time.Second {
		t.Fatalf("the refusals took %v, want about 175 ms of waits", el)
	}
	t.Logf("every login refused: both calls refused after %v, %d dials", el.Round(time.Millisecond), srv.dials.Load())
	c.mu.Lock()
	retrying, retries := c.retrying, c.retries
	c.mu.Unlock()
	if retrying || retries != 0 {
		t.Fatalf("after the refusal: retrying %v, retries %d, want false and 0", retrying, retries)
	}
	checkTokens(t, p, 0)
}
