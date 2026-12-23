//go:build linux

package celeris_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// Tests of what a server that gave up waiting at its deadline (see
// shutdown_timeout_native_linux_test.go) does to its neighbours: another
// server of the same process bound to the same address, whose connections
// hold descriptor numbers the first server's workers closed. The first
// server's abandon must reach only its own sockets, however often it is
// asked, and however many descriptor numbers the process has reissued since
// its workers shut down.

var handoverCells = []stallCell{
	{"epoll", celeris.Epoll, false},
	{"epoll-async", celeris.Epoll, true},
	{"io_uring", celeris.IOUring, false},
	{"io_uring-async", celeris.IOUring, true},
	{"adaptive", celeris.Adaptive, false},
	{"adaptive-async", celeris.Adaptive, true},
}

// stuckRoutes are the routes whose handlers hold until released, and what
// each did when it was released after the shutdown.
type stuckRoutes struct {
	release chan struct{}
	once    sync.Once
	entered map[string]*atomic.Int64
	mu      sync.Mutex
	late    map[string][]string // route -> the result of each late write
}

var stuckRouteNames = []string{"str", "file", "stream"}

func newStuckRoutes() *stuckRoutes {
	sr := &stuckRoutes{release: make(chan struct{}), entered: map[string]*atomic.Int64{}, late: map[string][]string{}}
	for _, n := range stuckRouteNames {
		sr.entered[n] = new(atomic.Int64)
	}
	return sr
}

func (sr *stuckRoutes) let() { sr.once.Do(func() { close(sr.release) }) }

func (sr *stuckRoutes) put(route string, err error) {
	v := "nil"
	if err != nil {
		v = err.Error()
	}
	sr.mu.Lock()
	sr.late[route] = append(sr.late[route], v)
	sr.mu.Unlock()
}

func (sr *stuckRoutes) hold() {
	select {
	case <-sr.release:
	case <-time.After(30 * time.Second):
	}
}

// newStuckServer builds a server of the cell's engine on addr with the stuck
// routes /hang/str, /hang/file and /hang/stream and /ping. reusePort sets
// Config.ReusePort: a server that shares addr with another server on purpose
// (a blue-green hand-over, where the new one starts while the old one still
// listens) sets it, on the old server and on the new one.
func newStuckServer(cell stallCell, addr string, workers int, timeout time.Duration, sr *stuckRoutes, file string, reusePort bool) *celeris.Server {
	s := celeris.New(celeris.Config{Engine: cell.eng, Addr: addr, Workers: workers, ShutdownTimeout: timeout, ReusePort: reusePort})
	s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
	mark := func(r *celeris.Route) {
		if cell.async {
			r.Async()
		}
	}
	mark(s.GET("/hang/str", func(c *celeris.Context) error {
		sr.entered["str"].Add(1)
		sr.hold()
		err := c.String(200, "late-str")
		sr.put("str", err)
		return err
	}))
	mark(s.GET("/hang/file", func(c *celeris.Context) error {
		sr.entered["file"].Add(1)
		sr.hold()
		err := c.File(file)
		sr.put("file", err)
		return err
	}))
	mark(s.GET("/hang/stream", func(c *celeris.Context) error {
		// Counted on entry, as the str and file routes are: a count after the
		// three writes below would leave a handler that had started, and not
		// yet reached it, out of the count the test takes.
		sr.entered["stream"].Add(1)
		sw := c.StreamWriter()
		if sw == nil {
			sr.hold()
			sr.put("stream", nil)
			return nil
		}
		_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}})
		_, _ = sw.Write([]byte("early\n"))
		_ = sw.Flush()
		sr.hold()
		var first error
		for k := 0; k < 3; k++ {
			_, err := sw.Write([]byte("late-stream\n"))
			if err == nil {
				err = sw.Flush()
			}
			if k == 0 {
				first = err
			}
		}
		sr.put("stream", first)
		_ = sw.Close()
		return nil
	}))
	return s
}

// startPlain runs s.Start on its own goroutine and waits until it answers,
// retrying on a ring ENOMEM (the first server's rings are still held).
func startPlain(t *testing.T, cell stallCell, mk func() *celeris.Server, addr string) (*celeris.Server, <-chan error) {
	t.Helper()
	until := time.Now().Add(30 * time.Second)
	for {
		s := mk()
		done := make(chan error, 1)
		go func() { done <- s.Start() }()
		err := waitDrainOrderReady(addr, done)
		if err == nil {
			return s, done
		}
		if isRingENOMEM(err) && time.Now().Before(until) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		t.Fatalf("%s: server did not start on %s: %v", cell.name, addr, err)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := ln.Addr().String()
	_ = ln.Close()
	return a
}

// hoClient is a keep-alive connection that checks every answer is /ping's.
type hoClient struct {
	c  net.Conn
	br *bufio.Reader
}

func (k *hoClient) roundTrip(to time.Duration) bool {
	_ = k.c.SetDeadline(time.Now().Add(to))
	if _, err := k.c.Write([]byte("GET /ping HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		return false
	}
	resp, err := http.ReadResponse(k.br, nil)
	if err != nil {
		return false
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode == 200 && string(b) == "ok"
}

func dialClient(addr string) *hoClient {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		return nil
	}
	return &hoClient{c: c, br: bufio.NewReader(c)}
}

// dialServed dials up to n connections and keeps those the right server
// answers within to (a connection the other server's listener took may hang or
// be reset).
func dialServed(addr string, n int, to time.Duration) []*hoClient {
	var out []*hoClient
	for range n {
		k := dialClient(addr)
		if k == nil {
			continue
		}
		if k.roundTrip(to) {
			out = append(out, k)
		} else {
			_ = k.c.Close()
		}
	}
	return out
}

// broken counts the clients whose next round trip fails.
func broken(ks []*hoClient) int {
	n := 0
	for _, k := range ks {
		if !k.roundTrip(2 * time.Second) {
			n++
		}
	}
	return n
}

func closeAll(ks []*hoClient) {
	for _, k := range ks {
		_ = k.c.Close()
	}
}

// enteredQuiet waits until no handler of any route has entered for quiet (at
// most limit), and returns. fillHandlers dials again when a handler has not
// entered within 15 ms, so a request it sent earlier may still be on its way
// to a handler when it returns; this lets that request enter before the count
// is taken.
func enteredQuiet(sr *stuckRoutes, quiet, limit time.Duration) {
	sum := func() (n int64) {
		for _, r := range stuckRouteNames {
			n += sr.entered[r].Load()
		}
		return n
	}
	end := time.Now().Add(limit)
	last, since := sum(), time.Now()
	for time.Now().Before(end) && time.Since(since) < quiet {
		time.Sleep(10 * time.Millisecond)
		if n := sum(); n != last {
			last, since = n, time.Now()
		}
	}
}

// fillHandlers sends requests, on fresh connections, until want handlers of
// route are running, and returns the connections (the callers of the stuck
// requests). A request that a busy loop has not read yet is not counted.
func fillHandlers(t *testing.T, addr, route string, sr *stuckRoutes, want int) []net.Conn {
	t.Helper()
	var conns []net.Conn
	deadline := time.Now().Add(10 * time.Second)
	for sr.entered[route].Load() < int64(want) && time.Now().Before(deadline) && len(conns) < 400 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write([]byte("GET /hang/" + route + " HTTP/1.1\r\nHost: x\r\n\r\n"))
		conns = append(conns, c)
		time.Sleep(15 * time.Millisecond)
	}
	return conns
}

// workersOf returns the number of workers of s's engine, once the engine has
// published it. startPlain returns on the first 200 of /ping, and an io_uring
// worker answers it before Listen has assigned e.workers and stored the
// address (it waits for every ring, then does its start-up reports, then
// assigns the workers, then the address), so Metrics.Workers read at that
// moment is 0 although the engine runs its full count (celeris#578 documents
// the gap). The address is stored after the workers, so a non-nil Addr means
// the count is final. It waits for both, at most 5 s, and fails the test
// when the engine has published no worker by then: 0 is never a memlock cap
// (the engine keeps at least one worker).
func workersOf(t *testing.T, s *celeris.Server) int {
	t.Helper()
	end := time.Now().Add(5 * time.Second)
	for {
		published := s.Addr() != nil
		n := 0
		if ei := s.EngineInfo(); ei != nil {
			n = ei.Metrics.Workers
		}
		if published && n > 0 {
			return n
		}
		if !time.Now().Before(end) {
			t.Fatalf("the engine published no workers (address published: %v, %d workers) 5 s after /ping answered", published, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestShutdownTimeoutAbandonLeavesTheNextServerAlone: server 1 has idle
// connections on workers that shut down at the cancel (their descriptors are
// closed, and their numbers reissued to server 2's connections) and handlers
// that hold; server 2 is bound to the same address. Server 1's abandon, and a
// second Shutdown call after it, cut none of server 2's connections.
//
//   - second-shutdown: server 1 is stopped by Shutdown, server 2 started after
//     it, and Shutdown is called again, as a deferred Shutdown does.
//   - blue-green: server 2 is bound before server 1's Shutdown begins, and its
//     connections are made while server 1's workers shut down. Both servers
//     set Config.ReusePort, as a restart that shares the address on purpose
//     does; without it server 2 is refused while server 1 listens.
func TestShutdownTimeoutAbandonLeavesTheNextServerAlone(t *testing.T) {
	file := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(file, make([]byte, 300<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cell := range handoverCells {
		for _, mode := range []string{"second-shutdown", "blue-green"} {
			t.Run(cell.name+"/"+mode, func(t *testing.T) {
				addr := freeAddr(t)
				sr := newStuckRoutes()
				t.Cleanup(sr.let)
				// Only blue-green starts server 2 while server 1 listens.
				reuse := mode == "blue-green"
				s1, d1 := startPlain(t, cell, func() *celeris.Server { return newStuckServer(cell, addr, 6, 500*time.Millisecond, sr, file, reuse) }, addr)
				workers := workersOf(t, s1)
				idle := dialServed(addr, 150, 2*time.Second)
				// A known number of handlers inside before the deadline: one per
				// route, as many as leave a worker free.
				var stuck []net.Conn
				var routes []string
				for _, route := range stuckRouteNames {
					if cell.async || len(routes) < workers-2 {
						stuck = append(stuck, fillHandlers(t, addr, route, sr, 1)...)
						routes = append(routes, route)
					}
				}
				t.Logf("%s/%s: %d workers, %d idle connections, handlers wanted on %v", cell.name, mode, workers, len(idle), routes)
				for _, route := range routes {
					if got := sr.entered[route].Load(); got < 1 {
						t.Fatalf("route %s: no handler inside before the deadline (%d workers)", route, workers)
					}
				}
				mk2 := func() *celeris.Server {
					s2 := celeris.New(celeris.Config{Engine: cell.eng, Addr: addr, ShutdownTimeout: 5 * time.Second, ReusePort: reuse})
					s2.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
					return s2
				}
				var s2clients []*hoClient
				var stop2 func()
				start2 := func() {
					s2, d2 := startPlain(t, cell, mk2, addr)
					stop2 = func() {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						_ = s2.Shutdown(ctx)
						<-d2
					}
				}
				switch mode {
				case "second-shutdown":
					ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
					_ = s1.Shutdown(ctx)
					cancel()
					<-d1
					closeAll(idle)
					start2()
					s2clients = dialServed(addr, 300, 2*time.Second)
					if n := broken(s2clients); n > 0 {
						t.Fatalf("%d of %d server 2 connections failed before the second Shutdown", n, len(s2clients))
					}
					ctx2, cancel2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
					_ = s1.Shutdown(ctx2)
					cancel2()
				case "blue-green":
					start2()
					sd := make(chan error, 1)
					go func() {
						ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
						defer cancel()
						sd <- s1.Shutdown(ctx)
					}()
					time.Sleep(300 * time.Millisecond) // server 1's idle workers have shut down
					closeAll(idle)
					s2clients = dialServed(addr, 150, 300*time.Millisecond)
					if n := broken(s2clients); n > 0 {
						t.Fatalf("%d of %d server 2 connections failed before server 1's deadline", n, len(s2clients))
					}
					<-sd // server 1's deadline: its abandon runs
					<-d1
				}
				time.Sleep(100 * time.Millisecond)
				cut := broken(s2clients)
				t.Logf("%s/%s: %d server 2 connections, %d cut after server 1's abandon", cell.name, mode, len(s2clients), cut)
				if cut > 0 {
					t.Errorf("server 1's abandon cut %d of %d connections of server 2", cut, len(s2clients))
				}
				if len(s2clients) == 0 {
					t.Error("server 2 served no connection")
				}
				closeAll(s2clients)
				sr.let()
				for _, c := range stuck {
					_ = c.Close()
				}
				stop2()
			})
		}
	}
}

// TestShutdownTimeoutBlueGreenStress hands one address over many times (30 per
// engine, 100 with CELERIS_HANDOVER_ROUNDS=100) in one process: each server is replaced by the next, which is bound before the
// old one's Shutdown, while the old one has idle connections (their numbers
// are reissued to the new one's) and a handler that holds past its deadline.
// Several clients of the new server are checked before, at and after the old
// one's deadline. None is cut. Every server sets Config.ReusePort: each one
// shares the address with the server it replaces, and then with the server
// that replaces it.
func TestShutdownTimeoutBlueGreenStress(t *testing.T) {
	file := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(file, make([]byte, 20<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	// 30 hand-overs per engine keep this test inside the shared budget of the
	// package's CI steps (about 25 s under -race for the three engines);
	// CELERIS_HANDOVER_ROUNDS=100 runs the hundred of the release check.
	rounds := 30
	if v, err := strconv.Atoi(os.Getenv("CELERIS_HANDOVER_ROUNDS")); err == nil && v > 0 {
		rounds = v
	}
	if testing.Short() {
		rounds = 10
	}
	for _, cell := range []stallCell{handoverCells[0], handoverCells[2], handoverCells[4]} {
		t.Run(cell.name, func(t *testing.T) {
			addr := freeAddr(t)
			var curSR *stuckRoutes
			mk := func(sr *stuckRoutes) func() *celeris.Server {
				return func() *celeris.Server { return newStuckServer(cell, addr, 4, 150*time.Millisecond, sr, file, true) }
			}
			curSR = newStuckRoutes()
			cur, curDone := startPlain(t, cell, mk(curSR), addr)
			cutTotal, checked := 0, 0
			for round := range rounds {
				idle := dialServed(addr, 30, time.Second)
				stuck := fillHandlers(t, addr, "str", curSR, 1)
				if curSR.entered["str"].Load() < 1 {
					t.Fatalf("round %d: no handler entered", round)
				}
				nextSR := newStuckRoutes()
				next, nextDone := startPlain(t, cell, mk(nextSR), addr)
				sd := make(chan error, 1)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
					defer cancel()
					sd <- cur.Shutdown(ctx)
				}()
				time.Sleep(60 * time.Millisecond)
				closeAll(idle)
				clients := dialServed(addr, 12, 200*time.Millisecond)
				<-sd
				<-curDone
				time.Sleep(30 * time.Millisecond)
				cut := broken(clients)
				checked += len(clients)
				cutTotal += cut
				if cut > 0 {
					t.Errorf("round %d: %d of %d connections of the new server cut at the old server's deadline", round, cut, len(clients))
				}
				closeAll(clients)
				curSR.let()
				for _, c := range stuck {
					_ = c.Close()
				}
				cur, curDone, curSR = next, nextDone, nextSR
			}
			t.Logf("%s: %d hand-overs, %d connections of the new servers checked, %d cut", cell.name, rounds, checked, cutTotal)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = cur.Shutdown(ctx)
			<-curDone
		})
	}
}

// TestShutdownTimeoutLateWriteRoutes puts a known number of requests into
// handlers of each route kind before the deadline, inline and async, releases
// them after the Start call has returned, and reports what each late write
// returned. A buffered response returns nil (the engine finds the connection
// shut down when the handler returns); no late byte reaches the caller of a
// stuck request. The handlers are counted as they entered (sr.entered), not
// as the test asked for them. The count "inside" is taken before Shutdown is
// called (there is no deadline yet), once sr.entered has stayed unchanged for
// 100 ms. fillHandlers dials again when a handler has not entered within
// 15 ms, so a request sent before the count can still enter after it, before
// the deadline: the late write results of a route must be at least inside,
// and every handler that entered reports one. The count of handlers that
// entered by the time Start returned is logged, not asserted: a handler a
// worker had already read may still run after the return, with its writes
// refused (Abandon in internal/engine/iouring/engine.go), and the log shows
// whether that happened. What must never happen is a late byte at a caller
// of any request the test sent, counted or not: that check is exact. The
// file's body starts with a late- marker, so a file
// response that reaches its caller is seen. A cell with no handler inside did
// not exercise the case and fails.
func TestShutdownTimeoutLateWriteRoutes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(file, append([]byte("late-file\n"), make([]byte, 300<<10)...), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cell := range handoverCells {
		t.Run(cell.name, func(t *testing.T) {
			addr := freeAddr(t)
			sr := newStuckRoutes()
			t.Cleanup(sr.let)
			s, done := startPlain(t, cell, func() *celeris.Server { return newStuckServer(cell, addr, 6, 400*time.Millisecond, sr, file, false) }, addr)
			workers := workersOf(t, s)
			// An inline cell holds one worker per route and leaves two free, so
			// it needs at least three. io_uring gets fewer where RLIMIT_MEMLOCK
			// funds fewer rings (one at a runner's 8 MiB): workersOf has waited
			// for the engine to publish its count, so a count under 3 here is
			// the engine's own. The cell then skips, and the step "celeris#1573
			// late writes with io_uring's workers" runs it with memlock raised
			// and CELERIS_REQUIRE_IOURING_WORKERS=1, where it may not skip.
			if !cell.async && workers < 3 {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = s.Shutdown(ctx)
				cancel()
				<-done
				if (cell.eng == celeris.IOUring || cell.eng == celeris.Adaptive) && os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") != "1" {
					t.Skipf("%s: the engine published %d worker(s) (fewer than the 3 the inline cell needs; RLIMIT_MEMLOCK funds fewer rings when the engine logs \"capped by RLIMIT_MEMLOCK\"): the step \"celeris#1573 late writes with io_uring's workers\" runs it with memlock raised", cell.name, workers)
				}
				t.Fatalf("not exercised: %d workers, the inline cell needs 3", workers)
			}
			var stuck []net.Conn
			wantPer := map[string]int{}
			used := 0
			for _, route := range stuckRouteNames {
				if cell.async || used < workers-2 {
					wantPer[route] = 1
					used++
					stuck = append(stuck, fillHandlers(t, addr, route, sr, 1)...)
				}
			}
			enteredQuiet(sr, 100*time.Millisecond, 5*time.Second)
			inside := map[string]int{}
			total := 0
			for route, w := range wantPer {
				got := int(sr.entered[route].Load())
				if got < w {
					t.Fatalf("route %s: %d handlers inside, wanted %d (%d workers)", route, got, w, workers)
				}
				inside[route] = got
				total += got
			}
			if total == 0 {
				t.Fatalf("not exercised: 0 handlers inside before the deadline (%d workers)", workers)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
			defer cancel()
			begin := time.Now()
			_ = s.Shutdown(ctx)
			<-done
			if took := time.Since(begin); took > 3*time.Second {
				t.Errorf("returned after %v", took)
			}
			atReturn := map[string]int64{}
			for _, route := range stuckRouteNames {
				atReturn[route] = sr.entered[route].Load()
			}
			sr.let()
			var foreign int
			for _, c := range stuck {
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				b, _ := io.ReadAll(c)
				if strings.Contains(string(b), "late-") {
					foreign++
				}
				_ = c.Close()
			}
			// Poll for every late write of every handler that entered (entered is
			// read inside the loop, as a handler may still enter after the
			// release): a handler that never reports is a failure.
			until := time.Now().Add(10 * time.Second)
			reported := false
			for time.Now().Before(until) {
				sr.mu.Lock()
				all := true
				for _, route := range stuckRouteNames {
					if int64(len(sr.late[route])) < sr.entered[route].Load() {
						all = false
					}
				}
				sr.mu.Unlock()
				if all {
					reported = true
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			sr.mu.Lock()
			defer sr.mu.Unlock()
			for _, route := range stuckRouteNames {
				t.Logf("%s: route %s: %d handlers inside before Shutdown, %d entered when Start returned, %d entered in all, late write results %v", cell.name, route, inside[route], atReturn[route], sr.entered[route].Load(), sr.late[route])
			}
			for _, route := range stuckRouteNames {
				if entered := sr.entered[route].Load(); !reported && int64(len(sr.late[route])) < entered {
					t.Errorf("route %s: %d handlers entered, %d late write results after 10 s", route, entered, len(sr.late[route]))
				}
			}
			for route, n := range inside {
				got := sr.late[route]
				if len(got) < n {
					t.Errorf("route %s: %d late write results, want at least %d (the handlers inside before Shutdown)", route, len(got), n)
					continue
				}
				// Fixed results: nil for a buffered response, c.File (sendfile
				// included) and a StreamWriter write on an inline route. An
				// async StreamWriter write may return an error and may return
				// nil: logged only.
				if route == "stream" && cell.async {
					continue
				}
				for _, v := range got {
					if v != "nil" {
						t.Errorf("route %s: a late write returned %q, want nil", route, v)
					}
				}
			}
			if foreign > 0 {
				t.Errorf("%d stuck requests received late bytes", foreign)
			}
		})
	}
}

// TestShutdownTimeoutBlockingHook: a hook that ignores its context holds the
// Start call until it returns, and nothing is left behind afterwards.
func TestShutdownTimeoutBlockingHook(t *testing.T) {
	const hookTime = 700 * time.Millisecond
	cells := append([]stallCell{stallCells[0]}, handoverCells[0], handoverCells[2], handoverCells[4])
	for _, cell := range cells {
		t.Run(cell.name, func(t *testing.T) {
			warm := startStall(t, cell, stallHold, func(s *celeris.Server, ctx context.Context) error { return s.StartWithContext(ctx) })
			warm.cancel()
			_ = warm.waitReturn()
			warm.releaseHandler()
			time.Sleep(300 * time.Millisecond)
			base := runtime.NumGoroutine()

			var hookRuns atomic.Int32
			var hookEnd atomic.Int64
			r := startStallWith(t, cell, 300*time.Millisecond, stallHold, func(s *celeris.Server, ctx context.Context) error {
				s.OnShutdown(func(context.Context) {
					hookRuns.Add(1)
					time.Sleep(hookTime)
					hookEnd.Store(time.Now().UnixNano())
				})
				return s.StartWithContext(ctx)
			})
			res := r.hang()
			begin := time.Now()
			r.cancel()
			if err := r.waitReturn(); err != nil {
				t.Errorf("Start returned %v", err)
			}
			took := time.Since(begin)
			t.Logf("%s: Start returned %v after the cancel (deadline 300ms, hook %v)", cell.name, took.Round(10*time.Millisecond), hookTime)
			if took < 300*time.Millisecond+hookTime-50*time.Millisecond {
				t.Errorf("Start returned after %v, before the hook (%v after the deadline) had finished", took, hookTime)
			}
			if took > 300*time.Millisecond+hookTime+time.Second {
				t.Errorf("Start returned after %v: it waited for something beyond the deadline and the hook (the handler holds for %v)", took, stallHold)
			}
			if r.returnedAt.Load() < hookEnd.Load() {
				t.Error("Start returned before the hook did")
			}
			if hookRuns.Load() != 1 {
				t.Errorf("the hook ran %d times", hookRuns.Load())
			}
			r.releaseHandler()
			<-r.handlerEnd
			<-res
			deadline := time.Now().Add(15 * time.Second)
			var gs int
			for {
				gs = runtime.NumGoroutine()
				if gs <= base+1 || time.Now().After(deadline) {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Logf("%s: goroutines %d -> %d", cell.name, base, gs)
			if gs > base+1 {
				t.Errorf("goroutines did not return to the baseline: %d, was %d", gs, base)
			}
		})
	}
}

// TestShutdownTimeoutHTTP2PoolStream: a stream on the shared HTTP/2 worker pool
// (an async route over h2c) outlives the deadline. The engine's loop does not
// wait for it, and closes the connection at the end of the drain, so the
// descriptor is not kept for the handler as an HTTP/1 handler's is. What keeps
// the handler's late write from reaching anything is that it never writes to a
// descriptor: it queues frame bytes on the connection's HTTP/2 write queue,
// which only the engine's loop drains (epoll's drainH2Writes, io_uring's write
// hook), and the loop is gone. The case runs a second server on the same
// address while the stream runs, whose connections take the numbers the first
// server's loops closed, releases the handler, and checks that the h2c client
// never gets the late body and that none of the second server's connections is
// cut or answered wrongly.
func TestShutdownTimeoutHTTP2PoolStream(t *testing.T) {
	file := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(file, make([]byte, 20<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cell := range []stallCell{handoverCells[1], handoverCells[3], handoverCells[5]} {
		t.Run(cell.name, func(t *testing.T) {
			addr := freeAddr(t)
			sr := newStuckRoutes()
			t.Cleanup(sr.let)
			s1, d1 := startPlain(t, cell, func() *celeris.Server { return newStuckServer(cell, addr, 4, 500*time.Millisecond, sr, file, false) }, addr)
			type h2res struct {
				body string
				err  error
			}
			res := make(chan h2res, 1)
			go func() {
				resp, err := h2cDrainOrderClient().Get("http://" + addr + "/hang/str")
				if err != nil {
					res <- h2res{err: err}
					return
				}
				b, rerr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				res <- h2res{body: string(b), err: rerr}
			}()
			until := time.Now().Add(10 * time.Second)
			for sr.entered["str"].Load() < 1 && time.Now().Before(until) {
				time.Sleep(10 * time.Millisecond)
			}
			if sr.entered["str"].Load() < 1 {
				t.Fatal("the HTTP/2 stream never reached its handler")
			}
			begin := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			_ = s1.Shutdown(ctx)
			cancel()
			<-d1
			if took := time.Since(begin); took > 3*time.Second {
				t.Errorf("returned after %v", took)
			}
			mk2 := func() *celeris.Server {
				s2 := celeris.New(celeris.Config{Engine: cell.eng, Addr: addr, ShutdownTimeout: 5 * time.Second})
				s2.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
				return s2
			}
			s2, d2 := startPlain(t, cell, mk2, addr)
			clients := dialServed(addr, 200, 2*time.Second)
			if n := broken(clients); n > 0 {
				t.Fatalf("%d of %d server 2 connections failed before the handler was released", n, len(clients))
			}
			sr.let()
			until = time.Now().Add(10 * time.Second)
			for time.Now().Before(until) {
				sr.mu.Lock()
				n := len(sr.late["str"])
				sr.mu.Unlock()
				if n >= 1 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			sr.mu.Lock()
			late := append([]string(nil), sr.late["str"]...)
			sr.mu.Unlock()
			if len(late) != 1 {
				t.Fatalf("the late write never happened: %v", late)
			}
			time.Sleep(200 * time.Millisecond)
			got := <-res
			cut := broken(clients)
			t.Logf("%s: HTTP/2 pool stream: late write returned %v; h2c client got body %q err %v; server 2: %d connections, %d cut", cell.name, late, got.body, got.err, len(clients), cut)
			if got.err == nil && strings.Contains(got.body, "late-") {
				t.Errorf("the h2c client received the late body %q", got.body)
			}
			if cut > 0 {
				t.Errorf("%d of %d server 2 connections failed after the late write", cut, len(clients))
			}
			closeAll(clients)
			ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel2()
			_ = s2.Shutdown(ctx2)
			<-d2
		})
	}
}
