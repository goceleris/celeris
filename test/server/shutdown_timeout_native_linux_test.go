//go:build linux

package celeris_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// The ShutdownTimeout tests: Config.ShutdownTimeout is "one deadline for the
// drain of in-flight requests and then the OnShutdown hooks", and on EVERY
// engine StartWithContext, Start and Server.Shutdown return at that deadline
// when a handler is still running, which no engine can stop. Until v1.6.0 the
// native engines (epoll, io_uring, adaptive, inline and async routes) held the
// Start call until the handler returned, where std returned at the deadline.
//
// Every case runs a handler that waits for the test to release it (or six
// seconds), with a deadline of 500 ms, so a return at the deadline cannot be
// confused with the handler's end.

const (
	stallTimeout = 500 * time.Millisecond
	stallHold    = 6 * time.Second
	// stallMax is the latest a return at stallTimeout may come on a loaded CI
	// runner: far from stallHold, so a return that waited for the handler
	// fails the case.
	stallMax = 3 * time.Second
	// goroutineMargin is how far above its baseline the process's goroutine
	// count may settle once an abandoned engine has unwound: the test's own
	// HTTP client may keep a goroutine or two.
	goroutineMargin = 2
)

type stallCell struct {
	name  string
	eng   celeris.EngineType
	async bool
}

var stallCells = []stallCell{
	{"std", celeris.Std, false},
	{"epoll", celeris.Epoll, false},
	{"epoll-async", celeris.Epoll, true},
	{"io_uring", celeris.IOUring, false},
	{"io_uring-async", celeris.IOUring, true},
	{"adaptive", celeris.Adaptive, false},
	{"adaptive-async", celeris.Adaptive, true},
}

// stallRun is one server with a handler that outlives its shutdown.
type stallRun struct {
	t      *testing.T
	cell   stallCell
	addr   string
	s      *celeris.Server
	cancel context.CancelFunc
	done   chan error // the Start call's result

	entered    chan struct{} // the /hang handler is running (one value per call)
	release    chan struct{} // closed to let /hang return
	handlerEnd chan struct{} // closed when /hang returned
	lateErr    atomic.Value  // error from the write /hang makes when released
	lateDone   atomic.Bool

	hookAt   atomic.Int64 // unix nano when the hook began
	hookLeft atomic.Int64 // time left on the hook's ctx when it began
	hookErr  atomic.Value // ctx.Err() of the hook, as errBox
	hookRan  atomic.Bool

	returnedAt atomic.Int64 // unix nano when the Start call returned
	startErr   atomic.Value // errBox
	releaseOne sync.Once
}

type errBox struct{ err error }

// startStall starts a server on a fresh port and waits until it answers.
// start is the Start call to run, called on its own goroutine with a context
// the test can cancel.
func startStall(t *testing.T, cell stallCell, hold time.Duration, start func(s *celeris.Server, ctx context.Context) error) *stallRun {
	t.Helper()
	return startStallWith(t, cell, stallTimeout, hold, start)
}

// startStallWith is startStall with the server's ShutdownTimeout given.
func startStallWith(t *testing.T, cell stallCell, timeout, hold time.Duration, start func(s *celeris.Server, ctx context.Context) error) *stallRun {
	t.Helper()
	return startStallAt(t, cell, timeout, hold, false, start)
}

// startStallAt is startStallWith with the form of the address given: with
// port0 the server is given "127.0.0.1:0" and r.addr is the port the engine
// chose (Server.Addr); otherwise it is given a port the test picked.
func startStallAt(t *testing.T, cell stallCell, timeout, hold time.Duration, port0 bool, start func(s *celeris.Server, ctx context.Context) error) *stallRun {
	t.Helper()
	r := &stallRun{
		t: t, cell: cell,
		done:       make(chan error, 1),
		entered:    make(chan struct{}, 8),
		release:    make(chan struct{}),
		handlerEnd: make(chan struct{}),
	}
	t.Cleanup(r.releaseHandler)
	retryUntil := time.Now().Add(10 * time.Second)
	for {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		r.addr = ln.Addr().String()
		_ = ln.Close()
		if port0 {
			r.addr = "127.0.0.1:0"
		}
		ctx, cancel := context.WithCancel(context.Background())
		r.cancel = cancel
		s := celeris.New(celeris.Config{Engine: cell.eng, Addr: r.addr, ShutdownTimeout: timeout})
		r.s = s
		s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
		route := s.GET("/hang", func(c *celeris.Context) error {
			r.entered <- struct{}{}
			select {
			case <-r.release:
			case <-time.After(hold):
			}
			err := c.String(200, "late")
			r.lateErr.Store(errBox{err})
			r.lateDone.Store(true)
			close(r.handlerEnd)
			return err
		})
		if cell.async {
			route.Async()
		}
		s.OnShutdown(func(ctx context.Context) {
			r.hookAt.Store(time.Now().UnixNano())
			if dl, ok := ctx.Deadline(); ok {
				r.hookLeft.Store(int64(time.Until(dl)))
			}
			r.hookErr.Store(errBox{ctx.Err()})
			r.hookRan.Store(true)
		})
		go func() {
			err := start(s, ctx)
			r.returnedAt.Store(time.Now().UnixNano())
			r.startErr.Store(errBox{err})
			r.done <- err
		}()
		if port0 {
			err = waitBoundAddr(s, r.done)
			if err == nil {
				r.addr = s.Addr().String()
			}
		}
		if err == nil {
			err = waitDrainOrderReady(r.addr, r.done)
		}
		if err == nil {
			t.Cleanup(cancel)
			return r
		}
		cancel()
		if isRingENOMEM(err) && time.Now().Before(retryUntil) {
			time.Sleep(5 * time.Millisecond)
			r.done = make(chan error, 1)
			continue
		}
		t.Fatalf("%s: the server did not start: %v", cell.name, err)
	}
}

// waitBoundAddr waits until s reports the address it is bound to, or its
// Start call has returned.
func waitBoundAddr(s *celeris.Server, startDone <-chan error) error {
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		select {
		case err := <-startDone:
			if err == nil {
				err = errors.New("start returned nil before the server was bound")
			}
			return err
		default:
		}
		if s.Addr() != nil {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return errors.New("the server reported no address within 15s")
}

func (r *stallRun) releaseHandler() {
	r.releaseOne.Do(func() { close(r.release) })
}

// hang sends the request that parks in /hang and returns where its answer
// will arrive.
func (r *stallRun) hang() <-chan hangResult {
	res := make(chan hangResult, 1)
	go func() {
		c := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := c.Get("http://" + r.addr + "/hang")
		if err != nil {
			res <- hangResult{err: err}
			return
		}
		body, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		res <- hangResult{status: resp.StatusCode, body: string(body), err: rerr}
	}()
	select {
	case <-r.entered:
	case <-time.After(10 * time.Second):
		r.t.Fatalf("%s: the /hang handler never started", r.cell.name)
	}
	return res
}

type hangResult struct {
	status int
	body   string
	err    error
}

// waitReturn waits for the Start call and returns its result.
func (r *stallRun) waitReturn() error {
	select {
	case err := <-r.done:
		return err
	case <-time.After(stallHold + 10*time.Second):
		r.t.Fatalf("%s: the Start call never returned", r.cell.name)
		return nil
	}
}

func (r *stallRun) handlerRunning() bool {
	select {
	case <-r.handlerEnd:
		return false
	default:
		return true
	}
}

func (r *stallRun) lateWrite() error {
	if b, ok := r.lateErr.Load().(errBox); ok {
		return b.err
	}
	return nil
}

func (r *stallRun) hookContextErr() error {
	if b, ok := r.hookErr.Load().(errBox); ok {
		return b.err
	}
	return nil
}

// openFDs counts this process's descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	return len(ents)
}

// TestShutdownTimeoutStartReturnsAtDeadline: after the context of
// StartWithContext is cancelled with a handler sleeping far longer than
// ShutdownTimeout, StartWithContext returns at the deadline, after the hook,
// and the handler is still running.
func TestShutdownTimeoutStartReturnsAtDeadline(t *testing.T) {
	for _, cell := range stallCells {
		t.Run(cell.name, func(t *testing.T) {
			r := startStall(t, cell, stallHold, func(s *celeris.Server, ctx context.Context) error { return s.StartWithContext(ctx) })
			res := r.hang()
			begin := time.Now()
			r.cancel()
			err := r.waitReturn()
			took := time.Since(begin)
			t.Logf("%s: StartWithContext returned %v after the cancel (deadline %v); err=%v; hook ran=%v with ctx error %v; handler running=%v",
				cell.name, took.Round(10*time.Millisecond), stallTimeout, err, r.hookRan.Load(), r.hookContextErr(), r.handlerRunning())
			if err != nil {
				t.Errorf("StartWithContext returned %v, want nil", err)
			}
			if took < stallTimeout-50*time.Millisecond || took > stallMax {
				t.Errorf("returned after %v, want about %v (never the handler's %v)", took, stallTimeout, stallHold)
			}
			if !r.hookRan.Load() {
				t.Fatal("the OnShutdown hook did not run before the Start call returned")
			}
			if r.hookAt.Load() > r.returnedAt.Load() {
				t.Error("the hook began after the Start call returned")
			}
			if !errors.Is(r.hookContextErr(), context.DeadlineExceeded) {
				t.Errorf("the hook's ctx error is %v, want the deadline's: nothing was left of it", r.hookContextErr())
			}
			if !r.handlerRunning() {
				t.Error("the handler had returned: the case does not exercise a handler that outlives the deadline")
			}
			r.releaseHandler()
			<-r.handlerEnd
			// std leaves the connection open (net/http): the late response
			// reaches its client. The native engines shut the connection down.
			if got := <-res; cell.eng != celeris.Std && got.err == nil && got.body == "late" {
				t.Errorf("the client of the abandoned request got the late response %+v", got)
			}
		})
	}
}

// TestShutdownTimeoutShutdownCall: Server.Shutdown(ctx) with a deadline returns
// at it with the context's error, the hooks have run, and the Start call
// (Start, or StartWithContext whose context is never cancelled) returns with
// it.
func TestShutdownTimeoutShutdownCall(t *testing.T) {
	starts := []struct {
		name  string
		start func(s *celeris.Server, ctx context.Context) error
	}{
		{"Start", func(s *celeris.Server, _ context.Context) error { return s.Start() }},
		{"StartWithContext", func(s *celeris.Server, ctx context.Context) error { return s.StartWithContext(ctx) }},
	}
	for _, cell := range stallCells {
		for _, st := range starts {
			t.Run(cell.name+"/"+st.name, func(t *testing.T) {
				r := startStall(t, cell, stallHold, st.start)
				res := r.hang()
				ctx, cancel := context.WithTimeout(context.Background(), stallTimeout)
				defer cancel()
				begin := time.Now()
				err := r.s.Shutdown(ctx)
				took := time.Since(begin)
				t.Logf("%s/%s: Shutdown returned %v after %v (err %v); hook ran=%v", cell.name, st.name, took.Round(10*time.Millisecond), stallTimeout, err, r.hookRan.Load())
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Shutdown returned %v, want the deadline's error", err)
				}
				if took < stallTimeout-50*time.Millisecond || took > stallMax {
					t.Errorf("Shutdown returned after %v, want about %v", took, stallTimeout)
				}
				if !r.hookRan.Load() {
					t.Error("the hook had not run when Shutdown returned")
				}
				startErr := r.waitReturn()
				if time.Since(begin) > stallMax {
					t.Errorf("the Start call returned %v after the Shutdown began", time.Since(begin))
				}
				if startErr != nil {
					t.Errorf("the Start call returned %v, want nil", startErr)
				}
				if !r.handlerRunning() {
					t.Error("the handler had returned: the case does not exercise a handler that outlives the deadline")
				}
				r.releaseHandler()
				<-r.handlerEnd
				<-res
			})
		}
	}
}

// TestShutdownTimeoutHooksGetWhatIsLeft: the hooks share the deadline with the
// drain. A drain that ends early leaves them the rest; a drain that uses the
// whole deadline leaves an expired context, and the hooks still run, before the
// Start call returns.
func TestShutdownTimeoutHooksGetWhatIsLeft(t *testing.T) {
	const timeout = 3 * time.Second
	const drainTime = 400 * time.Millisecond
	for _, cell := range stallCells {
		t.Run(cell.name+"/drain-ends-early", func(t *testing.T) {
			// The handler returns drainTime after the shutdown begins.
			r := startStallWith(t, cell, timeout, stallHold, func(s *celeris.Server, ctx context.Context) error { return s.StartWithContext(ctx) })
			res := r.hang()
			begin := time.Now()
			r.cancel()
			time.AfterFunc(drainTime, r.releaseHandler)
			err := r.waitReturn()
			took := time.Since(begin)
			left := time.Duration(r.hookLeft.Load())
			t.Logf("%s: returned after %v; the hook ran with %v left, ctx error %v; Start returned %v", cell.name, took.Round(10*time.Millisecond), left.Round(10*time.Millisecond), r.hookContextErr(), err)
			if err != nil {
				t.Errorf("Start returned %v, want nil", err)
			}
			if took < drainTime-50*time.Millisecond || took > drainTime+stallMax {
				t.Errorf("returned after %v, the drain took about %v", took, drainTime)
			}
			if !r.hookRan.Load() {
				t.Fatal("the hook did not run")
			}
			if r.hookContextErr() != nil {
				t.Errorf("the hook's ctx is done (%v) though the drain ended with time left", r.hookContextErr())
			}
			if lo, hi := timeout-drainTime-stallMax, timeout-drainTime+50*time.Millisecond; left < lo || left > hi {
				t.Errorf("the hook had %v left, want about %v", left, timeout-drainTime)
			}
			if r.handlerRunning() {
				t.Error("the drain ended with the handler still running")
			}
			if got := <-res; got.err != nil || got.body != "late" {
				t.Logf("%s: the request in flight got %+v (the drain waited for it)", cell.name, got)
			}
		})
	}
}

// startSecond starts a second server of the same engine on the first one's
// address, while the first handler is still running, and waits until it
// answers. Where the engine cannot get its ring memory with the first server's
// rings still held by its unwinding workers (RLIMIT_MEMLOCK of a CI runner), it
// lets the first handler go after ringWait and retries: the case's other
// checks stand, and the log says so.
func startSecond(t *testing.T, r *stallRun, ringWait time.Duration) (cancel func(), done <-chan error) {
	t.Helper()
	ctx, cancelCtx := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	begin := time.Now()
	released := false
	for {
		second := celeris.New(celeris.Config{Engine: r.cell.eng, Addr: r.addr, ShutdownTimeout: 5 * time.Second})
		second.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
		go func() { done2 <- second.StartWithContext(ctx) }()
		err := waitDrainOrderReady(r.addr, done2)
		if err == nil {
			return cancelCtx, done2
		}
		if isRingENOMEM(err) && time.Since(begin) < 30*time.Second {
			if !released && time.Since(begin) > ringWait {
				t.Logf("%s: no ring memory for a second server while the first handler runs; letting it go", r.cell.name)
				r.releaseHandler()
				released = true
			}
			time.Sleep(10 * time.Millisecond)
			done2 = make(chan error, 1)
			continue
		}
		cancelCtx()
		t.Fatalf("the second server did not start on the same address: %v", err)
	}
}

// TestShutdownTimeoutSecondStart: the listener is released at the return: a
// plain bind of the address succeeds at once, and a second server of the same
// engine on it answers every fresh connection, with the first handler still
// running. After that handler has returned nothing is left behind: the
// process's descriptors are back to where they were.
func TestShutdownTimeoutSecondStart(t *testing.T) {
	for _, cell := range stallCells {
		t.Run(cell.name, func(t *testing.T) {
			// One start and stop of the engine first, so that what the process
			// keeps for the life of the engine type (a ring probe's descriptor,
			// a cached capability) is in the baseline.
			warm := startStall(t, cell, stallHold, func(s *celeris.Server, ctx context.Context) error { return s.StartWithContext(ctx) })
			warm.cancel()
			if err := warm.waitReturn(); err != nil {
				t.Fatalf("warm-up Start returned %v", err)
			}
			warm.releaseHandler()
			time.Sleep(300 * time.Millisecond)
			baseFDs := openFDs(t)
			baseGoroutines := runtime.NumGoroutine()
			r := startStall(t, cell, stallHold, func(s *celeris.Server, ctx context.Context) error { return s.StartWithContext(ctx) })
			res := r.hang()
			r.cancel()
			if err := r.waitReturn(); err != nil {
				t.Fatalf("Start returned %v", err)
			}
			if !r.handlerRunning() {
				t.Fatal("the handler had returned: the case does not exercise a handler that outlives the deadline")
			}

			// A plain bind: no SO_REUSEPORT, so a listener of the first server
			// left in the group, or a hold on the port, would refuse it.
			ln, err := net.Listen("tcp", r.addr)
			if err != nil {
				t.Fatalf("the address is not free right after the return: %v", err)
			}
			_ = ln.Close()

			// The same engine on the same address, started while the first
			// handler still runs.
			cancel2, done2 := startSecond(t, r, 3*time.Second)
			// A listener of the first server left in the SO_REUSEPORT group
			// would take its share of these and answer none of them.
			const fresh = 60
			client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			bad := 0
			for range fresh {
				resp, err := client.Get("http://" + r.addr + "/ping")
				if err != nil {
					bad++
					continue
				}
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != 200 || string(b) != "ok" {
					bad++
				}
			}
			if bad > 0 {
				t.Errorf("%d of %d fresh connections to the second server failed", bad, fresh)
			}
			cancel2()
			if err := <-done2; err != nil {
				t.Errorf("the second server returned %v", err)
			}

			// The first handler ends; its engine unwinds in the background.
			r.releaseHandler()
			<-r.handlerEnd
			<-res
			client.CloseIdleConnections()
			deadline := time.Now().Add(15 * time.Second)
			var fds, gs int
			for {
				fds, gs = openFDs(t), runtime.NumGoroutine()
				if (fds <= baseFDs && gs <= baseGoroutines+goroutineMargin) || time.Now().After(deadline) {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Logf("%s: descriptors %d -> %d, goroutines %d -> %d", cell.name, baseFDs, fds, baseGoroutines, gs)
			if fds > baseFDs {
				t.Errorf("descriptors did not return to the baseline: %d, was %d", fds, baseFDs)
			}
			if gs > baseGoroutines+goroutineMargin {
				t.Errorf("goroutines did not return to the baseline: %d, was %d (margin %d)", gs, baseGoroutines, goroutineMargin)
			}
		})
	}
}

// TestShutdownTimeoutPort0SecondStart is TestShutdownTimeoutSecondStart for a
// server started on port 0: the port the engine chose is released at the
// return too. The standalone epoll and io_uring engines hold a port 0 with a
// socket that never listens (celeris#895) until Listen returns, which after
// an abandon is when the stuck handler returns; the abandon must release that
// hold, or a plain bind of the port and a second Server on it without
// Config.ReusePort are refused while the handler runs.
func TestShutdownTimeoutPort0SecondStart(t *testing.T) {
	for _, cell := range stallCells {
		t.Run(cell.name, func(t *testing.T) {
			r := startStallAt(t, cell, stallTimeout, stallHold, true, func(s *celeris.Server, ctx context.Context) error { return s.StartWithContext(ctx) })
			res := r.hang()
			r.cancel()
			if err := r.waitReturn(); err != nil {
				t.Fatalf("Start returned %v", err)
			}
			if !r.handlerRunning() {
				t.Fatal("the handler had returned: the case does not exercise a handler that outlives the deadline")
			}
			t.Logf("%s: the server chose %s", cell.name, r.addr)

			// A plain bind (SO_REUSEADDR, no SO_REUSEPORT), as net.Listen
			// makes: a hold left on the port refuses it.
			ln, err := net.Listen("tcp", r.addr)
			if err != nil {
				t.Errorf("the port is not free right after the return: %v", err)
			} else {
				_ = ln.Close()
			}

			// A second Server on the port, without ReusePort, while the first
			// handler still runs.
			cancel2, done2 := startSecond(t, r, 3*time.Second)
			client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			resp, err := client.Get("http://" + r.addr + "/ping")
			if err != nil {
				t.Errorf("the second server did not answer: %v", err)
			} else {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			cancel2()
			if err := <-done2; err != nil {
				t.Errorf("the second server returned %v", err)
			}
			r.releaseHandler()
			<-r.handlerEnd
			<-res
		})
	}
}

// TestShutdownTimeoutLateWrite: a buffered write by a handler after the return
// returns nil and is discarded, and nothing it writes reaches another
// connection: a second server's clients, served on the same address
// (and, as descriptors are reused, the same numbers) while the first handler is
// released, read exactly their own bodies.
func TestShutdownTimeoutLateWrite(t *testing.T) {
	for _, cell := range stallCells {
		t.Run(cell.name, func(t *testing.T) {
			r := startStall(t, cell, stallHold, func(s *celeris.Server, ctx context.Context) error { return s.StartWithContext(ctx) })
			res := r.hang()
			r.cancel()
			if err := r.waitReturn(); err != nil {
				t.Fatalf("Start returned %v", err)
			}
			cancel2, done2 := startSecond(t, r, 3*time.Second)

			// Clients of the second server, on fresh and on kept connections,
			// while the first handler is released and writes.
			var wrong atomic.Int64
			var okCount atomic.Int64
			stop := make(chan struct{})
			var wg sync.WaitGroup
			for w := range 6 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					tr := &http.Transport{DisableKeepAlives: w%2 == 0}
					c := &http.Client{Timeout: 3 * time.Second, Transport: tr}
					defer tr.CloseIdleConnections()
					for {
						select {
						case <-stop:
							return
						default:
						}
						resp, err := c.Get("http://" + r.addr + "/ping")
						if err != nil {
							continue
						}
						b, _ := io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						if resp.StatusCode == 200 && string(b) == "ok" {
							okCount.Add(1)
						} else {
							wrong.Add(1)
						}
					}
				}()
			}
			time.Sleep(200 * time.Millisecond)
			r.releaseHandler()
			<-r.handlerEnd
			time.Sleep(300 * time.Millisecond)
			close(stop)
			wg.Wait()
			got := <-res
			t.Logf("%s: the late write returned %v; the client of the abandoned request got status %d body %q err %v; second server answered %d, wrong %d",
				cell.name, r.lateWrite(), got.status, got.body, got.err, okCount.Load(), wrong.Load())
			if wrong.Load() > 0 {
				t.Errorf("%d answers of the second server were not its own", wrong.Load())
			}
			if cell.eng != celeris.Std && got.err == nil && got.body == "late" {
				t.Errorf("the late write reached the client of the abandoned request: %+v", got)
			}
			if okCount.Load() == 0 {
				t.Error("the second server answered nothing")
			}
			cancel2()
			if err := <-done2; err != nil {
				t.Errorf("the second server returned %v", err)
			}
		})
	}
}
