//go:build linux

package celeris_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1855: a client that half-closes (a FIN: it has finished sending) is
// still reading. What it is owed is sent whole, then the connection is closed,
// as io_uring and std do. A connection that is owed nothing closes at once, a
// reset ends it at once, a client that takes nothing is bounded by
// WriteTimeout, and a detached request that is not done is ended by the read
// end as before (celeris#1800).
//
//	go test -race -count=1 -run 1855 .

const (
	body1855    = 8 << 20
	sendBuf1855 = 256 << 10
	// heldPieces1855 is how many 64 KiB pieces /held-stream writes.
	heldPieces1855 = 16
	// wait1855 is how long a FIN is given to reach the server, and how long a
	// handler that must still be running when it does is held.
	wait1855 = 300 * time.Millisecond
)

// rig1855 is a server with the routes of these tests.
type rig1855 struct {
	s            *celeris.Server
	addr         string
	entered      chan string // a handler that has started to write, or to wait
	finished     chan struct{}
	marked       chan (<-chan struct{}) // of a detached request: its close mark
	disconnected atomic.Int32
	release      chan struct{}
	goOn         chan struct{} // closed once a held stream may write on
}

func start1855(t *testing.T, c cell1768, writeTimeout time.Duration) *rig1855 {
	t.Helper()
	r := &rig1855{entered: make(chan string, 64), finished: make(chan struct{}, 64), release: make(chan struct{}), marked: make(chan (<-chan struct{}), 8), goOn: make(chan struct{})}
	free := sync.OnceFunc(func() { close(r.release) })
	note := func(path string) {
		select {
		case r.entered <- path:
		default:
		}
	}
	// stream writes n bytes through sw.
	stream := func(sw *celeris.StreamWriter, n int) {
		if err := sw.WriteHeader(200, nil); err != nil {
			return
		}
		piece := make([]byte, 64<<10)
		for ; n > 0; n -= len(piece) {
			if _, err := sw.Write(piece[:min(n, len(piece))]); err != nil {
				return
			}
		}
	}
	// detached answers a detached request: body bytes, then done, or, if open,
	// done only when the test ends.
	detached := func(cx *celeris.Context, open bool) error {
		done := cx.Detach()
		sw := cx.StreamWriter()
		select {
		case r.marked <- celeris.CloseMarkedForTest1855(cx):
		default:
		}
		over := make(chan struct{})
		go func() {
			defer close(over)
			n := body1855
			if open {
				n = 1 << 10
			}
			note(cx.Path())
			stream(sw, n)
			if open {
				<-r.release
			}
			_ = sw.Close()
			done()
			r.finished <- struct{}{}
		}()
		if c.eng == celeris.Std {
			<-over // on std a detached response ends when the handler returns
		}
		return nil
	}
	cfg := celeris.Config{
		SocketSendBuf: sendBuf1855, WriteTimeout: writeTimeout,
		OnDisconnect: func(string) { r.disconnected.Add(1) },
	}
	r.s, r.addr = start1768(t, c, cfg, func(s *celeris.Server) {
		g := s.Group("")
		if c.async {
			// With AsyncHandlers alone a route runs inline until a timed run of
			// it blocks.
			g.Async()
		}
		g.GET("/blob", func(cx *celeris.Context) error {
			note("/blob")
			return cx.Blob(200, "application/octet-stream", make([]byte, body1855))
		})
		g.GET("/half", func(cx *celeris.Context) error {
			note("/half")
			return cx.Blob(200, "application/octet-stream", make([]byte, 3<<19))
		})
		g.GET("/slow-handler", func(cx *celeris.Context) error {
			note("/slow-handler")
			time.Sleep(2 * wait1855)
			return cx.Blob(200, "application/octet-stream", make([]byte, body1855))
		})
		g.GET("/stream", func(cx *celeris.Context) error {
			sw := cx.StreamWriter()
			note("/stream")
			stream(sw, body1855)
			return sw.Close()
		})
		g.GET("/held-stream", func(cx *celeris.Context) error {
			sw := cx.StreamWriter()
			if err := sw.WriteHeader(200, nil); err != nil {
				return err
			}
			piece := make([]byte, 64<<10)
			for i := range heldPieces1855 {
				if i == 1 {
					note("/held-stream")
					<-r.goOn
				}
				if _, err := sw.Write(piece); err != nil {
					return err
				}
			}
			return sw.Close()
		})
		g.GET("/detached", func(cx *celeris.Context) error { return detached(cx, false) })
		g.GET("/open", func(cx *celeris.Context) error { return detached(cx, true) })
		g.GET("/late-detach", func(cx *celeris.Context) error {
			note("/late-detach")
			time.Sleep(2 * wait1855)
			return detached(cx, true)
		})
		g.GET("/small", func(cx *celeris.Context) error { return cx.String(200, "ok") })
		g.GET("/sleep", func(cx *celeris.Context) error {
			note("/sleep")
			time.Sleep(1200 * time.Millisecond)
			return cx.String(200, "ok")
		})
		g.GET("/small-slow", func(cx *celeris.Context) error {
			note("/small-slow")
			time.Sleep(50 * time.Millisecond)
			return cx.String(200, "ok")
		})
	})
	t.Cleanup(free) // before the server's own cleanup
	return r
}

func (r *rig1855) dial(t *testing.T, requests ...string) *net.TCPConn {
	t.Helper()
	conn := dial1768(t, r.addr)
	var b strings.Builder
	for _, path := range requests {
		b.WriteString("GET " + path + " HTTP/1.1\r\nHost: x\r\n\r\n")
	}
	send1768(t, conn, b.String())
	return conn
}

func (r *rig1855) await(t *testing.T) {
	t.Helper()
	select {
	case <-r.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no handler started")
	}
}

func halfClose1855(t *testing.T, conn *net.TCPConn) {
	t.Helper()
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
}

// read1855 reads one response; n is its body length and err why it ended early.
// rate, if set, is the reader's pace in bytes per second.
func read1855(br *bufio.Reader, rate int) (n int, err error) {
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	buf := make([]byte, 32<<10)
	start := time.Now()
	for {
		m, rerr := resp.Body.Read(buf)
		n += m
		if rerr == io.EOF {
			return n, nil
		}
		if rerr != nil {
			return n, rerr
		}
		if rate > 0 {
			time.Sleep(time.Until(start.Add(time.Duration(n) * time.Second / time.Duration(rate))))
		}
	}
}

// wantWhole1855 reads one response of want bytes for every entry, then the end
// of the connection.
func wantWhole1855(t *testing.T, conn net.Conn, rate int, want ...int) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	br := bufio.NewReader(conn)
	for i, size := range want {
		if n, err := read1855(br, rate); n != size || err != nil {
			t.Fatalf("response %d: %d of %d bytes, %v; want it whole", i+1, n, size, err)
		}
	}
	if b, err := br.ReadByte(); err != io.EOF {
		t.Errorf("after the response: %q, %v; want the connection closed", b, err)
	}
}

// endsWithin1855 reads conn to its end, which must come within bound.
func endsWithin1855(t *testing.T, conn net.Conn, bound time.Duration) {
	t.Helper()
	start := time.Now()
	_ = conn.SetReadDeadline(start.Add(bound))
	_, err := io.Copy(io.Discard, conn)
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Errorf("the connection was still open %v on", bound)
	}
}

func (r *rig1855) disconnectsOnce(t *testing.T, bound time.Duration) {
	t.Helper()
	for dl := time.Now().Add(bound); r.disconnected.Load() == 0 && time.Now().Before(dl); {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if n := r.disconnected.Load(); n != 1 {
		t.Errorf("OnDisconnect ran %d times, want once", n)
	}
}

// noneActive waits for the engine to count no connection: each was taken off
// the count once.
func (r *rig1855) noneActive(t *testing.T) {
	t.Helper()
	var n int64
	for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(10 * time.Millisecond) {
		info := r.s.EngineInfo()
		if info == nil {
			return
		}
		if n = info.Metrics.ActiveConnections; n == 0 {
			return
		}
	}
	t.Errorf("the engine counts %d connections", n)
}

func cpu1855() time.Duration {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		return 0
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

func TestHalfCloseSendsWhatIsOwed1855(t *testing.T) {
	cells := append(cells1768(), cell1768{"std", celeris.Std, false})
	for _, c := range cells {
		native := c.eng != celeris.Std
		run := func(name string, on bool, f func(t *testing.T)) {
			if on {
				t.Run(c.name+"/"+name, f)
			}
		}
		// The response is owed when the FIN arrives.
		for _, path := range []string{"/blob", "/stream", "/detached"} {
			run(path[1:], true, func(t *testing.T) {
				r := start1855(t, c, 0)
				conn := r.dial(t, path)
				r.await(t)
				time.Sleep(wait1855)
				halfClose1855(t, conn)
				time.Sleep(wait1855)
				wantWhole1855(t, conn, 0, body1855)
				r.disconnectsOnce(t, 5*time.Second)
			})
		}
		run("detached-fin-just-after-done", true, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/detached")
			if c.eng == celeris.Std {
				r.await(t) // done waits for the client to read
			} else {
				select {
				case <-r.finished:
				case <-time.After(10 * time.Second):
					t.Fatal("done was not called")
				}
				// done only signals: the engine learns of it from the
				// goroutine that waits for it, a moment later, and a FIN read
				// in that moment meets a request not yet done, and closes (a
				// known window). Wait for the mark itself.
				if marked := <-r.marked; marked != nil {
					select {
					case <-marked:
					case <-time.After(10 * time.Second):
						t.Fatal("the request was not marked close-when-sent")
					}
				} else {
					time.Sleep(5 * time.Millisecond)
				}
			}
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			wantWhole1855(t, conn, 0, body1855)
		})
		run("fin-with-the-request", true, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/blob")
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			wantWhole1855(t, conn, 0, body1855)
		})
		run("handler-still-running", true, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/slow-handler")
			r.await(t)
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			wantWhole1855(t, conn, 0, body1855)
			r.disconnectsOnce(t, 5*time.Second)
			r.noneActive(t)
		})
		// A connection left open for its handler costs no CPU meanwhile,
		// alone or with a response before it still going out.
		for _, pipelined := range []bool{false, true} {
			name := "no-spin-while-the-handler-runs"
			if pipelined {
				name += "-pipelined"
			}
			run(name, native, func(t *testing.T) {
				r := start1855(t, c, 30*time.Second)
				paths, want := []string{"/sleep"}, []int{2}
				if pipelined {
					paths, want = []string{"/half", "/sleep"}, []int{3 << 19, 2}
				}
				conn := r.dial(t, paths...)
				for range paths {
					r.await(t)
				}
				halfClose1855(t, conn)
				time.Sleep(100 * time.Millisecond)
				before := cpu1855()
				time.Sleep(800 * time.Millisecond)
				if used := cpu1855() - before; used > 400*time.Millisecond {
					t.Errorf("%v of CPU in 800 ms of a handler that sleeps", used)
				}
				wantWhole1855(t, conn, 0, want...)
				r.disconnectsOnce(t, 5*time.Second)
				r.noneActive(t)
			})
		}
		run("pipelined", true, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/half", "/half")
			r.await(t)
			time.Sleep(wait1855)
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			wantWhole1855(t, conn, 0, 3<<19, 3<<19)
		})
		// Longer in all than WriteTimeout, but never without progress for it.
		run("slow-reader", native, func(t *testing.T) {
			r := start1855(t, c, time.Second)
			conn := r.dial(t, "/blob")
			r.await(t)
			halfClose1855(t, conn)
			wantWhole1855(t, conn, 3<<20, body1855)
		})
		// The client takes nothing: WriteTimeout ends it, and meanwhile the
		// read end costs no CPU.
		run("takes-nothing", native, func(t *testing.T) {
			r := start1855(t, c, 2*time.Second)
			conn := r.dial(t, "/blob")
			r.await(t)
			time.Sleep(wait1855)
			halfClose1855(t, conn)
			time.Sleep(200 * time.Millisecond)
			before := cpu1855()
			time.Sleep(time.Second)
			if used := cpu1855() - before; used > 600*time.Millisecond {
				t.Errorf("%v of CPU in one second beside a half-closed client that takes nothing", used)
			}
			r.disconnectsOnce(t, 10*time.Second)
			endsWithin1855(t, conn, 5*time.Second)
		})
		run("reset-in-the-middle", true, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := r.dial(t, "/blob")
			r.await(t)
			time.Sleep(wait1855)
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			if _, err := io.ReadFull(conn, make([]byte, 64<<10)); err != nil {
				t.Fatal(err)
			}
			_ = conn.SetLinger(0)
			_ = conn.Close()
			r.disconnectsOnce(t, 5*time.Second)
		})
		run("nothing-owed", true, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := r.dial(t, "/small")
			br := bufio.NewReader(conn)
			if n, err := read1855(br, 0); n != 2 || err != nil {
				t.Fatalf("%d bytes, %v", n, err)
			}
			halfClose1855(t, conn)
			endsWithin1855(t, conn, 2*time.Second)
			r.disconnectsOnce(t, 5*time.Second)
		})
		// The known limit: an async handler that streams without Detach and is
		// still running when the FIN arrives has its response cut, as before
		// (epoll, io_uring and Adaptive; celeris#1800). One that has returned,
		// and any handler run inline, is covered above.
		run("limit-async-handler-still-streaming", native && c.async, func(t *testing.T) {
			r := start1855(t, c, 0)
			conn := r.dial(t, "/held-stream")
			r.await(t)
			halfClose1855(t, conn)
			time.Sleep(wait1855)
			close(r.goOn)
			_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
			// Cut, and ended: a response that stays open is not the limit.
			switch n, err := read1855(bufio.NewReader(conn), 0); {
			case err == nil:
				t.Errorf("the response arrived whole, %d bytes: the limit is gone, so say so in the release note", n)
			case !errors.Is(err, io.ErrUnexpectedEOF):
				t.Errorf("after %d bytes: %v; want the response cut and ended", n, err)
			}
		})
		// A request that has arrived is answered, however small and whether
		// its handler has started or not: the FIN with the request, or while
		// the handler runs. Many times: which of the two it meets is a race.
		for _, during := range []bool{false, true} {
			name := "small-fin-with-request"
			if during {
				name = "small-fin-during"
			}
			run(name, true, func(t *testing.T) {
				r := start1855(t, c, 0)
				for i := range 20 {
					conn := r.dial(t, "/small-slow")
					if during {
						r.await(t)
					}
					halfClose1855(t, conn)
					_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
					br := bufio.NewReader(conn)
					if n, err := read1855(br, 0); n != 2 || err != nil {
						t.Fatalf("try %d: %d of 2 bytes, %v", i, n, err)
					}
					if _, err := br.ReadByte(); err != io.EOF {
						t.Fatalf("try %d: after the response, %v; want the connection closed", i, err)
					}
					_ = conn.Close()
				}
			})
		}
		run("fin-before-any-request", true, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := dial1768(t, r.addr)
			time.Sleep(wait1855)
			halfClose1855(t, conn)
			endsWithin1855(t, conn, 2*time.Second)
		})
		// The close the dispatch goroutine owes after a read end meets another:
		// a Shutdown, a reset, the WriteTimeout stall bound. The connection is
		// closed once (run these with -race).
		run("read-end-then-shutdown", native && c.async, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := r.dial(t, "/slow-handler")
			r.await(t)
			halfClose1855(t, conn)
			time.Sleep(50 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- r.s.Shutdown(ctx) }()
			wantWhole1855(t, conn, 0, body1855)
			if err := <-done; err != nil {
				t.Errorf("Shutdown: %v", err)
			}
			time.Sleep(200 * time.Millisecond)
			if n := r.disconnected.Load(); n > 1 {
				t.Errorf("OnDisconnect ran %d times", n)
			}
			// ActiveConnections is not asked: what epoll's shutdown() closes
			// is not counted down, this connection or any other.
		})
		run("read-end-then-reset", native && c.async, func(t *testing.T) {
			r := start1855(t, c, 30*time.Second)
			conn := r.dial(t, "/slow-handler")
			r.await(t)
			halfClose1855(t, conn)
			time.Sleep(50 * time.Millisecond)
			_ = conn.SetLinger(0)
			_ = conn.Close()
			r.disconnectsOnce(t, 5*time.Second)
			r.noneActive(t)
		})
		run("read-end-then-stall", native && c.async, func(t *testing.T) {
			r := start1855(t, c, time.Second)
			conn := r.dial(t, "/slow-handler")
			r.await(t)
			halfClose1855(t, conn)
			r.disconnectsOnce(t, 10*time.Second)
			endsWithin1855(t, conn, 5*time.Second)
			r.noneActive(t)
		})
		// celeris#1800: the read end is how a detached request that is not
		// done learns that the client left.
		for _, path := range []string{"/open", "/late-detach"} {
			run(path[1:]+"-not-done", native, func(t *testing.T) {
				r := start1855(t, c, 30*time.Second)
				conn := r.dial(t, path)
				r.await(t)
				if path == "/open" {
					time.Sleep(wait1855)
				}
				halfClose1855(t, conn)
				endsWithin1855(t, conn, 5*time.Second)
				r.disconnectsOnce(t, 5*time.Second)
			})
		}
	}
}

// TestHalfCloseWithH2CUpgrade1855: an h2c upgrade request sent with its FIN.
// Whatever is answered, the connection ends: nothing reports the FIN twice, and
// no timeout but WriteTimeout is set here.
func TestHalfCloseWithH2CUpgrade1855(t *testing.T) {
	const upgrade = "GET /small HTTP/1.1\r\nHost: x\r\nConnection: Upgrade, HTTP2-Settings\r\n" +
		"Upgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAAP__\r\n\r\n"
	for _, c := range cells1768() {
		t.Run(c.name, func(t *testing.T) {
			s := celeris.New(celeris.Config{
				Engine: c.eng, AsyncHandlers: c.async, Protocol: celeris.Auto, Addr: "127.0.0.1:0", Workers: 2,
				IdleTimeout: -1, ReadTimeout: -1, WriteTimeout: 30 * time.Second, ShutdownTimeout: 2 * time.Second,
			})
			route := s.GET("/small", func(cx *celeris.Context) error { return cx.String(200, "ok") })
			if c.async {
				route.Async()
			}
			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan error, 1)
			go func() { stopped <- s.StartWithContext(ctx) }()
			t.Cleanup(func() {
				cancel()
				select {
				case <-stopped:
				case <-time.After(20 * time.Second):
					t.Error("server did not stop")
				}
			})
			var addr net.Addr
			for dl := time.Now().Add(10 * time.Second); addr == nil && time.Now().Before(dl); addr = s.Addr() {
				time.Sleep(5 * time.Millisecond)
			}
			if addr == nil {
				t.Fatal("no listener")
			}
			said := map[string]int{}
			for range 20 {
				conn := dial1768(t, addr.String())
				send1768(t, conn, upgrade)
				halfClose1855(t, conn)
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				got, err := io.ReadAll(conn)
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					t.Errorf("the connection was still open 5 s on, after %d bytes", len(got))
					break
				}
				line, _, _ := strings.Cut(string(got), "\r\n")
				said[fmt.Sprintf("%q, stream 1 answered %v", line, strings.Contains(string(got), "ok"))]++
				_ = conn.Close()
			}
			t.Logf("H2C %s: %v", c.name, said)
		})
	}
}
