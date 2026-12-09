package async

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// openSampler reads a pool's open count over and over, from its own
// goroutine, and counts every reading above the cap: the cap must hold at
// every instant, not only at rest. It reads the counter itself (Stats would
// take every worker's lock and so serialise the scans it watches).
type openSampler struct {
	cur     atomic.Pointer[func() int64] // reads the count being watched
	cap     int64
	samples atomic.Int64
	over    atomic.Int64
	max     atomic.Int64
	stop    chan struct{}
	done    chan struct{}
}

func startOpenSampler(limit int) *openSampler {
	s := &openSampler{cap: int64(limit), stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		for {
			select {
			case <-s.stop:
				return
			default:
			}
			read := s.cur.Load()
			if read == nil {
				runtime.Gosched()
				continue
			}
			n := (*read)()
			s.samples.Add(1)
			if n > s.cap {
				s.over.Add(1)
			}
			if n > s.max.Load() {
				s.max.Store(n)
			}
			runtime.Gosched()
		}
	}()
	return s
}

// watch makes the sampler read the counter at n.
func (s *openSampler) watch(n *int64) {
	read := func() int64 { return atomic.LoadInt64(n) }
	s.cur.Store(&read)
}

// watchFunc makes the sampler read with read.
func (s *openSampler) watchFunc(read func() int64) { s.cur.Store(&read) }

func (s *openSampler) end(t *testing.T) {
	t.Helper()
	close(s.stop)
	<-s.done
	t.Logf("sampler: %d readings, %d above MaxOpen=%d, highest %d", s.samples.Load(), s.over.Load(), s.cap, s.max.Load())
	if s.over.Load() > 0 {
		t.Errorf("the open count was above MaxOpen=%d in %d of %d readings (highest %d)", s.cap, s.over.Load(), s.samples.Load(), s.max.Load())
	}
}

// TestPoolOpenNeverAboveMaxOpen1601 is the reproduction of #1601 kept as the
// test: test/conformance/memcached TestPool_MaxOpenRespected against the pool
// with a fake connection, at the memcached pool's sizing for MaxOpen 2 on 4
// workers (MaxIdlePerWorker = max(ceil(2/4), 2) = 2). Before the fix, a
// caller whose scan missed a connection released onto a list it had already
// passed dialled one more, and the pool ended with 3 open in 12 to 23 of
// 30,000 iterations under -race (v1.5.11, #1586's parent and main). Here the
// sampler checks the count at every instant, and each iteration checks it at
// rest.
func TestPoolOpenNeverAboveMaxOpen1601(t *testing.T) {
	const iters, maxOpen, nw, n = 30000, 2, 4, 32
	s := startOpenSampler(maxOpen)
	var overAtRest, peakOver int
	hist := map[int]int{}
	for it := 0; it < iters; it++ {
		var dials atomic.Int64
		p := NewPool(PoolConfig{MaxOpen: maxOpen, MaxIdlePerWorker: 2, NumWorkers: nw},
			func(ctx context.Context, w int) (*fakeConn, error) {
				dials.Add(1)
				runtime.Gosched() // a dial takes time; let the others run
				return newFake(w), nil
			})
		s.watch(&p.openCount)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		// newClient's first Ping.
		c0, err := p.Acquire(ctx, -1)
		if err != nil {
			t.Fatal(err)
		}
		p.Release(c0)
		var inUse, peak atomic.Int64
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := p.Acquire(ctx, -1)
				if err != nil {
					t.Error(err)
					return
				}
				v := inUse.Add(1)
				for {
					m := peak.Load()
					if v <= m || peak.CompareAndSwap(m, v) {
						break
					}
				}
				runtime.Gosched() // the request's round trip
				inUse.Add(-1)
				p.Release(c)
			}()
		}
		wg.Wait()
		cancel()
		st := p.Stats()
		hist[st.Open]++
		if st.Open > maxOpen {
			overAtRest++
			if overAtRest <= 3 {
				t.Logf("iteration %d: Open=%d Idle=%d InUse=%d PerWorker=%v dials=%d", it, st.Open, st.Idle, st.InUse, st.PerWorker, dials.Load())
			}
		}
		if peak.Load() > maxOpen {
			peakOver++
		}
		_ = p.Close()
	}
	s.end(t)
	t.Logf("%d iterations: Open at rest %v", iters, hist)
	if overAtRest > 0 {
		t.Errorf("Stats().Open above MaxOpen=%d at rest in %d of %d iterations", maxOpen, overAtRest, iters)
	}
	if peakOver > 0 {
		t.Errorf("more than MaxOpen=%d connections in use at once in %d iterations", maxOpen, peakOver)
	}
}

// pingConn is a fakeConn whose Ping runs a hook.
type pingConn struct {
	*fakeConn
	ping func() error
}

func (c *pingConn) Ping(ctx context.Context) error {
	if c.ping != nil {
		return c.ping()
	}
	return nil
}

// TestPoolCapHoldsAcrossHealthCheck1601: the health check takes idle
// connections off their lists to ping them, and closes the ones that fail or
// have expired. A connection it holds counts as in use, so a caller at MaxOpen
// waits for it instead of dialling one more, and a connection it closes makes
// room for a dial.
func TestPoolCapHoldsAcrossHealthCheck1601(t *testing.T) {
	t.Run("a caller at MaxOpen waits for the ping", func(t *testing.T) {
		for _, fail := range []bool{false, true} {
			inPing := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			var dials atomic.Int64
			p := NewPool(PoolConfig{NumWorkers: 2, MaxOpen: 1, MaxIdlePerWorker: 2, HealthCheck: 5 * time.Millisecond},
				func(ctx context.Context, w int) (*pingConn, error) {
					dials.Add(1)
					c := &pingConn{fakeConn: newFake(w)}
					c.ping = func() error {
						first := false
						once.Do(func() { first = true })
						if !first {
							return nil
						}
						close(inPing)
						<-release
						if fail {
							return errors.New("ping failed")
						}
						return nil
					}
					return c, nil
				})
			c, err := p.Acquire(context.Background(), 0)
			if err != nil {
				t.Fatal(err)
			}
			p.Release(c)
			<-inPing // the sweep holds c off its list

			got := make(chan *pingConn, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				c, err := p.Acquire(ctx, 1)
				if err != nil {
					t.Error(err)
					got <- nil
					return
				}
				got <- c
			}()
			time.Sleep(30 * time.Millisecond)
			if d, o := dials.Load(), atomic.LoadInt64(&p.openCount); d != 1 || o != 1 {
				t.Fatalf("fail=%v: while the sweep pings: dials=%d open=%d, want 1 and 1", fail, d, o)
			}
			select {
			case <-got:
				t.Fatalf("fail=%v: Acquire returned while the only connection was being pinged", fail)
			default:
			}
			close(release)
			c2 := <-got
			if c2 == nil {
				t.FailNow()
			}
			if fail {
				if c2 == c || dials.Load() != 2 {
					t.Fatalf("fail=%v: got the pinged connection back (%v) or dials=%d, want a new one and 2", fail, c2 == c, dials.Load())
				}
			} else if c2 != c || dials.Load() != 1 {
				t.Fatalf("fail=%v: got a new connection (%v) or dials=%d, want the pinged one and 1", fail, c2 != c, dials.Load())
			}
			if o := atomic.LoadInt64(&p.openCount); o != 1 {
				t.Fatalf("fail=%v: open=%d, want 1", fail, o)
			}
			p.Release(c2)
			_ = p.Close()
		}
	})

	t.Run("under load with failing pings and expiring connections", func(t *testing.T) {
		// More callers than MaxOpen, with pauses between their requests,
		// so that slots are free at times and the sweep runs: it skips a
		// list while every slot is in use.
		const maxOpen, nw, callers = 3, 4, 6
		s := startOpenSampler(maxOpen)
		var dials, failedPings atomic.Int64
		p := NewPool(PoolConfig{NumWorkers: nw, MaxOpen: maxOpen, MaxIdlePerWorker: 2, HealthCheck: time.Millisecond},
			func(ctx context.Context, w int) (*pingConn, error) {
				dials.Add(1)
				runtime.Gosched()
				f := newFake(w)
				f.maxLife = time.Duration(1+rand.IntN(20)) * time.Millisecond
				c := &pingConn{fakeConn: f}
				c.ping = func() error {
					runtime.Gosched()
					if rand.IntN(3) == 0 {
						failedPings.Add(1)
						return errors.New("ping failed")
					}
					return nil
				}
				return c, nil
			})
		s.watch(&p.openCount)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		deadline := time.Now().Add(400 * time.Millisecond)
		var ops atomic.Int64
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for time.Now().Before(deadline) {
					c, err := p.Acquire(ctx, -1)
					if err != nil {
						t.Error(err)
						return
					}
					runtime.Gosched()
					if rand.IntN(16) == 0 {
						p.Discard(c)
					} else {
						p.Release(c)
					}
					ops.Add(1)
					time.Sleep(time.Duration(rand.IntN(300)) * time.Microsecond)
				}
			}()
		}
		wg.Wait()
		_ = p.Close()
		s.end(t)
		t.Logf("%d acquires, %d dials, %d failed pings", ops.Load(), dials.Load(), failedPings.Load())
		if failedPings.Load() == 0 {
			t.Errorf("the health check never closed a connection: the test did not test it")
		}
	})
}

// TestPoolCapHoldsAcrossTheCeiling1601: with WaitAtRefusal (PostgreSQL), the
// pool waits at the server's connection limit, and its waiters' dials are
// counted against MaxOpen like any other. MaxOpen below, at and above the
// server's limit; callers that time out while they wait, and connections that
// are discarded, exercise the ceiling's ways out.
func TestPoolCapHoldsAcrossTheCeiling1601(t *testing.T) {
	const maxOpen, nw, callers = 6, 2, 24
	for _, limit := range []int64{maxOpen - 3, maxOpen, maxOpen + 3} {
		t.Run("", func(t *testing.T) {
			srv := &limitServer{delay: func(int64) time.Duration { return time.Duration(rand.IntN(200)) * time.Microsecond }}
			srv.limit.Store(limit)
			p := newCeilingPool(t, srv, maxOpen, nw)
			s := startOpenSampler(maxOpen)
			s.watch(&p.openCount)
			live := startOpenSampler(maxOpen)
			live.watchFunc(srv.live.Load)
			deadline := time.Now().Add(400 * time.Millisecond)
			var ops, timeouts, refusals atomic.Int64
			var wg sync.WaitGroup
			for i := 0; i < callers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for time.Now().Before(deadline) {
						d := 50 * time.Millisecond
						if rand.IntN(8) == 0 {
							d = time.Duration(rand.IntN(500)) * time.Microsecond
						}
						ctx, cancel := context.WithTimeout(context.Background(), d)
						c, err := p.Acquire(ctx, -1)
						cancel()
						switch {
						case err == nil:
						case errors.Is(err, context.DeadlineExceeded):
							timeouts.Add(1)
							continue
						case errors.Is(err, errLimit):
							refusals.Add(1)
							continue
						default:
							t.Error(err)
							return
						}
						time.Sleep(time.Duration(rand.IntN(100)) * time.Microsecond)
						if rand.IntN(8) == 0 {
							p.Discard(c)
						} else {
							p.Release(c)
						}
						ops.Add(1)
					}
				}()
			}
			wg.Wait()
			s.end(t)
			live.end(t)
			t.Logf("limit %d: %d acquires, %d time-outs, %d refusals returned; server: %d dials, %d refused, peak %d live", limit, ops.Load(), timeouts.Load(), refusals.Load(), srv.dials.Load(), srv.refusals.Load(), srv.peak.Load())
			if pk := srv.peak.Load(); pk > maxOpen {
				t.Errorf("the server saw %d connections at once, MaxOpen=%d", pk, maxOpen)
			}
			if o := atomic.LoadInt64(&p.openCount); o != srv.live.Load() || o > maxOpen {
				t.Errorf("at rest: open=%d, server live=%d, MaxOpen=%d", o, srv.live.Load(), maxOpen)
			}
			checkTokens(t, p, 0)
		})
	}
}

// TestPoolAtMaxOpenWaysOut1601: a caller at MaxOpen whose look with the lists
// locked finds neither an idle connection nor room (a state the slot
// accounting leaves only to a closing pool; made here by counting a
// connection the pool does not hold) waits and never dials. It returns at its
// context's end, at the pool's Close, when the count falls (a connection
// closed), or with a connection released onto a list.
func TestPoolAtMaxOpenWaysOut1601(t *testing.T) {
	newPool := func(maxOpen int) (*Pool[*fakeConn], *atomic.Int64) {
		var dials atomic.Int64
		p := NewPool(PoolConfig{NumWorkers: 2, MaxOpen: maxOpen, MaxIdlePerWorker: 2},
			func(ctx context.Context, w int) (*fakeConn, error) {
				dials.Add(1)
				return newFake(w), nil
			})
		return p, &dials
	}
	waiting := func(t *testing.T, p *Pool[*fakeConn], dials *atomic.Int64, wantDials int64, ch chan error) {
		t.Helper()
		time.Sleep(20 * time.Millisecond)
		select {
		case err := <-ch:
			t.Fatalf("Acquire returned (%v) before its way out", err)
		default:
		}
		if d := dials.Load(); d != wantDials {
			t.Fatalf("dials=%d while at MaxOpen, want %d", d, wantDials)
		}
	}
	acquire := func(p *Pool[*fakeConn], ctx context.Context) (chan error, chan *fakeConn) {
		errc := make(chan error, 1)
		connc := make(chan *fakeConn, 1)
		go func() {
			c, err := p.Acquire(ctx, 0)
			if err != nil {
				errc <- err
				return
			}
			connc <- c
		}()
		return errc, connc
	}

	t.Run("context", func(t *testing.T) {
		p, dials := newPool(1)
		defer func() { _ = p.Close() }()
		atomic.AddInt64(&p.openCount, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err := p.Acquire(ctx, 0)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want a deadline", err)
		}
		if d, o, s := dials.Load(), atomic.LoadInt64(&p.openCount), len(p.sem); d != 0 || o != 1 || s != 0 {
			t.Fatalf("after the time-out: dials=%d open=%d slots=%d, want 0, 1, 0", d, o, s)
		}
	})

	t.Run("close", func(t *testing.T) {
		p, dials := newPool(1)
		atomic.AddInt64(&p.openCount, 1)
		errc, _ := acquire(p, context.Background())
		waiting(t, p, dials, 0, errc)
		_ = p.Close()
		if err := <-errc; !errors.Is(err, ErrPoolClosed) {
			t.Fatalf("err = %v, want ErrPoolClosed", err)
		}
	})

	t.Run("a connection closed", func(t *testing.T) {
		p, dials := newPool(1)
		defer func() { _ = p.Close() }()
		atomic.AddInt64(&p.openCount, 1)
		errc, connc := acquire(p, context.Background())
		waiting(t, p, dials, 0, errc)
		atomic.AddInt64(&p.openCount, -1) // the connection counted is closed
		select {
		case c := <-connc:
			p.Release(c)
		case err := <-errc:
			t.Fatal(err)
		}
		if d, o := dials.Load(), atomic.LoadInt64(&p.openCount); d != 1 || o != 1 {
			t.Fatalf("dials=%d open=%d, want 1 and 1", d, o)
		}
	})

	t.Run("a connection released", func(t *testing.T) {
		p, dials := newPool(2)
		defer func() { _ = p.Close() }()
		held, err := p.Acquire(context.Background(), 1)
		if err != nil {
			t.Fatal(err)
		}
		atomic.AddInt64(&p.openCount, 1)
		errc, connc := acquire(p, context.Background())
		waiting(t, p, dials, 1, errc)
		p.Release(held)
		select {
		case c := <-connc:
			if c != held {
				t.Fatalf("got another connection, want the released one")
			}
			p.Release(c)
		case err := <-errc:
			t.Fatal(err)
		}
		if d := dials.Load(); d != 1 {
			t.Fatalf("dials=%d, want 1", d)
		}
		atomic.AddInt64(&p.openCount, -1)
	})
}

// atRestWait is how long waitAllIdle waits for every open connection to be
// back on an idle list.
const atRestWait = 2 * time.Second

// waitAllIdle returns the pool's Stats once every open connection is on an
// idle list (Idle == Open) and the open count is at most maxOpen. It polls
// instead of reading once, because the health sweep takes one connection off
// its list while it pings it, so a read made at the instant the callers end
// can see Idle == Open-1 (the list is whole again within the ping). It prints
// how long Idle took to reach Open, counted from since. When that has not
// happened within atRestWait it fails the test with the history of the wait,
// so a connection that is lost from its list, not just held by the sweep,
// still fails. A run of equal samples is printed once, with its first and last
// time and its length.
func waitAllIdle(t *testing.T, p *Pool[*pingConn], label string, maxOpen int, since time.Time) PoolStats {
	t.Helper()
	type sample struct {
		at   time.Duration // first sample of the run, since the start of the wait
		last time.Duration // last sample of the run
		n    int
		st   PoolStats
	}
	var hist []sample
	count := 0
	deadline := since.Add(atRestWait)
	for {
		st := p.Stats()
		now := time.Since(since)
		count++
		if n := len(hist); n > 0 && hist[n-1].st.Open == st.Open && hist[n-1].st.Idle == st.Idle && fmt.Sprint(hist[n-1].st.PerWorker) == fmt.Sprint(st.PerWorker) {
			hist[n-1].last = now
			hist[n-1].n++
		} else {
			hist = append(hist, sample{at: now, last: now, n: 1, st: st})
		}
		if st.Idle == st.Open && st.Open <= maxOpen {
			t.Logf("at rest [%s]: Idle reached Open (%d) after %v (ns=%d, %d samples)", label, st.Open, now, now.Nanoseconds(), count)
			return st
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Microsecond)
	}
	var b strings.Builder
	for _, s := range hist {
		fmt.Fprintf(&b, "\n\t%v..%v x%d: Open=%d Idle=%d PerWorker=%v", s.at, s.last, s.n, s.st.Open, s.st.Idle, s.st.PerWorker)
	}
	t.Fatalf("at rest [%s]: Idle did not reach Open (at most %d) within %v of the start of the wait; the health sweep (HealthCheck=1ms) takes one connection off its list for the length of a ping, so a connection missing this long is lost from the idle lists. Stats history (every sample, equal runs joined):%s", label, maxOpen, atRestWait, b.String())
	return PoolStats{}
}

// TestPoolNegativeMaxIdlePerWorker1601: a negative MaxIdlePerWorker reaches
// the pool unchanged from all three drivers (they default only zero). The
// pool caps an idle list only when MaxIdlePerWorker > 0 (Release and the
// health check), so a negative value lets every open connection stay idle on
// one worker's list. MaxOpen still caps the total: before #1601 a negative
// value left the open count with no bound at all.
func TestPoolNegativeMaxIdlePerWorker1601(t *testing.T) {
	const maxOpen, nw, callers = 3, 4, 32
	var dials atomic.Int64
	var closed atomic.Int64
	p := NewPool(PoolConfig{NumWorkers: nw, MaxOpen: maxOpen, MaxIdlePerWorker: -1, HealthCheck: time.Millisecond},
		func(ctx context.Context, w int) (*pingConn, error) {
			dials.Add(1)
			runtime.Gosched()
			c := &pingConn{fakeConn: newFake(w)}
			c.ping = func() error { return nil }
			return c, nil
		})
	defer func() { _ = p.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Every connection open on worker 0's list: none is closed for the list's length.
	var held []*pingConn
	for i := 0; i < maxOpen; i++ {
		c, err := p.Acquire(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	for _, c := range held {
		p.Release(c)
	}
	st := waitAllIdle(t, p, "release", maxOpen, time.Now())
	if st.Open != maxOpen || st.PerWorker[0].Idle != maxOpen {
		t.Fatalf("after releasing %d onto worker 0: Open=%d PerWorker=%v, want all %d idle on worker 0", maxOpen, st.Open, st.PerWorker, maxOpen)
	}
	for _, c := range held {
		if c.closed.Load() {
			closed.Add(1)
		}
	}
	if closed.Load() != 0 {
		t.Fatalf("%d connections closed on release with no idle cap", closed.Load())
	}

	// Under load, with the health check running, the total stays at MaxOpen.
	s := startOpenSampler(maxOpen)
	s.watch(&p.openCount)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 2000; j++ {
				c, err := p.Acquire(ctx, -1)
				if err != nil {
					t.Error(err)
					return
				}
				runtime.Gosched()
				p.Release(c)
			}
		}()
	}
	wg.Wait()
	rest := time.Now()
	s.end(t)
	st = waitAllIdle(t, p, "load", maxOpen, rest)
	t.Logf("MaxIdlePerWorker=-1: %d dials for %d acquires; at rest Open=%d Idle=%d PerWorker=%v", dials.Load(), callers*2000+maxOpen, st.Open, st.Idle, st.PerWorker)
	if st.Open > maxOpen || st.Idle != st.Open {
		t.Fatalf("at rest: Open=%d Idle=%d, want at most %d, all idle", st.Open, st.Idle, maxOpen)
	}
	if d := dials.Load(); d != maxOpen {
		t.Errorf("dials=%d, want %d: with no idle cap nothing is closed, so nothing is dialled again", d, maxOpen)
	}
}

// slowServer stands in for a slow server: while slow is set, a Ping answers
// after answer, or fails when its context (the health check's ping time-out)
// ends first. pinging is closed at the first such Ping.
type slowServer struct {
	slow     atomic.Bool
	answer   time.Duration
	once     sync.Once
	pinging  chan struct{}
	dials    atomic.Int64
	answered atomic.Int64
	timedOut atomic.Int64
}

type slowConn struct {
	*fakeConn
	srv *slowServer
}

func (c *slowConn) Ping(ctx context.Context) error {
	if !c.srv.slow.Load() {
		return nil
	}
	c.srv.once.Do(func() { close(c.srv.pinging) })
	select {
	case <-time.After(c.srv.answer):
		c.srv.answered.Add(1)
		return nil
	case <-ctx.Done():
		c.srv.timedOut.Add(1)
		return ctx.Err()
	}
}

func newSlowPool(t *testing.T, cfg PoolConfig, answer time.Duration) (*Pool[*slowConn], *slowServer) {
	t.Helper()
	srv := &slowServer{pinging: make(chan struct{}), answer: answer}
	p := NewPool(cfg, func(ctx context.Context, w int) (*slowConn, error) {
		srv.dials.Add(1)
		return &slowConn{fakeConn: newFake(w), srv: srv}, nil
	})
	t.Cleanup(func() {
		srv.slow.Store(false)
		_ = p.Close()
	})
	return p, srv
}

// fillIdle opens n connections, perWorker on each worker from 0 in turn,
// and releases them all, so that each list holds perWorker idle.
func fillIdle(t *testing.T, p *Pool[*slowConn], n, perWorker int) {
	t.Helper()
	var held []*slowConn
	for i := 0; i < n; i++ {
		c, err := p.Acquire(context.Background(), i/perWorker)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	for _, c := range held {
		p.Release(c)
	}
}

// sweepPing is the health check's interval in the slow-server tests, and so
// its ping time-out (pingTimeout): the longest one Ping can take.
const sweepPing = 400 * time.Millisecond

// sweepSlack is what the tests allow on top of one ping time-out for the
// scheduler (and -race).
const sweepSlack = 250 * time.Millisecond

// slowAnswer is how long the slow server takes to answer a Ping: inside the
// ping time-out, so the connection survives and goes back on its list.
const slowAnswer = sweepPing * 3 / 4

// TestPoolSweepAgainstASlowServer1601: the health check frees each
// connection's slot as soon as that connection is done, so a caller at
// MaxOpen waits at most one ping time-out, never one per connection of the
// list being swept. Before, a connection whose slow Ping succeeded held its
// slot until the last Ping of its list.
func TestPoolSweepAgainstASlowServer1601(t *testing.T) {
	t.Run("idle connections beside the pinged one are taken at once", func(t *testing.T) {
		const maxOpen = 4
		p, srv := newSlowPool(t, PoolConfig{NumWorkers: 1, MaxOpen: maxOpen, MaxIdlePerWorker: maxOpen, HealthCheck: sweepPing}, slowAnswer)
		fillIdle(t, p, maxOpen, maxOpen)
		srv.slow.Store(true)
		<-srv.pinging // the sweep holds a connection in a Ping that will time out
		start := time.Now()
		c, err := p.Acquire(context.Background(), 0)
		waited := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		srv.slow.Store(false)
		t.Logf("waited %v with %d idle and one in a slow Ping (ping time-out %v); open %d", waited, maxOpen-1, sweepPing, atomic.LoadInt64(&p.openCount))
		if waited > sweepPing+sweepSlack {
			t.Errorf("waited %v, more than one ping time-out (%v) and slack", waited, sweepPing)
		}
		if o := atomic.LoadInt64(&p.openCount); o > maxOpen {
			t.Errorf("open %d, MaxOpen %d", o, maxOpen)
		}
		p.Release(c)
	})

	t.Run("every free connection is in a slow Ping that succeeds", func(t *testing.T) {
		// One connection in use, three idle, MaxOpen 4: the sweep takes the
		// three, one after the other, and each Ping answers after
		// slowAnswer. A caller with the last slot finds nothing idle.
		const maxOpen = 4
		p, srv := newSlowPool(t, PoolConfig{NumWorkers: 1, MaxOpen: maxOpen, MaxIdlePerWorker: maxOpen, HealthCheck: sweepPing}, slowAnswer)
		fillIdle(t, p, maxOpen, maxOpen)
		var held []*slowConn
		for i := 0; i < maxOpen-3; i++ {
			c, err := p.Acquire(context.Background(), 0)
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, c)
		}
		srv.slow.Store(true)
		<-srv.pinging
		var wg sync.WaitGroup
		waits := make([]time.Duration, 3)
		got := make([]*slowConn, 3)
		for i := range waits {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				start := time.Now()
				c, err := p.Acquire(context.Background(), 0)
				waits[i] = time.Since(start)
				if err != nil {
					t.Error(err)
					return
				}
				got[i] = c
			}(i)
		}
		wg.Wait()
		srv.slow.Store(false)
		longest := max(waits[0], waits[1], waits[2])
		t.Logf("3 callers, each connection in turn in a %v Ping (ping time-out %v): waits %v, longest %v; dials %d", slowAnswer, sweepPing, waits, longest, srv.dials.Load())
		if longest > sweepPing+sweepSlack {
			t.Errorf("a caller waited %v, more than one ping time-out (%v) and slack", longest, sweepPing)
		}
		if o := atomic.LoadInt64(&p.openCount); o > maxOpen {
			t.Errorf("open %d, MaxOpen %d", o, maxOpen)
		}
		for _, c := range append(got, held...) {
			if c != nil {
				p.Release(c)
			}
		}
	})

	t.Run("the only free connection is in the Ping: wait for its time-out", func(t *testing.T) {
		const maxOpen = 2
		p, srv := newSlowPool(t, PoolConfig{NumWorkers: 1, MaxOpen: maxOpen, MaxIdlePerWorker: maxOpen, HealthCheck: sweepPing}, time.Hour)
		held, err := p.Acquire(context.Background(), 0)
		if err != nil {
			t.Fatal(err)
		}
		idle, err := p.Acquire(context.Background(), 0)
		if err != nil {
			t.Fatal(err)
		}
		p.Release(idle)
		srv.slow.Store(true)
		<-srv.pinging
		start := time.Now()
		c, err := p.Acquire(context.Background(), 0)
		waited := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		srv.slow.Store(false)
		t.Logf("waited %v for the pinged connection (ping time-out %v); dials %d, open %d", waited, sweepPing, srv.dials.Load(), atomic.LoadInt64(&p.openCount))
		if waited > sweepPing+sweepSlack {
			t.Errorf("waited %v, more than one ping time-out (%v) and slack", waited, sweepPing)
		}
		if waited < sweepPing/4 {
			t.Errorf("waited %v: did not wait for the connection in the Ping", waited)
		}
		if o := atomic.LoadInt64(&p.openCount); o > maxOpen {
			t.Errorf("open %d, MaxOpen %d", o, maxOpen)
		}
		p.Release(c)
		p.Release(held)
	})
}

// TestPoolSweepAcrossSeveralWorkers1601: idle connections on every worker's
// list, the health check sweeping them against a slow server, and MaxOpen
// callers at once. Every caller is served within one ping time-out: the
// connection in the Ping holds one slot, the others are taken from the lists.
func TestPoolSweepAcrossSeveralWorkers1601(t *testing.T) {
	const nw, perWorker = 4, 3
	const maxOpen = nw * perWorker
	p, srv := newSlowPool(t, PoolConfig{NumWorkers: nw, MaxOpen: maxOpen, MaxIdlePerWorker: perWorker, HealthCheck: sweepPing}, slowAnswer)
	fillIdle(t, p, maxOpen, perWorker)
	if st := p.Stats(); st.Idle != maxOpen {
		t.Fatalf("idle %d (%v), want %d", st.Idle, st.PerWorker, maxOpen)
	}
	s := startOpenSampler(maxOpen)
	s.watch(&p.openCount)
	srv.slow.Store(true)
	<-srv.pinging
	var wg sync.WaitGroup
	waits := make([]time.Duration, maxOpen)
	conns := make([]*slowConn, maxOpen)
	for i := 0; i < maxOpen; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := time.Now()
			c, err := p.Acquire(context.Background(), i%nw)
			waits[i] = time.Since(start)
			if err != nil {
				t.Error(err)
				return
			}
			conns[i] = c
		}(i)
	}
	wg.Wait()
	srv.slow.Store(false)
	s.end(t)
	var longest time.Duration
	for _, w := range waits {
		longest = max(longest, w)
	}
	t.Logf("%d callers on %d workers during a slow sweep (%v Pings, ping time-out %v): longest wait %v; dials %d, pings answered %d, timed out %d", maxOpen, nw, slowAnswer, sweepPing, longest, srv.dials.Load(), srv.answered.Load(), srv.timedOut.Load())
	if longest > sweepPing+sweepSlack {
		t.Errorf("a caller waited %v, more than one ping time-out (%v) and slack", longest, sweepPing)
	}
	for _, c := range conns {
		if c != nil {
			p.Release(c)
		}
	}
}

// gatedServer holds every dial until release is closed.
type gatedServer struct {
	parked  atomic.Int64
	release chan struct{}
}

func (g *gatedServer) dial(ctx context.Context, w int) (*fakeConn, error) {
	g.parked.Add(1)
	<-g.release
	return newFake(w), nil
}

// TestPoolCountsADialBeforeItIsMade1601: a dial is counted in the open count
// from before it is made, against MaxOpen, with a fixed outcome: n dials
// held in flight count n, the callers beyond MaxOpen do not dial, and the
// count is MaxOpen once they finish. A pool that counted after the dial
// would show 0 here, whatever the scheduling.
func TestPoolCountsADialBeforeItIsMade1601(t *testing.T) {
	const maxOpen, callers = 3, 5
	g := &gatedServer{release: make(chan struct{})}
	p := NewPool(PoolConfig{NumWorkers: 2, MaxOpen: maxOpen, MaxIdlePerWorker: maxOpen}, g.dial)
	defer func() { _ = p.Close() }()
	got := make(chan *fakeConn, callers)
	for i := 0; i < callers; i++ {
		go func() {
			c, err := p.Acquire(context.Background(), -1)
			if err != nil {
				t.Error(err)
				got <- nil
				return
			}
			got <- c
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for g.parked.Load() < maxOpen && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	time.Sleep(20 * time.Millisecond) // a caller beyond MaxOpen would have dialled by now
	if n := g.parked.Load(); n != maxOpen {
		t.Fatalf("%d dials in flight, want %d", n, maxOpen)
	}
	if o := atomic.LoadInt64(&p.openCount); o != maxOpen {
		t.Fatalf("open count %d with %d dials in flight, want %d: a dial is counted before it is made", o, maxOpen, maxOpen)
	}
	close(g.release)
	var cs []*fakeConn
	for i := 0; i < maxOpen; i++ {
		cs = append(cs, <-got)
	}
	for _, c := range cs {
		p.Release(c)
	}
	for i := maxOpen; i < callers; i++ {
		if c := <-got; c != nil {
			p.Release(c)
		}
	}
	if n, o := g.parked.Load(), atomic.LoadInt64(&p.openCount); n != maxOpen || o != maxOpen {
		t.Fatalf("after all callers: dials %d, open %d, want %d and %d", n, o, maxOpen, maxOpen)
	}
}
