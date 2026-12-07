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
	s.dials.Add(1)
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
	ceilings.Store(p, waitAtRefusal(p, isErrLimit))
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
			_, err = p.Acquire(ctx, 0)
			if err == nil {
				t.Fatal("Acquire at the server's limit returned a conn with none free")
			}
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
	grown := p.Stats().Open
	close(stop)
	wg.Wait()
	if grown != 5 {
		t.Fatalf("Open = %d 10 s after the limit rose to 5, want 5", grown)
	}
	if pk := srv.peak.Load(); pk > 5 {
		t.Fatalf("server peak %d, want <= 5", pk)
	}
	if n := fails.Load(); n != 0 {
		t.Fatalf("%d calls failed, first: %v", n, firstErr.Load())
	}
	checkTokens(t, p, 0)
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
	waitAtRefusal(p, isErrLimit)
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
	waitAtRefusal(p, func(err error) bool { return errors.Is(err, errLimit) })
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
	if waitAtRefusal(p, isErrLimit) != nil {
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
