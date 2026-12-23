package async

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// limitServer stands in for a server with a connection limit: a dial over the
// limit fails with errLimit, which the tests' classifier calls a refusal.
type limitServer struct {
	limit    atomic.Int64
	live     atomic.Int64
	peak     atomic.Int64
	refusals atomic.Int64
	dials    atomic.Int64
	// delay, when set, is how long the n-th dial (from 1) takes before the
	// server answers it.
	delay func(n int64) time.Duration
}

var errLimit = errors.New("too many clients already (53300)")

func isErrLimit(err error) bool { return errors.Is(err, errLimit) }

type limitConn struct {
	*fakeConn
	srv  *limitServer
	once sync.Once
}

func (c *limitConn) Close() error {
	c.once.Do(func() { c.srv.live.Add(-1) })
	return c.fakeConn.Close()
}

func (s *limitServer) dial(ctx context.Context, w int) (*limitConn, error) {
	n := s.dials.Add(1)
	if s.delay != nil {
		time.Sleep(s.delay(n))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for {
		n := s.live.Load()
		if n >= s.limit.Load() {
			s.refusals.Add(1)
			return nil, errLimit
		}
		if s.live.CompareAndSwap(n, n+1) {
			for {
				p := s.peak.Load()
				if n+1 <= p || s.peak.CompareAndSwap(p, n+1) {
					break
				}
			}
			return &limitConn{fakeConn: newFake(w), srv: s}, nil
		}
	}
}

func newCeilingPool(t *testing.T, srv *limitServer, maxOpen, workers int) *Pool[*limitConn] {
	t.Helper()
	p := NewPool[*limitConn](PoolConfig{NumWorkers: workers, MaxOpen: maxOpen}, srv.dial)
	ceilings.Store(p, waitAtRefusal(p, isErrLimit, nil))
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// ceilings maps a test's pool to its ceiling.
var ceilings sync.Map

func ceilState[C Conn](p *Pool[C]) (held, waiting int) {
	v, _ := ceilings.Load(p)
	c := v.(*ceiling[C])
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held, c.waiting
}

// checkTokens asserts the semaphore accounting with inUse connections out:
// every token is either an acquirer's slot or a held token.
func checkTokens[C Conn](t *testing.T, p *Pool[C], inUse int) {
	t.Helper()
	held, waiting := ceilState(p)
	if waiting != 0 {
		t.Fatalf("waiting = %d at rest, want 0", waiting)
	}
	if got := len(p.sem); got != inUse+held {
		t.Fatalf("len(sem) = %d, want in use %d + held %d", got, inUse, held)
	}
}

func TestCeilingWaiterIsWokenByARelease(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(2)
	p := newCeilingPool(t, srv, 4, 1)
	ctx := context.Background()
	a, err := p.Acquire(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.Acquire(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *limitConn, 1)
	errc := make(chan error, 1)
	go func() {
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		c, err := p.Acquire(wctx, 0)
		if err != nil {
			errc <- err
			return
		}
		got <- c
	}()
	// The third call is refused by the server and must wait, not fail.
	deadline := time.Now().Add(5 * time.Second)
	for srv.refusals.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-errc:
		t.Fatalf("the call at the server's limit returned %v, want a wait", err)
	case <-got:
		t.Fatal("the call at the server's limit got a connection with none free")
	case <-time.After(30 * time.Millisecond):
	}
	if st := p.Stats(); st.Open != 2 {
		t.Fatalf("Open = %d while waiting, want 2 (a waiter is not open)", st.Open)
	}
	p.Release(a)
	select {
	case c := <-got:
		if c != a {
			t.Fatalf("the waiter got %p, want the released conn %p", c, a)
		}
		p.Release(c)
	case err := <-errc:
		t.Fatalf("waiter: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter was not woken by the release")
	}
	p.Release(b)
	if st := p.Stats(); st.Open != 2 || st.InUse != 0 {
		t.Fatalf("stats after = %+v, want Open 2, InUse 0", st)
	}
	checkTokens(t, p, 0)
}

func TestCeilingZeroOpenReturnsTheError(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(0)
	p := newCeilingPool(t, srv, 4, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := p.Acquire(ctx, 0)
	if !errors.Is(err, errLimit) {
		t.Fatalf("err = %v, want the server's refusal", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("the refusal took %v, want it at once", el)
	}
	if st := p.Stats(); st.Open != 0 {
		t.Fatalf("Open = %d, want 0", st.Open)
	}
	checkTokens(t, p, 0)
	if held, _ := ceilState(p); held != 0 {
		t.Fatalf("held = %d after a refusal with nothing open, want 0", held)
	}
}

// TestCeilingZeroOpenManyCallers: many calls at once against a server that
// accepts nothing all get the error, none waits for its context.
func TestCeilingZeroOpenManyCallers(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(0)
	p := newCeilingPool(t, srv, 16, 4)
	var wg sync.WaitGroup
	var refused, other atomic.Int64
	start := time.Now()
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_, err := p.Acquire(ctx, -1)
			if errors.Is(err, errLimit) && !errors.Is(err, context.DeadlineExceeded) {
				refused.Add(1)
			} else {
				other.Add(1)
			}
		}()
	}
	wg.Wait()
	if refused.Load() != 32 {
		t.Fatalf("refused %d, other %d: want all 32 refused", refused.Load(), other.Load())
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("took %v", el)
	}
	checkTokens(t, p, 0)
}

func TestCeilingContextEndsWhileWaiting(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			srv := &limitServer{}
			srv.limit.Store(1)
			p := newCeilingPool(t, srv, 4, 1)
			a, err := p.Acquire(context.Background(), 0)
			if err != nil {
				t.Fatal(err)
			}
			var ctx context.Context
			var cancel context.CancelFunc
			if mode == "deadline" {
				ctx, cancel = context.WithTimeout(context.Background(), 250*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
				time.AfterFunc(250*time.Millisecond, cancel)
			}
			defer cancel()
			start := time.Now()
			_, err = p.Acquire(ctx, 0)
			el := time.Since(start)
			if err == nil {
				t.Fatal("Acquire at the server's limit returned a conn with none free")
			}
			// At once: within 100 ms of the context's end (250 ms).
			if el > 350*time.Millisecond {
				t.Fatalf("returned %v after the call, want within 100 ms of the context's end at 250 ms", el)
			}
			t.Logf("returned after %v (context ends at 250 ms)", el.Round(time.Millisecond))
			if !errors.Is(err, ctx.Err()) || !errors.Is(err, errLimit) {
				t.Fatalf("err = %v: want it to match the context's error and the refusal", err)
			}
			if !strings.HasPrefix(err.Error(), "celeris/pool: acquire blocked and timed out (MaxOpen=4") {
				t.Fatalf("err = %q, want the MaxOpen time-out family", err)
			}
			checkTokens(t, p, 1)
			p.Release(a)
			checkTokens(t, p, 0)
			// The pool still works: the next call gets the released conn.
			c, err := p.Acquire(context.Background(), 0)
			if err != nil || c != a {
				t.Fatalf("after: %v, %p (want %p)", err, c, a)
			}
			p.Release(c)
			checkTokens(t, p, 0)
		})
	}
}

// TestCeilingFortyAgainstTwenty: 40 concurrent calls, MaxOpen 40, a server
// limit of 20: every call succeeds, the server never sees more than 20.
func TestCeilingFortyAgainstTwenty(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(20)
	p := newCeilingPool(t, srv, 40, 8)
	var wg sync.WaitGroup
	var fails atomic.Int64
	var firstErr atomic.Value
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for round := 0; round < 5; round++ {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				c, err := p.Acquire(ctx, i)
				cancel()
				if err != nil {
					fails.Add(1)
					firstErr.CompareAndSwap(nil, err)
					return
				}
				time.Sleep(20 * time.Millisecond)
				p.Release(c)
			}
		}(i)
	}
	wg.Wait()
	if n := fails.Load(); n != 0 {
		t.Fatalf("%d calls failed, first: %v", n, firstErr.Load())
	}
	if pk := srv.peak.Load(); pk > 20 {
		t.Fatalf("server peak %d, want <= 20", pk)
	}
	st := p.Stats()
	if st.Open > 20 || st.InUse != 0 {
		t.Fatalf("stats after = %+v", st)
	}
	checkTokens(t, p, 0)
	t.Logf("dials %d, refusals %d, open %d", srv.dials.Load(), srv.refusals.Load(), st.Open)
}

// TestCeilingGrowsAgain: under steady load at a limit of 2, the pool stays
// at 2; when the limit rises to 5 it grows to 5, never above, with no failed
// call.
func TestCeilingGrowsAgain(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(2)
	p := newCeilingPool(t, srv, 8, 2)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var fails atomic.Int64
	var firstErr atomic.Value
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				c, err := p.Acquire(ctx, i)
				cancel()
				if err != nil {
					fails.Add(1)
					firstErr.CompareAndSwap(nil, err)
					return
				}
				time.Sleep(2 * time.Millisecond)
				p.Release(c)
			}
		}(i)
	}
	time.Sleep(500 * time.Millisecond)
	if n := srv.live.Load(); n != 2 {
		t.Errorf("server has %d connections at a limit of 2", n)
	}
	srv.limit.Store(5)
	deadline := time.Now().Add(10 * time.Second)
	for p.Stats().Open < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	// Open counts a connection from before its dial, so while the callers run
	// it reads 6 for the moment the ceiling's next probe dials past the limit
	// and is refused. It is read here, with no dial in flight, where it is 5.
	grown := p.Stats().Open
	if pk := srv.peak.Load(); pk > 5 {
		t.Fatalf("server peak %d, want <= 5", pk)
	}
	if n := fails.Load(); n != 0 {
		t.Fatalf("%d calls failed, first: %v", n, firstErr.Load())
	}
	checkTokens(t, p, 0)
	if grown != 5 {
		t.Fatalf("Open = %d 10 s after the limit rose to 5, want 5", grown)
	}
	t.Logf("dials %d, refusals %d", srv.dials.Load(), srv.refusals.Load())
}

// TestCeilingHeldTokensDrainWithoutDemand: with no calls, the probes give the
// held tokens back one per interval and stop.
func TestCeilingHeldTokensDrainWithoutDemand(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(1)
	p := newCeilingPool(t, srv, 4, 1)
	a, err := p.Acquire(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *limitConn, 1)
	go func() {
		c, err := p.Acquire(context.Background(), 0)
		if err != nil {
			t.Error(err)
		}
		done <- c
	}()
	deadline := time.Now().Add(5 * time.Second)
	for srv.refusals.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	p.Release(a)
	c := <-done
	p.Release(c)
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if held, _ := ceilState(p); held == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if held, _ := ceilState(p); held != 0 {
		t.Fatalf("held = %d after 10 s without demand, want 0", held)
	}
	checkTokens(t, p, 0)
}

// TestCeilingCloseReleasesTheWaiter: Close does not reach the ceiling (Pool
// has no field for it); the next probe sees the pool closed and the waiter
// returns ErrPoolClosed.
func TestCeilingCloseReleasesTheWaiter(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(1)
	p := NewPool[*limitConn](PoolConfig{NumWorkers: 1, MaxOpen: 4}, srv.dial)
	waitAtRefusal(p, isErrLimit, nil)
	a, err := p.Acquire(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := p.Acquire(context.Background(), 0)
		errc <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for srv.refusals.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(10 * time.Millisecond)
	_ = p.Close()
	select {
	case err := <-errc:
		if !errors.Is(err, ErrPoolClosed) {
			t.Fatalf("waiter err = %v, want ErrPoolClosed", err)
		}
	case <-time.After(ceilingProbeMax + 3*time.Second):
		t.Fatal("the waiter was not released after Close")
	}
	p.Release(a)
	if got := len(p.sem); got != 0 {
		t.Fatalf("len(sem) = %d after Close and the last release, want 0", got)
	}
}

// TestCeilingOtherDialErrorsAreReturned: an error the classifier does not
// call a refusal is the call's error, at once.
func TestCeilingOtherDialErrorsAreReturned(t *testing.T) {
	boom := errors.New("boom")
	var n atomic.Int64
	p := NewPool[*fakeConn](PoolConfig{NumWorkers: 1, MaxOpen: 4}, func(ctx context.Context, w int) (*fakeConn, error) {
		if n.Add(1) > 1 {
			return nil, boom
		}
		return newFake(w), nil
	})
	waitAtRefusal(p, func(err error) bool { return errors.Is(err, errLimit) }, nil)
	defer func() { _ = p.Close() }()
	a, err := p.Acquire(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Acquire(context.Background(), 0); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	p.Release(a)
	if got := len(p.sem); got != 0 {
		t.Fatalf("len(sem) = %d, want 0", got)
	}
}

// TestCeilingNeedsMaxOpen: without MaxOpen there is no semaphore to wait on,
// and the refusal is returned.
func TestCeilingNeedsMaxOpen(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(1)
	p := NewPool[*limitConn](PoolConfig{NumWorkers: 1}, srv.dial)
	defer func() { _ = p.Close() }()
	if waitAtRefusal(p, isErrLimit, nil) != nil {
		t.Fatal("WaitAtRefusal took effect on a pool without MaxOpen")
	}
	a, err := p.Acquire(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Acquire(context.Background(), 0); !errors.Is(err, errLimit) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	p.Release(a)
}

// TestCeilingContextEndsWhileQueuedBehindTheCeiling: a caller that arrives
// while the pool is held at the server's limit queues in Acquire behind the
// held tokens (not in the dial); its context ending returns it at once with
// the context's error.
func TestCeilingContextEndsWhileQueuedBehindTheCeiling(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(1)
	p := newCeilingPool(t, srv, 2, 1)
	a, err := p.Acquire(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *limitConn, 1)
	go func() {
		c, err := p.Acquire(context.Background(), 0)
		if err != nil {
			t.Error(err)
		}
		got <- c
	}()
	deadline := time.Now().Add(5 * time.Second)
	for srv.refusals.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	dials := srv.dials.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = p.Acquire(ctx, 0)
	el := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's error", err)
	}
	if el > 350*time.Millisecond {
		t.Fatalf("returned %v after the call, want within 100 ms of the context's end at 250 ms", el)
	}
	t.Logf("queued caller: %v after %v", err, el.Round(time.Millisecond))
	if d := srv.dials.Load() - dials; d > 3 {
		t.Fatalf("%d dials while it waited, want only the probes' (at most 3 in 250 ms)", d)
	}
	p.Release(a)
	c := <-got
	p.Release(c)
	checkTokens(t, p, 0)
}

// TestCeilingAllDialsInFlightAreRefused: nothing is open, 16 callers dial at
// once, every dial is in flight together (the server answers after 10 to 150
// ms) and every one is refused. A refusal that sees the others in flight
// waits for their outcome (a connection being opened counts as open); the
// last refusal finds nothing open, dials again alone up to ceilingRetryMax
// times while the others wait on it (#1637), and then every caller returns
// the server's error. The bound: the slowest in-flight dial's answer, at most
// one dial a probe started, and the dials again with their 175 ms of waits
// (here about 150 + 150 + 175 ms plus three answers); asserted with a margin
// for -race.
func TestCeilingAllDialsInFlightAreRefused(t *testing.T) {
	srv := &limitServer{delay: func(n int64) time.Duration {
		return 10*time.Millisecond + time.Duration(n%8)*20*time.Millisecond
	}}
	srv.limit.Store(0)
	p := newCeilingPool(t, srv, 16, 4)
	const callers = 16
	var wg sync.WaitGroup
	errs := make([]error, callers)
	durs := make([]time.Duration, callers)
	start := time.Now()
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s := time.Now()
			_, errs[i] = p.Acquire(ctx, i)
			durs[i] = time.Since(s)
		}()
	}
	wg.Wait()
	total := time.Since(start)
	var lo, hi time.Duration = time.Hour, 0
	for i, err := range errs {
		if !errors.Is(err, errLimit) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("caller %d: err = %v, want the server's refusal", i, err)
		}
		lo, hi = min(lo, durs[i]), max(hi, durs[i])
	}
	if total > 2*time.Second {
		t.Fatalf("the callers took %v, want the bound (300 ms, 2 s with the margin)", total)
	}
	// Each caller's dial, at most two a probe started, and the bounded dials
	// again of the last refused caller while the others waited on it
	// (ceilingRetryMax, #1637).
	if d := srv.dials.Load(); d > callers+2+ceilingRetryMax {
		t.Fatalf("%d dials for %d callers: a cascade of dials again", d, callers)
	}
	t.Logf("16 callers, every dial refused: fastest return %v, slowest %v, dials %d", lo.Round(time.Millisecond), hi.Round(time.Millisecond), srv.dials.Load())
	checkTokens(t, p, 0)
	if held, _ := ceilState(p); held != 0 {
		t.Fatalf("held = %d after nothing could open, want 0", held)
	}
}

// TestCeilingCloseReleasesEveryCallerAtOnce: with a health check (the
// PostgreSQL Pool always has one unless it is turned off), Close releases at
// once both a caller waiting at the ceiling in the dial and the callers queued
// in Acquire behind the held tokens: well before the first probe, which runs
// 100 ms after the ceiling forms.
func TestCeilingCloseReleasesEveryCallerAtOnce(t *testing.T) {
	srv := &limitServer{}
	srv.limit.Store(1)
	p := NewPool[*limitConn](PoolConfig{NumWorkers: 1, MaxOpen: 4, HealthCheck: time.Hour}, srv.dial)
	waitAtRefusal(p, isErrLimit, nil)
	a, err := p.Acquire(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 4)
	go func() {
		_, err := p.Acquire(context.Background(), 0)
		errc <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for srv.refusals.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	held := time.Now()
	// MaxOpen 4, one open: three held tokens (one the waiter's), so these
	// queue in Acquire.
	for i := 0; i < 3; i++ {
		go func() {
			_, err := p.Acquire(context.Background(), 0)
			errc <- err
		}()
	}
	time.Sleep(10 * time.Millisecond)
	dials := srv.dials.Load()
	closed := time.Now()
	_ = p.Close()
	for i := 0; i < 4; i++ {
		select {
		case err := <-errc:
			if !errors.Is(err, ErrPoolClosed) {
				t.Fatalf("caller err = %v, want ErrPoolClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%d of 4 callers still waiting 5 s after Close", 4-i)
		}
	}
	back := time.Now()
	if back.Sub(held) >= ceilingProbeFirst {
		t.Fatalf("the callers returned %v after the ceiling formed: not before the first probe", back.Sub(held))
	}
	t.Logf("4 callers back %v after Close", back.Sub(closed).Round(time.Microsecond))
	if d := srv.dials.Load() - dials; d != 0 {
		t.Fatalf("%d dials after Close", d)
	}
	p.Release(a)
	if got := len(p.sem); got != 0 {
		t.Fatalf("len(sem) = %d after Close and the last release, want 0", got)
	}
}

// TestCeilingCloseReturnsTheDriversError: the error WaitAtRefusal is given is
// what a caller gets once the pool is closed, both a caller waiting at the
// ceiling and a caller queued in Acquire at MaxOpen when a connection comes
// back after Close; neither dials (a driver's callers match its own sentinel
// with errors.Is, not async.ErrPoolClosed).
func TestCeilingCloseReturnsTheDriversError(t *testing.T) {
	errDriverClosed := errors.New("driver: pool is closed")
	for _, tc := range []struct {
		name           string
		limit, maxOpen int
	}{
		{"waiting at the ceiling", 1, 4},
		{"queued at MaxOpen", 4, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &limitServer{}
			srv.limit.Store(int64(tc.limit))
			p := NewPool[*limitConn](PoolConfig{NumWorkers: 1, MaxOpen: tc.maxOpen, HealthCheck: time.Hour}, srv.dial)
			waitAtRefusal(p, isErrLimit, errDriverClosed)
			a, err := p.Acquire(context.Background(), 0)
			if err != nil {
				t.Fatal(err)
			}
			errc := make(chan error, 1)
			go func() {
				_, err := p.Acquire(context.Background(), 0)
				errc <- err
			}()
			if tc.limit < tc.maxOpen {
				deadline := time.Now().Add(5 * time.Second)
				for srv.refusals.Load() == 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
			}
			time.Sleep(20 * time.Millisecond)
			dials := srv.dials.Load()
			_ = p.Close()
			if tc.limit >= tc.maxOpen {
				// Queued at MaxOpen: its turn comes when a returns.
				select {
				case err := <-errc:
					t.Fatalf("queued caller returned before a connection came back: %v", err)
				case <-time.After(20 * time.Millisecond):
				}
				p.Release(a)
			}
			select {
			case err := <-errc:
				if !errors.Is(err, errDriverClosed) {
					t.Fatalf("caller err = %v, want the driver's closed error", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the caller was not released after Close")
			}
			if d := srv.dials.Load() - dials; d != 0 {
				t.Fatalf("%d dials after Close", d)
			}
			if tc.limit < tc.maxOpen {
				p.Release(a)
			}
			if got := len(p.sem); got != 0 {
				t.Fatalf("len(sem) = %d after Close and the last release, want 0", got)
			}
			if got := srv.live.Load(); got != 0 {
				t.Fatalf("%d connections still open on the server after Close and the last release", got)
			}
		})
	}
}
