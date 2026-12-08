package async

import (
	"context"
	"errors"
	"math/rand/v2"
	"runtime"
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
	st := p.Stats()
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
	s.end(t)
	st = p.Stats()
	t.Logf("MaxIdlePerWorker=-1: %d dials for %d acquires; at rest Open=%d Idle=%d PerWorker=%v", dials.Load(), callers*2000+maxOpen, st.Open, st.Idle, st.PerWorker)
	if st.Open > maxOpen || st.Idle != st.Open {
		t.Fatalf("at rest: Open=%d Idle=%d, want at most %d, all idle", st.Open, st.Idle, maxOpen)
	}
	if d := dials.Load(); d != maxOpen {
		t.Errorf("dials=%d, want %d: with no idle cap nothing is closed, so nothing is dialled again", d, maxOpen)
	}
}
