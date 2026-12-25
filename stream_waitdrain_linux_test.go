//go:build linux

package celeris

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/adaptive"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/probe"
)

// The native HTTP/1.1 rows of the StreamWriter.Unsent and WaitDrain table, on
// epoll, io_uring and Adaptive (which runs on epoll here): before Detach, after
// Detach from a goroutine, after Detach on the event loop, the ends of a wait
// (close, shutdown, stall, ctx, hijack), the both-ends-blocked case, an
// Adaptive switch in the middle of a stream, and 256 MiB and 1 GiB streams to a
// slow client. Run them with -race.

func wdNativeEngines() []EngineType { return []EngineType{Epoll, IOUring, Adaptive} }

// wdSkipUnlessIOUring skips a test that needs io_uring at the tier the engine's
// pause and send paths need (high, with provided buffers), with the message the
// base-tier job's tally looks for. Under CELERIS_REQUIRE_IOURING_WORKERS=1 it
// first retries for 10 s: the memlock of rings stopped moments ago is still charged.
func wdSkipUnlessIOUring(t *testing.T) {
	t.Helper()
	p := probe.Probe()
	usable := func() bool { return p.IOUringTier >= celerisengine.High && p.ProvidedBuffers }
	if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
		for dl := time.Now().Add(10 * time.Second); !usable() && time.Now().Before(dl); p = probe.Probe() {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !usable() {
		if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
			t.Fatalf("io_uring tier=%v kernel=%s: no usable io_uring -- CELERIS_REQUIRE_IOURING_WORKERS=1 forbids skipping", p.IOUringTier, p.KernelVersion)
		}
		t.Skipf("io_uring tier=%v kernel=%s: no usable io_uring (provided buffers %t)", p.IOUringTier, p.KernelVersion, p.ProvidedBuffers)
	}
}

// wdStartNative is wdStart for a native engine: an io_uring that cannot start
// here skips the test, or fails it under CELERIS_REQUIRE_IOURING_WORKERS=1.
func wdStartNative(t *testing.T, e EngineType, cfg Config, register func(*Server)) (string, *Server) {
	t.Helper()
	if e == IOUring {
		wdSkipUnlessIOUring(t)
	}
	cfg.Engine = e
	if cfg.Workers == 0 {
		cfg.Workers = 2
	}
	cfg.Addr = "127.0.0.1:0"
	s := New(cfg)
	register(s)
	failed := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := s.StartWithContext(ctx); err != nil {
			failed <- err
		}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the server did not stop")
		}
	})
	for range 1500 {
		select {
		case err := <-failed:
			if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" || e != IOUring {
				t.Fatalf("%v did not start: %v", e, err)
			}
			t.Skipf("%v did not start here: %v", e, err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), time.Second); err == nil {
				_ = c.Close()
				return a.String(), s
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%v: no listener", e)
	return "", nil
}

// wdStreamResult is what the writer of a paced stream saw.
type wdStreamResult struct {
	err       error
	sent      int64
	maxUnsent int
	waits     int
}

// wdRoute is how a streaming route is run: on the event loop (a route that is
// not Async) or on the dispatch goroutine (Async), and whether the writing is
// in a goroutine the handler starts or in the handler itself.
type wdRoute struct {
	name  string
	async bool
	goro  bool
}

var wdRoutes = []wdRoute{
	{"inline handler, writer goroutine", false, true},
	{"async handler, writer goroutine", true, true},
	{"async handler writes itself", true, false},
}

// wdFirstWait makes a paced client wait for the writer's first wait. The test
// asserts that the writer waited at least once, which needs Unsent above the
// high mark, which needs the client to be behind by more than the kernel's two
// socket queues plus the mark. A client paced by a sleep only gets there if it
// is slower than the writer, and on a loaded runner it is not (celeris#1542:
// 0 waits, the kernel absorbed 3 to 4.4 MiB). With this gate the client reads
// nothing until Unsent has passed the mark, so the writer's first wait does not
// depend on any rate. A nil *wdFirstWait gates nothing: every method is safe on
// nil, so the callers that do not use it are unchanged.
type wdFirstWait struct {
	ch      chan struct{}
	once    sync.Once
	crossed atomic.Bool
}

func newWdFirstWait() *wdFirstWait { return &wdFirstWait{ch: make(chan struct{})} }

// cross is called by the writer when Unsent is above the mark, before WaitDrain.
func (f *wdFirstWait) cross() {
	if f == nil {
		return
	}
	f.crossed.Store(true)
	f.once.Do(func() { close(f.ch) })
}

// end is called when the writer's loop ends: a client still held is let go, so
// that the stream's own result is what the test reports (not a timeout).
func (f *wdFirstWait) end() {
	if f == nil {
		return
	}
	f.once.Do(func() { close(f.ch) })
}

// await blocks the client until the writer crossed the mark or ended. It fails
// only when neither happened within d: the engine did not report the mark's
// worth of unsent bytes with a client that reads nothing, which is a product
// failure and not a pacing one.
func (f *wdFirstWait) await(d time.Duration, high int) error {
	if f == nil {
		return nil
	}
	select {
	case <-f.ch:
		if !f.crossed.Load() {
			return fmt.Errorf("the writer ended without ever having more than %d KiB unsent while the client was not reading (see the writer's error): the engine did not hold back the bytes the kernel refused (a product failure, not pacing)", high>>10)
		}
		return nil
	case <-time.After(d):
		return fmt.Errorf("the writer never had more than %d KiB unsent within %v although the client was not reading: the engine did not hold back the bytes the kernel refused (a product failure, not pacing)", high>>10, d)
	}
}

// wdFirstWaitTimeout bounds how long the client waits for the writer's first wait.
const wdFirstWaitTimeout = 30 * time.Second

// wdPaced is a handler that streams total bytes in chunks, and waits for the
// connection to drain to low whenever more than high is unsent.
func wdPaced(r wdRoute, total int64, chunk, high, low int, res chan<- wdStreamResult) HandlerFunc {
	return wdPacedTraced(r, total, chunk, high, low, res, nil, nil)
}

// wdPacedTraced is wdPaced that also records its writes into tr (nil records
// nothing) and tells fw (nil tells nothing) when it first finds more than high
// unsent, before it waits: what the handler does is the same.
func wdPacedTraced(r wdRoute, total int64, chunk, high, low int, res chan<- wdStreamResult, tr *wdTrace, fw *wdFirstWait) HandlerFunc {
	return func(c *Context) error {
		sw := c.StreamWriter()
		done := c.Detach()
		run := func() {
			var out wdStreamResult
			defer func() { done(); res <- out }()
			defer tr.writerDone()
			defer fw.end()
			buf := make([]byte, chunk)
			if out.err = sw.WriteHeader(200, nil); out.err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			for out.sent < total && out.err == nil {
				var n int
				if n, out.err = sw.Write(buf); out.err != nil {
					return
				}
				out.sent += int64(n)
				u := sw.Unsent()
				out.maxUnsent = max(out.maxUnsent, u)
				tr.written(out.sent, u)
				if u > high {
					fw.cross()
					out.waits++
					waitStart := time.Now()
					out.err = sw.WaitDrain(ctx, low)
					tr.waited(time.Since(waitStart))
					if out.err != nil {
						return
					}
				}
			}
			tr.writerDone()
			out.err = sw.Close()
		}
		if r.goro {
			go run()
		} else {
			run()
		}
		return nil
	}
}

// wdSlowGet reads the body at about 256 KiB per pause and returns its size.
func wdSlowGet(url string, perPause int, pause time.Duration) (int64, error) {
	return wdSlowGetTraced(url, perPause, pause, nil, nil, 0)
}

// wdSlowGetTraced is wdSlowGet that also records its reads into tr and looks at
// the connection's sockets at the marks of tr (nil records nothing), and that
// reads nothing of the body until fw says the writer passed the mark high (nil
// waits for nothing): the request and the reads are the same.
func wdSlowGetTraced(url string, perPause int, pause time.Duration, tr *wdTrace, fw *wdFirstWait, high int) (int64, error) {
	tp := &http.Transport{DisableKeepAlives: true}
	var conn atomic.Pointer[net.Conn]
	if tr != nil {
		var d net.Dialer
		tp.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := d.DialContext(ctx, network, addr)
			if err == nil {
				conn.Store(&c)
			}
			return c, err
		}
	}
	defer tr.clientDone()
	cl := &http.Client{Timeout: 180 * time.Second, Transport: tp}
	resp, err := cl.Get(url)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := fw.await(wdFirstWaitTimeout, high); err != nil {
		return 0, err
	}
	buf := make([]byte, perPause)
	var got int64
	for {
		n, err := resp.Body.Read(buf)
		got += int64(n)
		tr.clientRead(got)
		if tr.sockDue(got) {
			if c := conn.Load(); c != nil {
				look := wdSockLook(*c, got)
				i := tr.sockSampled(look)
				if look.err == "" {
					// The read of /proc/net/tcp is not made on this goroutine: the
					// client's pace is what the test measures.
					go func() { tr.sockQueues(i, wdTCPQueues(look.srvPort, look.cliPort)) }()
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return got, nil
			}
			return got, err
		}
		time.Sleep(pause)
	}
}

// wdSockLook reads the client socket's SO_SNDBUF and SO_RCVBUF and the ports of
// the pair. Nothing in it waits: getsockopt on a socket that is not blocked on;
// a failure is returned as text.
func wdSockLook(c net.Conn, got int64) wdSockSample {
	s := wdSockSample{got: got, snd: -1, rcv: -1}
	sc, ok := c.(syscall.Conn)
	if !ok {
		s.err = fmt.Sprintf("conn %T has no raw socket", c)
		return s
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		s.err = "SyscallConn: " + err.Error()
		return s
	}
	var e1, e2 error
	if err := rc.Control(func(fd uintptr) {
		s.snd, e1 = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF)
		s.rcv, e2 = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
	}); err != nil {
		s.err = "Control: " + err.Error()
		return s
	}
	if e1 != nil || e2 != nil {
		s.err = fmt.Sprintf("getsockopt: SO_SNDBUF %v, SO_RCVBUF %v", e1, e2)
		return s
	}
	la, _ := c.LocalAddr().(*net.TCPAddr)
	ra, _ := c.RemoteAddr().(*net.TCPAddr)
	if la == nil || ra == nil {
		s.err = "the addresses of the conn are not TCP"
		return s
	}
	s.srvPort, s.cliPort = ra.Port, la.Port
	return s
}

// wdTCPQueues is the kernel's send and receive queues of both ends of the pair
// (a read of /proc/net/tcp, at most 4 MiB of it).
func wdTCPQueues(serverPort, clientPort int) string {
	return wdParseTCPQueues(wdReadProc("/proc/net/tcp", 4<<20), serverPort, clientPort)
}

// wdReadProc reads at most limit bytes of a /proc file; an error is the text.
func wdReadProc(path string, limit int64) string {
	f, err := os.Open(path)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return string(b)
}

// wdKernelSettings is the part of a failure report that is the same for every
// connection: the kernel's TCP buffer limits and the load.
func wdKernelSettings() string {
	var b strings.Builder
	for _, p := range []string{
		"/proc/sys/net/ipv4/tcp_wmem", "/proc/sys/net/ipv4/tcp_rmem",
		"/proc/sys/net/core/wmem_max", "/proc/sys/net/core/rmem_max", "/proc/loadavg",
	} {
		fmt.Fprintf(&b, "  %s: %s\n", p, strings.TrimSpace(wdReadProc(p, 4<<10)))
	}
	fmt.Fprintf(&b, "  GOMAXPROCS %d, NumCPU %d\n", runtime.GOMAXPROCS(0), runtime.NumCPU())
	return b.String()
}

// wdReportOnFailure registers, on t, the printing of tr's report when t has
// failed by the time its cleanups run (for whatever reason); a test that
// passes prints nothing.
func wdReportOnFailure(t *testing.T, name string, tr *wdTrace) {
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(tr.report(name, wdKernelSettings()))
		}
	})
}

// wdHold dials, sends a GET for path and returns the connection, which the
// test never reads from until it chooses to.
func wdHold(t *testing.T, addr, path string) net.Conn {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	if _, err := fmt.Fprintf(nc, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path); err != nil {
		t.Fatal(err)
	}
	return nc
}

// wdForEachEngine runs fn on each native engine as a subtest.
func wdForEachEngine(t *testing.T, fn func(t *testing.T, e EngineType)) {
	for _, e := range wdNativeEngines() {
		t.Run(e.String(), func(t *testing.T) { fn(t, e) })
	}
}

func wdWait[T any](t *testing.T, ch <-chan T, d time.Duration, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		t.Fatalf("%s: nothing within %v", what, d)
		panic("unreachable")
	}
}

// Row: before Detach. Nothing is sent while the handler runs, so Unsent is what
// the handler has staged and WaitDrain, which could not make progress, returns
// ErrWaitBeforeDetach at once, on the event loop and on a dispatch goroutine.
func TestWaitDrainNativeBeforeDetach(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%v", async), func(t *testing.T) {
			wdForEachEngine(t, func(t *testing.T, e EngineType) {
				got := make(chan wdProbe, 1)
				addr, _ := wdStartNative(t, e, Config{}, func(s *Server) {
					rt := s.GET("/x", func(c *Context) error {
						sw := c.StreamWriter()
						if err := sw.WriteHeader(200, nil); err != nil {
							return err
						}
						if _, err := sw.Write(make([]byte, 1<<20)); err != nil {
							return err
						}
						got <- wdProbeOf(context.Background(), sw)
						return sw.Close()
					})
					if async {
						rt.Async()
					}
				})
				n, err := wdSlowGet("http://"+addr+"/x", 1<<20, 0)
				if err != nil || n != 1<<20 {
					t.Fatalf("body %d bytes, err %v", n, err)
				}
				p := wdWait(t, got, 5*time.Second, "probe")
				if p.unsent < 1<<20 {
					t.Errorf("Unsent before Detach = %d, want at least the 1 MiB staged", p.unsent)
				}
				if !errors.Is(p.err, ErrWaitBeforeDetach) || p.elapsed > 200*time.Millisecond {
					t.Errorf("WaitDrain before Detach = %v after %v, want ErrWaitBeforeDetach at once", p.err, p.elapsed)
				}
			})
		})
	}
}

// Row: after Detach, from a goroutine. The stream of a writer that waits is
// complete and its unsent bytes stay bounded, on every route shape.
func TestWaitDrainNativeAfterDetach(t *testing.T) {
	const total, chunk, high, low = 48 << 20, 64 << 10, 4 << 20, 512 << 10
	for _, r := range wdRoutes {
		t.Run(r.name, func(t *testing.T) {
			wdForEachEngine(t, func(t *testing.T, e EngineType) {
				res := make(chan wdStreamResult, 1)
				fw := newWdFirstWait() // the client reads after the writer's first wait
				addr, _ := wdStartNative(t, e, Config{}, func(s *Server) {
					rt := s.GET("/x", wdPacedTraced(r, total, chunk, high, low, res, nil, fw))
					if r.async {
						rt.Async()
					}
				})
				got, err := wdSlowGetTraced("http://"+addr+"/x", 256<<10, 4*time.Millisecond, nil, fw, high)
				out := wdWait(t, res, 30*time.Second, "writer result")
				if err != nil || got != total || out.err != nil {
					t.Fatalf("client got %d of %d (err %v), writer err %v", got, int64(total), err, out.err)
				}
				if out.waits == 0 {
					t.Errorf("the writer never had more than %d unsent: the client was not slower than the handler", high)
				}
				if bound := high + chunk + 4096; out.maxUnsent > bound {
					t.Errorf("unsent reached %d, want at most %d (high mark plus one chunk)", out.maxUnsent, bound)
				}
				t.Logf("%v: %d waits, max unsent %d KiB", e, out.waits, out.maxUnsent>>10)
			})
		})
	}
}

// Row: after Detach, on the event loop. A handler that is not Async runs on the
// loop's thread: Unsent is a read and is answered, WaitDrain returns
// ErrWaitOnLoop at once whether or not anything is unsent, and the loop is
// not held: another request on the same server is served meanwhile.
func TestWaitDrainNativeOnEventLoop(t *testing.T) {
	wdForEachEngine(t, func(t *testing.T, e EngineType) {
		type seen struct {
			empty  wdProbe // nothing written yet
			loaded wdProbe // 4 MiB written, client not reading
		}
		got := make(chan seen, 1)
		addr, _ := wdStartNative(t, e, Config{Workers: 2}, func(s *Server) {
			s.GET("/ping", func(c *Context) error { return c.String(200, "pong") })
			s.GET("/x", func(c *Context) error {
				sw := c.StreamWriter()
				done := c.Detach()
				defer done()
				var out seen
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				out.empty = wdProbeOf(ctx, sw)
				if err := sw.WriteHeader(200, nil); err != nil {
					return err
				}
				if _, err := sw.Write(make([]byte, 4<<20)); err != nil {
					return err
				}
				out.loaded = wdProbeOf(ctx, sw)
				got <- out
				return nil
			})
		})
		nc := wdHold(t, addr, "/x")
		out := wdWait(t, got, 10*time.Second, "inline handler")
		for name, p := range map[string]wdProbe{"nothing unsent": out.empty, "4 MiB unsent": out.loaded} {
			if !errors.Is(p.err, ErrWaitOnLoop) || p.elapsed > 200*time.Millisecond {
				t.Errorf("%s: WaitDrain on the loop = %v after %v, want ErrWaitOnLoop at once", name, p.err, p.elapsed)
			}
		}
		if out.loaded.unsent <= 0 {
			t.Errorf("Unsent on the loop = %d, want a figure for the 4 MiB written", out.loaded.unsent)
		}
		start := time.Now()
		resp, err := (&http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + addr + "/ping")
		if err != nil {
			t.Fatalf("a second request while the first handler ran: %v", err)
		}
		_ = resp.Body.Close()
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("a second request took %v: the loop was held", d)
		}
		_ = nc
	})
}

// A goroutine that an inline handler starts is not on the loop: it waits, and
// is not refused as if it were (the thread check is exact, not "was started by
// a handler on the loop").
func TestWaitDrainNativeGoroutineOfInlineHandlerWaits(t *testing.T) {
	wdForEachEngine(t, func(t *testing.T, e EngineType) {
		res := make(chan wdStreamResult, 1)
		addr, _ := wdStartNative(t, e, Config{Workers: 2}, func(s *Server) {
			s.GET("/x", wdPaced(wdRoute{goro: true}, 24<<20, 64<<10, 1<<20, 256<<10, res)) // not Async: the handler runs on the loop
		})
		got, err := wdSlowGet("http://"+addr+"/x", 256<<10, 2*time.Millisecond)
		out := wdWait(t, res, 30*time.Second, "writer")
		if err != nil || got != 24<<20 || out.err != nil {
			t.Fatalf("got %d (err %v), writer err %v", got, err, out.err)
		}
	})
}

// wdStallRig is a detached stream that writes until its client's buffers are
// full and then waits, with the ctx and the server's WriteTimeout of the arm.
type wdStall struct {
	err     error
	started chan struct{} // closed when the writer first waits
	waitFor time.Duration // how long the wait lasted
}

func wdStallHandler(ctxFor func() (context.Context, context.CancelFunc), res chan<- wdStall) HandlerFunc {
	return func(c *Context) error {
		sw := c.StreamWriter()
		done := c.Detach()
		go func() {
			out := wdStall{started: make(chan struct{})}
			defer func() { done(); res <- out }()
			if out.err = sw.WriteHeader(200, nil); out.err != nil {
				return
			}
			ctx, cancel := ctxFor()
			defer cancel()
			buf := make([]byte, 64<<10)
			for {
				if _, out.err = sw.Write(buf); out.err != nil {
					return
				}
				if sw.Unsent() > 2<<20 {
					close(out.started)
					start := time.Now()
					out.err = sw.WaitDrain(ctx, 256<<10)
					out.waitFor = time.Since(start)
					return
				}
			}
		}()
		return nil
	}
}

func wdBackground() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

// wdBareBackground is context.Background() itself: its Done channel is nil, the
// path of a wait that has nothing to register with.
func wdBareBackground() (context.Context, context.CancelFunc) {
	return context.Background(), func() {}
}

// Ends of a wait: the peer closes, or resets. With WriteTimeout off and no
// deadline the wait holds as long as the peer stays connected, which is
// documented, and ends with the connection. Both a ctx that can be cancelled and
// the bare context.Background() (a nil Done channel) are tried.
func TestWaitDrainNativePeerCloses(t *testing.T) {
	ctxs := []struct {
		name string
		mk   func() (context.Context, context.CancelFunc)
	}{{"cancellable ctx", wdBackground}, {"bare Background", wdBareBackground}}
	for _, c := range ctxs {
		for _, rst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rst=%v", c.name, rst), func(t *testing.T) {
				wdForEachEngine(t, func(t *testing.T, e EngineType) {
					res := make(chan wdStall, 1)
					addr, _ := wdStartNative(t, e, Config{WriteTimeout: -1}, func(s *Server) {
						s.GET("/x", wdStallHandler(c.mk, res)).Async()
					})
					nc := wdHold(t, addr, "/x")
					select {
					case out := <-res:
						t.Fatalf("WaitDrain returned (%v) while the peer was connected, WriteTimeout is off and ctx has no deadline", out.err)
					case <-time.After(1500 * time.Millisecond): // holds: that is the documented behavior without a deadline
					}
					if rst {
						_ = nc.(*net.TCPConn).SetLinger(0)
					}
					_ = nc.Close()
					out := wdWait(t, res, 15*time.Second, "the wait after the peer closed")
					if !errors.Is(out.err, net.ErrClosed) {
						t.Errorf("WaitDrain after the peer closed = %v, want an error wrapping net.ErrClosed", out.err)
					}
				})
			})
		}
	}
}

// Ends of a wait: the server shuts down. Shutdown waits for the detached
// request, which has no close function and has not called done, until its
// budget (celeris#1801); then the connection is closed, the waiter returns and
// the server stops.
func TestWaitDrainNativeShutdown(t *testing.T) {
	wdForEachEngine(t, func(t *testing.T, e EngineType) {
		res := make(chan wdStall, 1)
		addr, s := wdStartNative(t, e, Config{WriteTimeout: -1}, func(s *Server) {
			s.GET("/x", wdStallHandler(wdBackground, res)).Async()
		})
		wdHold(t, addr, "/x")
		time.Sleep(500 * time.Millisecond)
		const budget = 2 * time.Second
		sctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		began := time.Now()
		go func() { _ = s.Shutdown(sctx) }()
		out := wdWait(t, res, 20*time.Second, "the wait after Shutdown")
		if !errors.Is(out.err, net.ErrClosed) {
			t.Errorf("WaitDrain at Shutdown = %v, want an error wrapping net.ErrClosed", out.err)
		}
		if took := time.Since(began); took < budget-100*time.Millisecond {
			t.Errorf("WaitDrain ended %v into a Shutdown with a budget of %v: the request was not waited for", took, budget)
		} else if took > budget+time.Second {
			t.Errorf("WaitDrain ended %v into a Shutdown with a budget of %v: past the deadline", took, budget)
		}
	})
}

// Ends of a wait: a peer that stays connected and reads nothing, with the
// server's WriteTimeout on and ctx without a deadline. The stall sweep closes
// the connection and the close ends the wait.
func TestWaitDrainNativeStallEndsByWriteTimeout(t *testing.T) {
	wdForEachEngine(t, func(t *testing.T, e EngineType) {
		res := make(chan wdStall, 1)
		addr, _ := wdStartNative(t, e, Config{WriteTimeout: 2 * time.Second}, func(s *Server) {
			s.GET("/x", wdStallHandler(wdBackground, res)).Async()
		})
		wdHold(t, addr, "/x")
		out := wdWait(t, res, 30*time.Second, "the wait of a stalled peer")
		if !errors.Is(out.err, net.ErrClosed) {
			t.Errorf("WaitDrain of a stalled peer = %v, want an error wrapping net.ErrClosed", out.err)
		}
		if out.waitFor < time.Second || out.waitFor > 15*time.Second {
			t.Errorf("the wait lasted %v with a 2 s WriteTimeout", out.waitFor)
		}
	})
}

// Ends of a wait: ctx. With WriteTimeout off, a deadline ends the wait with
// context.DeadlineExceeded, a cancel with context.Canceled, a ctx that is done
// before the call at once; and the connection is still good afterwards: a wait
// that follows, with the client reading, completes.
func TestWaitDrainNativeCtx(t *testing.T) {
	wdForEachEngine(t, func(t *testing.T, e EngineType) {
		type outcome struct {
			deadline, canceled, already error
			deadlineAfter               time.Duration
			alreadyAfter                time.Duration
			after                       error
			unsentAfter                 int
		}
		got := make(chan outcome, 1)
		release := make(chan struct{})
		addr, _ := wdStartNative(t, e, Config{WriteTimeout: -1}, func(s *Server) {
			s.GET("/x", func(c *Context) error {
				sw := c.StreamWriter()
				done := c.Detach()
				go func() {
					var o outcome
					defer func() { done(); got <- o }()
					if err := sw.WriteHeader(200, nil); err != nil {
						o.deadline = err
						return
					}
					buf := make([]byte, 64<<10)
					for sw.Unsent() <= 2<<20 {
						if _, err := sw.Write(buf); err != nil {
							o.deadline = err
							return
						}
					}
					dctx, dcancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
					start := time.Now()
					o.deadline = sw.WaitDrain(dctx, 0)
					o.deadlineAfter = time.Since(start)
					dcancel()
					cctx, ccancel := context.WithCancel(context.Background())
					time.AfterFunc(200*time.Millisecond, ccancel)
					o.canceled = sw.WaitDrain(cctx, 0)
					start = time.Now()
					o.already = sw.WaitDrain(cctx, 0) // done before the call
					o.alreadyAfter = time.Since(start)
					<-release // the client starts reading now
					actx, acancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer acancel()
					o.after = sw.WaitDrain(actx, 0)
					o.unsentAfter = sw.Unsent()
					_ = sw.Close()
				}()
				return nil
			}).Async()
		})
		nc := wdHold(t, addr, "/x")
		time.Sleep(1500 * time.Millisecond) // the three waits run while the client reads nothing
		close(release)
		go func() { _, _ = io.Copy(io.Discard, nc) }()
		o := wdWait(t, got, 60*time.Second, "outcome")
		if !errors.Is(o.deadline, context.DeadlineExceeded) || o.deadlineAfter < 250*time.Millisecond || o.deadlineAfter > 5*time.Second {
			t.Errorf("deadline: WaitDrain = %v after %v, want DeadlineExceeded after about 300ms", o.deadline, o.deadlineAfter)
		}
		if !errors.Is(o.canceled, context.Canceled) {
			t.Errorf("cancel: WaitDrain = %v, want context.Canceled", o.canceled)
		}
		if !errors.Is(o.already, context.Canceled) || o.alreadyAfter > 200*time.Millisecond {
			t.Errorf("done ctx: WaitDrain = %v after %v, want context.Canceled at once", o.already, o.alreadyAfter)
		}
		if o.after != nil || o.unsentAfter != 0 {
			t.Errorf("after the ctx ends and the client reads: WaitDrain = %v, Unsent = %d, want nil and 0", o.after, o.unsentAfter)
		}
	})
}

// Hijack: the connection a handler hijacked is the caller's, not the engine's.
// A StreamWriter taken before the Hijack is refused by it (Hijack refuses once the
// response was begun), and one taken after answers at once and never blocks:
// WaitDrain has nothing to wait for on a connection the engine does not hold.
func TestWaitDrainNativeAfterHijack(t *testing.T) {
	wdForEachEngine(t, func(t *testing.T, e EngineType) {
		type seen struct {
			swNil bool
			p     wdProbe
			err   error
		}
		got := make(chan seen, 1)
		addr, _ := wdStartNative(t, e, Config{}, func(s *Server) {
			s.GET("/x", func(c *Context) error {
				nc, err := c.Hijack()
				if err != nil {
					got <- seen{err: err}
					return nil
				}
				defer func() { _ = nc.Close() }()
				sw := c.StreamWriter()
				if sw == nil {
					got <- seen{swNil: true}
					return nil
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				got <- seen{p: wdProbeOf(ctx, sw)}
				return nil
			})
		})
		wdHold(t, addr, "/x")
		r := wdWait(t, got, 10*time.Second, "hijacked handler")
		if r.err != nil {
			t.Fatalf("Hijack: %v", r.err)
		}
		if r.swNil {
			t.Logf("%v: Context.StreamWriter is nil after Hijack: nothing to wait on", e)
			return
		}
		if r.p.elapsed > time.Second {
			t.Errorf("WaitDrain after Hijack took %v: it must not block", r.p.elapsed)
		}
		if r.p.unsent != 0 || !errors.Is(r.p.err, ErrWaitBeforeDetach) {
			t.Errorf("after Hijack: Unsent %d, WaitDrain %v, want 0 and ErrWaitBeforeDetach", r.p.unsent, r.p.err)
		}
	})
}

// Both ends blocked: the engine has paused the connection's read side (the
// WebSocket backpressure of celeris#484 and #705, which the handler asks for
// through the same callbacks), the client is blocked sending and not reading,
// and the writer is blocked in WaitDrain. Nothing but the ctx deadline or the
// WriteTimeout can end it, and each does.
func TestWaitDrainNativeBothEndsBlocked(t *testing.T) {
	for _, arm := range []string{"ctx deadline", "WriteTimeout"} {
		t.Run(arm, func(t *testing.T) {
			wdForEachEngine(t, func(t *testing.T, e EngineType) {
				res := make(chan wdStall, 1)
				cfg := Config{WriteTimeout: -1}
				ctxFor := func() (context.Context, context.CancelFunc) {
					return context.WithTimeout(context.Background(), 3*time.Second)
				}
				if arm == "WriteTimeout" {
					cfg.WriteTimeout = 3 * time.Second
					ctxFor = wdBackground
				}
				var delivered atomic.Int64
				addr, _ := wdStartNative(t, e, cfg, func(s *Server) {
					s.GET("/x", func(c *Context) error {
						sw := c.StreamWriter()
						if !c.UpgradeWebSocket(func(b []byte) { delivered.Add(int64(len(b))) }) {
							return errors.New("no engine WebSocket")
						}
						c.SetWSDetachClose(func() {})
						done := c.Detach()
						pause, _ := c.WSReadPauser()
						if pause == nil {
							return errors.New("no read pauser")
						}
						pause() // the read side is paused, as the watermark does
						go func() {
							out := wdStall{started: make(chan struct{})}
							defer func() { done(); res <- out }()
							ctx, cancel := ctxFor()
							defer cancel()
							buf := make([]byte, 64<<10)
							for {
								if _, out.err = sw.Write(buf); out.err != nil {
									return
								}
								if sw.Unsent() > 2<<20 {
									start := time.Now()
									out.err = sw.WaitDrain(ctx, 256<<10)
									out.waitFor = time.Since(start)
									return
								}
							}
						}()
						return nil
					})
				})
				nc := wdHold(t, addr, "/x")
				// The client sends until its own write blocks: the engine reads nothing.
				var blocked atomic.Bool
				go func() {
					buf := make([]byte, 64<<10)
					for {
						_ = nc.SetWriteDeadline(time.Now().Add(1 * time.Second))
						if _, err := nc.Write(buf); err != nil {
							var ne net.Error
							if errors.As(err, &ne) && ne.Timeout() {
								blocked.Store(true)
							}
							return
						}
					}
				}()
				out := wdWait(t, res, 30*time.Second, "the wait with both ends blocked")
				if !blocked.Load() {
					t.Errorf("the client was never blocked sending: the read side was not paused (delivered %d bytes)", delivered.Load())
				}
				switch arm {
				case "ctx deadline":
					if !errors.Is(out.err, context.DeadlineExceeded) {
						t.Errorf("WaitDrain = %v, want DeadlineExceeded", out.err)
					}
				default:
					if !errors.Is(out.err, net.ErrClosed) {
						t.Errorf("WaitDrain = %v, want an error wrapping net.ErrClosed (the stall sweep)", out.err)
					}
				}
				if out.waitFor > 20*time.Second {
					t.Errorf("the wait lasted %v", out.waitFor)
				}
			})
		})
	}
}

// Adaptive: the engine switches between epoll and io_uring in the middle of a
// detached stream whose writer waits. A detached connection stays on the engine
// that owns it, so the stream completes, its bytes are all there, and the wait
// goes on working across the switch.
func TestWaitDrainAdaptiveSwitchMidStream(t *testing.T) {
	const total, chunk, high, low = 96 << 20, 64 << 10, 4 << 20, 512 << 10
	wdSkipUnlessIOUring(t)
	res := make(chan wdStreamResult, 1)
	fw := newWdFirstWait() // the client reads after the writer's first wait
	addr, s := wdStartNative(t, Adaptive, Config{}, func(s *Server) {
		s.GET("/x", wdPacedTraced(wdRoute{async: true, goro: true}, total, chunk, high, low, res, nil, fw)).Async()
	})
	ae, ok := (*s.engineRef.Load()).(*adaptive.Engine)
	if !ok {
		t.Fatalf("the engine is %T, want *adaptive.Engine", *s.engineRef.Load())
	}
	before := ae.ActiveEngine().Type()
	type clientEnd struct {
		n   int64
		err error
	}
	cdone := make(chan clientEnd, 1)
	go func() {
		n, err := wdSlowGetTraced("http://"+addr+"/x", 256<<10, 4*time.Millisecond, nil, fw, high)
		cdone <- clientEnd{n, err}
	}()
	time.Sleep(700 * time.Millisecond) // the stream is running and the writer has waited
	ae.ForceSwitch()
	mid := ae.ActiveEngine().Type()
	if mid == before {
		if os.Getenv("CELERIS_REQUIRE_UPSWITCH") == "1" || os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
			t.Fatalf("the forced switch left %v active", before)
		}
		t.Skipf("the forced switch left %v active (io_uring standby unavailable here)", before)
	}
	time.Sleep(300 * time.Millisecond)
	ae.ForceSwitch() // and back
	end := <-cdone
	out := wdWait(t, res, 60*time.Second, "writer")
	if end.err != nil || end.n != total || out.err != nil {
		t.Fatalf("client got %d of %d (err %v), writer err %v (engine %v then %v)", end.n, int64(total), end.err, out.err, before, mid)
	}
	if out.waits == 0 {
		t.Error("the writer never waited: the switch was not made in the middle of a paced stream")
	}
	if bound := high + chunk + 4096; out.maxUnsent > bound {
		t.Errorf("unsent reached %d across the switch, want at most %d", out.maxUnsent, bound)
	}
	t.Logf("switched %v -> %v -> back with %d waits, max unsent %d KiB", before, mid, out.waits, out.maxUnsent>>10)
}
