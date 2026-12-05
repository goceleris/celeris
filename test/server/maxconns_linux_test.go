//go:build linux

package celeris_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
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

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
	"github.com/goceleris/celeris/middleware/websocket"
)

// Config.MaxConns limits open connections server-wide, on every engine. Before
// it did, the field was accepted and read by no engine: with MaxConns 1, twenty
// connections were all served at once.
//
// The tests speak to a real server through its address. What they measure is
// what a client sees: a connection past the limit connects (the kernel's accept
// queue takes it) and its request is answered when a slot frees, never earlier,
// and never with a reset. The slot count itself is checked by its two edges: a
// leaked slot serves fewer than the limit, an over-released one serves more.

// mcEng is one engine under test.
type mcEng struct {
	name string
	typ  celeris.EngineType
}

func mcEngines(t *testing.T) []mcEng {
	t.Helper()
	engs := []mcEng{{"std", celeris.Std}, {"epoll", celeris.Epoll}, {"adaptive", celeris.Adaptive}}
	if ok, p := c714ProbeIOUring(t); ok {
		engs = append(engs, mcEng{"io_uring", celeris.IOUring})
	} else if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
		t.Fatalf("io_uring tier=%s kernel=%s, and CELERIS_REQUIRE_IOURING_WORKERS=1 forbids dropping the io_uring arms", p.IOUringTier, p.KernelVersion)
	} else {
		t.Logf("io_uring tier=%s kernel=%s: io_uring arms not run", p.IOUringTier, p.KernelVersion)
	}
	return engs
}

// mcServer is a started server.
type mcServer struct {
	s    *celeris.Server
	addr string
	stop func()
}

// mcStart starts a server of engine typ with MaxConns limit (0 = unset) and the
// routes reg registers (plus /ping). cfg may adjust the Config.
func mcStart(t *testing.T, typ celeris.EngineType, limit int, cfg func(*celeris.Config), reg func(*celeris.Server)) *mcServer {
	t.Helper()
	var srv *celeris.Server
	addr, stop := startC714DetachServer(t, func() *celeris.Server {
		c := celeris.Config{Engine: typ, Workers: 4, MaxConns: limit, DisableDeferAccept: true}
		if cfg != nil {
			cfg(&c)
		}
		srv = celeris.New(c)
		srv.GET("/ping", func(c *celeris.Context) error { return c.String(http.StatusOK, "ok") })
		if reg != nil {
			reg(srv)
		}
		return srv
	})
	m := &mcServer{s: srv, addr: addr, stop: stop}
	t.Cleanup(stop)
	return m
}

// mcConn is a client connection with its reader.
type mcConn struct {
	net.Conn
	br *bufio.Reader
}

func mcDial(t testing.TB, addr string) *mcConn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	return &mcConn{Conn: c, br: bufio.NewReader(c)}
}

func (c *mcConn) req(path string) {
	_, _ = io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
}

// answered waits up to d for the first byte of a response, reads it whole and
// reports whether there was one with status 200. A connection that is reset or
// closed reports false, with the error.
func (c *mcConn) answered(d time.Duration) (bool, error) {
	_ = c.SetReadDeadline(time.Now().Add(d))
	if _, err := c.br.Peek(1); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return false, nil
		}
		return false, err
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("status %d", resp.StatusCode)
	}
	return true, nil
}

// mcExact checks that exactly n slots exist: n connections are served, the
// (n+1)th waits for hold, and is served once one of the n closes. A leaked slot
// fails the first; an over-released one, the second.
func mcExact(t *testing.T, addr string, n int, hold time.Duration) {
	t.Helper()
	cs := make([]*mcConn, 0, n)
	defer func() {
		for _, c := range cs {
			_ = c.Close()
		}
	}()
	for i := range n {
		c := mcDial(t, addr)
		cs = append(cs, c)
		c.req("/ping")
		if ok, err := c.answered(10 * time.Second); !ok {
			t.Fatalf("only %d of %d connections were served (err %v): a slot is held that is not a connection", i, n, err)
		}
	}
	extra := mcDial(t, addr)
	defer func() { _ = extra.Close() }()
	extra.req("/ping")
	if ok, err := extra.answered(hold); ok || err != nil {
		t.Fatalf("connection %d was served (err %v) at a limit of %d: a slot was released more than once, or no limit applies", n+1, err, n)
	}
	_ = cs[0].Close()
	if ok, err := extra.answered(10 * time.Second); !ok {
		t.Fatalf("connection %d was not served after a close (err %v)", n+1, err)
	}
}

// settle gives the server the time to see the clients' closes.
func mcSettle() { time.Sleep(150 * time.Millisecond) }

// TestMaxConnsOneAtATime is the reproduction: limit 1, twenty connections. On
// main every engine served all twenty at once. Now one is served at a time,
// the others wait, and each close lets exactly one more through.
func TestMaxConnsOneAtATime(t *testing.T) {
	for _, e := range mcEngines(t) {
		for _, deferAccept := range []bool{false, true} {
			name := e.name
			if deferAccept {
				name += "-defer-accept" // TCP_DEFER_ACCEPT, the default, on the native engines' listeners
			}
			t.Run(name, func(t *testing.T) { mcOneAtATime(t, e.typ, deferAccept) })
		}
	}
}

func mcOneAtATime(t *testing.T, typ celeris.EngineType, deferAccept bool) {
	{
		{
			m := mcStart(t, typ, 1, func(c *celeris.Config) { c.DisableDeferAccept = !deferAccept }, nil)
			const n = 20
			cs := make([]*mcConn, n)
			for i := range cs {
				cs[i] = mcDial(t, m.addr)
				cs[i].req("/ping")
			}
			defer func() {
				for _, c := range cs {
					_ = c.Close()
				}
			}()
			left := make([]*mcConn, len(cs))
			copy(left, cs)
			for round := 1; len(left) > 0; round++ {
				// Exactly one of the waiting connections is answered.
				got := -1
				deadline := time.Now().Add(15 * time.Second)
				for got < 0 && time.Now().Before(deadline) {
					for i, c := range left {
						ok, err := c.answered(10 * time.Millisecond)
						if err != nil {
							t.Fatalf("round %d: a connection failed instead of waiting: %v", round, err)
						}
						if ok {
							got = i
							break
						}
					}
				}
				if got < 0 {
					t.Fatalf("round %d: no waiting connection was served within 15 s", round)
				}
				served := left[got]
				left = append(left[:got], left[got+1:]...)
				// Nobody else is, while the served one stays open.
				for _, c := range left {
					if ok, err := c.answered(8 * time.Millisecond); ok || err != nil {
						t.Fatalf("round %d: a second connection was served while the first stayed open (err %v)", round, err)
					}
				}
				_ = served.Close()
			}
		}
	}
}

// TestMaxConnsLimitN: with a limit of N the (N+1)th connection waits and is
// served when one of the N closes, and no slot is gained or lost by a round of
// that.
func TestMaxConnsLimitN(t *testing.T) {
	for _, e := range mcEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			m := mcStart(t, e.typ, 3, nil, nil)
			for range 3 {
				mcExact(t, m.addr, 3, 300*time.Millisecond)
				mcSettle()
			}
		})
	}
}

// TestMaxConnsUnsetUnchanged: no MaxConns, no limit: twenty connections are
// served at once.
func TestMaxConnsUnsetUnchanged(t *testing.T) {
	for _, e := range mcEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			m := mcStart(t, e.typ, 0, nil, nil)
			const n = 20
			cs := make([]*mcConn, n)
			for i := range cs {
				cs[i] = mcDial(t, m.addr)
				cs[i].req("/ping")
			}
			defer func() {
				for _, c := range cs {
					_ = c.Close()
				}
			}()
			for i, c := range cs {
				if ok, err := c.answered(10 * time.Second); !ok {
					t.Fatalf("connection %d of %d was not served with no limit set (err %v)", i+1, n, err)
				}
			}
		})
	}
}

// TestMaxConnsCountAfterEnds: the slot of a connection comes back however the
// connection ends: closed by the client, reset by it, closed by the server's
// timeouts, closed with a request half sent.
func TestMaxConnsCountAfterEnds(t *testing.T) {
	for _, e := range mcEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			m := mcStart(t, e.typ, 2, func(c *celeris.Config) {
				c.ReadTimeout = 700 * time.Millisecond
				c.ReadHeaderTimeout = 700 * time.Millisecond
				c.IdleTimeout = 700 * time.Millisecond
				c.WriteTimeout = 700 * time.Millisecond
			}, nil)
			hold := 200 * time.Millisecond

			// An orderly close after a served request, and a reset.
			for _, reset := range []bool{false, true} {
				var cs []*mcConn
				for range 2 {
					c := mcDial(t, m.addr)
					c.req("/ping")
					if ok, err := c.answered(10 * time.Second); !ok {
						t.Fatalf("reset=%v: not served: %v", reset, err)
					}
					cs = append(cs, c)
				}
				for _, c := range cs {
					if reset {
						_ = c.Conn.(*net.TCPConn).SetLinger(0)
					}
					_ = c.Close()
				}
				mcExact(t, m.addr, 2, hold)
				mcSettle()
			}

			// A half-sent request, then a close.
			for range 2 {
				c := mcDial(t, m.addr)
				_, _ = io.WriteString(c, "GET /pi")
				_ = c.Close()
			}
			mcExact(t, m.addr, 2, hold)

			// Two silent connections the timeouts close.
			var silent []*mcConn
			for range 2 {
				silent = append(silent, mcDial(t, m.addr))
			}
			for _, c := range silent {
				_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
				if _, err := c.br.Peek(1); err == nil {
					t.Fatal("a silent connection was answered")
				} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
					t.Fatal("a silent connection was not closed by the timeouts")
				}
				_ = c.Close()
			}
			mcExact(t, m.addr, 2, hold)
		})
	}
}

// TestMaxConnsHijack: a hijacked connection holds its slot until the net.Conn
// is closed, once however often it is closed.
func TestMaxConnsHijack(t *testing.T) {
	for _, e := range mcEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			hj := make(chan net.Conn, 4)
			m := mcStart(t, e.typ, 1, nil, func(s *celeris.Server) {
				s.GET("/hijack", func(c *celeris.Context) error {
					conn, err := c.Hijack()
					if err != nil {
						return err
					}
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhj")
					hj <- conn
					return nil
				})
			})
			a := mcDial(t, m.addr)
			defer func() { _ = a.Close() }()
			a.req("/hijack")
			if ok, err := a.answered(10 * time.Second); !ok {
				t.Fatalf("the hijack was not answered: %v", err)
			}
			var hijacked net.Conn
			select {
			case hijacked = <-hj:
			case <-time.After(5 * time.Second):
				t.Fatal("no hijacked conn")
			}
			// The handler has returned; the slot is still the hijacked connection's.
			b := mcDial(t, m.addr)
			defer func() { _ = b.Close() }()
			b.req("/ping")
			if ok, err := b.answered(400 * time.Millisecond); ok || err != nil {
				t.Fatalf("a second connection was served while the hijacked one was open (err %v)", err)
			}
			_ = hijacked.Close()
			_ = hijacked.Close() // the second close gives nothing back
			if ok, err := b.answered(10 * time.Second); !ok {
				t.Fatalf("the second connection was not served after the hijacked one closed: %v", err)
			}
			_ = b.Close()
			_ = a.Close()
			mcSettle()
			mcExact(t, m.addr, 1, 300*time.Millisecond)
		})
	}
}

// TestMaxConnsHTTP2Streams: an HTTP/2 connection counts once, however many
// streams it carries.
func TestMaxConnsHTTP2Streams(t *testing.T) {
	for _, e := range mcEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			m := mcStart(t, e.typ, 1, func(c *celeris.Config) { c.Protocol = celeris.Auto }, nil)
			var protos http.Protocols
			protos.SetUnencryptedHTTP2(true) // h2c with prior knowledge
			tr := &http.Transport{Protocols: &protos}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
			var wg sync.WaitGroup
			errs := make(chan error, 8)
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					resp, err := client.Get("http://" + m.addr + "/ping")
					if err != nil {
						errs <- err
						return
					}
					defer func() { _ = resp.Body.Close() }()
					if b, _ := io.ReadAll(resp.Body); string(b) != "ok" {
						errs <- fmt.Errorf("body %q", b)
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatalf("a stream of the one HTTP/2 connection was not served at a limit of 1: %v", err)
			}
			// The HTTP/2 connection is still open and holds the one slot.
			b := mcDial(t, m.addr)
			defer func() { _ = b.Close() }()
			b.req("/ping")
			if ok, err := b.answered(400 * time.Millisecond); ok || err != nil {
				t.Fatalf("an HTTP/1 connection was served beside the open HTTP/2 one (err %v)", err)
			}
			tr.CloseIdleConnections()
			if ok, err := b.answered(10 * time.Second); !ok {
				t.Fatalf("the HTTP/1 connection was not served after the HTTP/2 one closed: %v", err)
			}
			_ = b.Close()
			mcSettle()
			mcExact(t, m.addr, 1, 300*time.Millisecond)
		})
	}
}

// TestMaxConnsDetachedStreams: an SSE stream and a WebSocket connection hold
// their slot for their whole life.
func TestMaxConnsDetachedStreams(t *testing.T) {
	for _, e := range mcEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			m := mcStart(t, e.typ, 1, nil, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{
					HeartbeatInterval: -1,
					Handler: func(client *sse.Client) {
						_ = client.Send(sse.Event{Data: "hello"})
						<-client.Context().Done()
					},
				}))
				s.GET("/ws", websocket.New(websocket.Config{Handler: func(c *websocket.Conn) {
					for {
						if _, _, err := c.ReadMessage(); err != nil {
							return
						}
					}
				}}))
			})
			for _, kind := range []string{"sse", "ws"} {
				long := mcDial(t, m.addr)
				if kind == "sse" {
					long.req("/events")
					_ = long.SetReadDeadline(time.Now().Add(10 * time.Second))
					line, err := long.br.ReadString('\n')
					if err != nil || !strings.Contains(line, "200") {
						t.Fatalf("sse: status line %q (%v)", line, err)
					}
				} else {
					key := make([]byte, 16)
					_, _ = rand.Read(key)
					_, _ = fmt.Fprintf(long, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
						"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", base64.StdEncoding.EncodeToString(key))
					_ = long.SetReadDeadline(time.Now().Add(10 * time.Second))
					line, err := long.br.ReadString('\n')
					if err != nil || !strings.Contains(line, "101") {
						t.Fatalf("ws: status line %q (%v)", line, err)
					}
				}
				b := mcDial(t, m.addr)
				b.req("/ping")
				// The stream keeps its slot, long after its handler started.
				if ok, err := b.answered(500 * time.Millisecond); ok || err != nil {
					t.Fatalf("%s: a second connection was served while the stream was open (err %v)", kind, err)
				}
				_ = long.Close()
				if ok, err := b.answered(10 * time.Second); !ok {
					t.Fatalf("%s: the second connection was not served after the stream closed: %v", kind, err)
				}
				_ = b.Close()
				mcSettle()
			}
			mcExact(t, m.addr, 1, 300*time.Millisecond)
		})
	}
}

// TestMaxConnsCrossTogether: loops that reach the limit together (four loops,
// a limit of 4, sixty-four clients arriving at once, several rounds) never have
// more than the limit open, and every client is served. Run under -race.
func TestMaxConnsCrossTogether(t *testing.T) {
	for _, e := range mcEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			const limit = 4
			var inflight, peak atomic.Int64
			m := mcStart(t, e.typ, limit, nil, func(s *celeris.Server) {
				s.GET("/hold", func(c *celeris.Context) error {
					n := inflight.Add(1)
					for {
						p := peak.Load()
						if n <= p || peak.CompareAndSwap(p, n) {
							break
						}
					}
					time.Sleep(2 * time.Millisecond)
					inflight.Add(-1)
					return c.String(http.StatusOK, "ok")
				})
			})
			var wg sync.WaitGroup
			var failed atomic.Int64
			for range 64 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 6 {
						c, err := net.DialTimeout("tcp", m.addr, 10*time.Second)
						if err != nil {
							failed.Add(1)
							return
						}
						mc := &mcConn{Conn: c, br: bufio.NewReader(c)}
						mc.req("/hold")
						if ok, _ := mc.answered(30 * time.Second); !ok {
							failed.Add(1)
						}
						_ = c.Close()
					}
				}()
			}
			wg.Wait()
			if f := failed.Load(); f != 0 {
				t.Fatalf("%d of %d requests were not served", f, 64*6)
			}
			// A handler runs on an open connection, one request at a time: more
			// than the limit in handlers at once means more than the limit open.
			if p := peak.Load(); p > limit {
				t.Fatalf("%d handlers ran at once at a limit of %d", p, limit)
			}
			mcSettle()
			mcExact(t, m.addr, limit, 300*time.Millisecond)
		})
	}
}

// TestMaxConnsShutdownWhileGated: a server whose limit is reached, with a
// connection waiting, shuts down within its budget, and leaves no goroutine or
// descriptor behind.
func TestMaxConnsShutdownWhileGated(t *testing.T) {
	for _, e := range mcEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			fdsBefore, gBefore := mcFDs(), runtime.NumGoroutine()
			func() {
				srv := celeris.New(celeris.Config{Engine: e.typ, Workers: 4, MaxConns: 1, DisableDeferAccept: true})
				srv.GET("/ping", func(c *celeris.Context) error { return c.String(http.StatusOK, "ok") })
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- srv.StartWithListenerAndContext(context.Background(), ln) }()
				addr, err := c714WaitReady(srv, done)
				if err != nil {
					t.Fatalf("start: %v", err)
				}
				mcSettle()
				a := mcDial(t, addr)
				a.req("/ping")
				if ok, err := a.answered(10 * time.Second); !ok {
					t.Fatalf("a: %v", err)
				}
				b := mcDial(t, addr)
				b.req("/ping")
				if ok, _ := b.answered(300 * time.Millisecond); ok {
					t.Fatal("b was served at the limit")
				}
				sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				start := time.Now()
				if err := srv.Shutdown(sctx); err != nil {
					t.Fatalf("Shutdown while gated: %v (after %v)", err, time.Since(start))
				}
				select {
				case <-done:
				case <-time.After(15 * time.Second):
					t.Fatal("Start did not return after Shutdown")
				}
				_ = a.Close()
				_ = b.Close()
			}()
			var fdsAfter, gAfter int
			for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(50 * time.Millisecond) {
				fdsAfter, gAfter = mcFDs(), runtime.NumGoroutine()
				if fdsAfter <= fdsBefore+2 && gAfter <= gBefore+3 {
					return
				}
			}
			t.Fatalf("after the shutdown: %d descriptors (before %d), %d goroutines (before %d)", fdsAfter, fdsBefore, gAfter, gBefore)
		})
	}
}

func mcFDs() int {
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0
	}
	return len(ents)
}

// TestMaxConnsPauseAccept: a user's PauseAccept at the limit and after it. The
// engines that take PauseAccept close their listeners as they do below the
// limit: the connection waiting in the accept queue is reset (the pause cannot
// take it past the limit), the connection that is open is served throughout, and
// after the resume the limit is exact again.
func TestMaxConnsPauseAccept(t *testing.T) {
	for _, e := range mcEngines(t) {
		if e.typ == celeris.Std {
			continue // PauseAccept is not supported on std
		}
		t.Run(e.name, func(t *testing.T) {
			m := mcStart(t, e.typ, 1, nil, nil)
			a := mcDial(t, m.addr)
			defer func() { _ = a.Close() }()
			a.req("/ping")
			if ok, err := a.answered(10 * time.Second); !ok {
				t.Fatalf("a: %v", err)
			}
			b := mcDial(t, m.addr)
			defer func() { _ = b.Close() }()
			b.req("/ping")
			if ok, _ := b.answered(300 * time.Millisecond); ok {
				t.Fatal("b was served at the limit")
			}
			if err := m.s.PauseAccept(); err != nil {
				t.Fatalf("PauseAccept at the limit: %v", err)
			}
			// The connection that was waiting in the accept queue is reset by the
			// close of the listener: the pause cannot take it past the limit.
			if ok, err := b.answered(10 * time.Second); ok || err == nil {
				t.Fatalf("the waiting connection survived the pause: served=%v err=%v", ok, err)
			}
			// The open connection is served during the pause.
			a.req("/ping")
			if ok, err := a.answered(10 * time.Second); !ok {
				t.Fatalf("the open connection was not served during the pause: %v", err)
			}
			if err := m.s.ResumeAccept(); err != nil {
				t.Fatalf("ResumeAccept: %v", err)
			}
			_ = b.Close()
			_ = a.Close()
			mcSettle()
			// A pause begun below the limit, the limit reached while it is in
			// force and after the resume.
			if err := m.s.PauseAccept(); err != nil {
				t.Fatalf("PauseAccept below the limit: %v", err)
			}
			if err := m.s.ResumeAccept(); err != nil {
				t.Fatalf("ResumeAccept: %v", err)
			}
			var served bool
			for dl := time.Now().Add(10 * time.Second); !served && time.Now().Before(dl); time.Sleep(50 * time.Millisecond) {
				if c, err := net.DialTimeout("tcp", m.addr, time.Second); err == nil {
					mc := &mcConn{Conn: c, br: bufio.NewReader(c)}
					mc.req("/ping")
					served, _ = mc.answered(2 * time.Second)
					_ = c.Close()
				}
			}
			if !served {
				t.Fatal("no connection was served after the resume")
			}
			mcSettle()
			mcExact(t, m.addr, 1, 300*time.Millisecond)
		})
	}
}

// TestMaxConnsHijackedConnType: with a limit set the hijacked connection is a
// wrapper (a type assertion to *net.TCPConn fails; NetConn returns the real
// connection, which closes without giving the slot back); with no limit it is
// the engine's own *net.TCPConn, as before.
func TestMaxConnsHijackedConnType(t *testing.T) {
	for _, e := range mcEngines(t) {
		for _, limit := range []int{0, 2} {
			name := e.name + "/unlimited"
			if limit > 0 {
				name = e.name + "/limited"
			}
			t.Run(name, func(t *testing.T) {
				got := make(chan net.Conn, 1)
				m := mcStart(t, e.typ, limit, nil, func(s *celeris.Server) {
					s.GET("/hijack", func(c *celeris.Context) error {
						conn, err := c.Hijack()
						if err != nil {
							return err
						}
						_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhj")
						got <- conn
						return nil
					})
				})
				a := mcDial(t, m.addr)
				defer func() { _ = a.Close() }()
				a.req("/hijack")
				if ok, err := a.answered(10 * time.Second); !ok {
					t.Fatalf("not answered: %v", err)
				}
				var conn net.Conn
				select {
				case conn = <-got:
				case <-time.After(5 * time.Second):
					t.Fatal("no hijacked conn")
				}
				defer func() { _ = conn.Close() }()
				_, isTCP := conn.(*net.TCPConn)
				nc, hasNetConn := conn.(interface{ NetConn() net.Conn })
				if limit == 0 {
					if !isTCP || hasNetConn {
						t.Fatalf("no limit: conn is %T (a *net.TCPConn %v, has NetConn %v), want the engine's own *net.TCPConn", conn, isTCP, hasNetConn)
					}
					return
				}
				if isTCP || !hasNetConn {
					t.Fatalf("limit set: conn is %T (a *net.TCPConn %v, has NetConn %v), want a wrapper with NetConn", conn, isTCP, hasNetConn)
				}
				realConn, ok := nc.NetConn().(*net.TCPConn)
				if !ok {
					t.Fatalf("NetConn() is %T, want *net.TCPConn", nc.NetConn())
				}
				// The optional methods work through the wrapper.
				if cw, ok := conn.(interface{ CloseWrite() error }); !ok || cw.CloseWrite() != nil {
					t.Fatalf("CloseWrite through the wrapper: %v", ok)
				}
				if k, ok := conn.(interface{ SetNoDelay(bool) error }); !ok || k.SetNoDelay(true) != nil {
					t.Fatalf("SetNoDelay through the wrapper: %v", ok)
				}
				if sc, ok := conn.(interface {
					SyscallConn() (syscall.RawConn, error)
				}); !ok {
					t.Fatal("no SyscallConn on the wrapper")
				} else if rc, err := sc.SyscallConn(); err != nil || rc == nil {
					t.Fatalf("SyscallConn: %v", err)
				}
				// Closing the real connection leaves the slot held; the wrapper's Close frees it.
				_ = realConn.Close()
				_ = a.Close()
				b := mcDial(t, m.addr)
				defer func() { _ = b.Close() }()
				b.req("/ping")
				if ok, err := b.answered(10 * time.Second); !ok {
					t.Fatalf("one slot of 2 should be free: %v", err)
				}
				c2 := mcDial(t, m.addr)
				defer func() { _ = c2.Close() }()
				c2.req("/ping")
				if ok, err := c2.answered(400 * time.Millisecond); ok || err != nil {
					t.Fatalf("the second slot was free while the wrapper was unclosed: served=%v err=%v", ok, err)
				}
				_ = conn.Close()
				if ok, err := c2.answered(10 * time.Second); !ok {
					t.Fatalf("not served after the wrapper's Close: %v", err)
				}
			})
		}
	}
}

// TestMaxConnsStdKeepsTheFilePath: with a limit set the std engine still sends
// a file (net/http reaches io.ReaderFrom on the wrapper, which forwards to the
// *net.TCPConn's, the sendfile path).
func TestMaxConnsStdKeepsTheFilePath(t *testing.T) {
	dir := t.TempDir()
	payload := strings.Repeat("celeris-file-", 100000)
	path := dir + "/big.bin"
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	m := mcStart(t, celeris.Std, 2, nil, func(s *celeris.Server) {
		s.GET("/file", func(c *celeris.Context) error { return c.File(path) })
	})
	resp, err := http.Get("http://" + m.addr + "/file")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != payload {
		t.Fatalf("file body: %d bytes (want %d), err %v", len(body), len(payload), err)
	}
}

// TestMaxConnsHijackDroppedConnSlot: a handler that hijacks and returns without
// closing the connection (a bug of the handler) does not take the slot for the
// life of the server: the collector closes the descriptor of the dropped
// connection, and the slot goes back with it.
func TestMaxConnsHijackDroppedConnSlot(t *testing.T) {
	for _, eng := range mcEngines(t) {
		t.Run(eng.name, func(t *testing.T) {
			m := mcStart(t, eng.typ, 1, nil, func(s *celeris.Server) {
				s.GET("/drop", func(c *celeris.Context) error {
					conn, err := c.Hijack()
					if err != nil {
						return err
					}
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
					return nil // conn dropped, not closed
				})
			})
			c := mcDial(t, m.addr)
			c.req("/drop")
			if ok, err := c.answered(5 * time.Second); !ok {
				t.Fatalf("hijack route not answered: %v", err)
			}
			_ = c.Close()
			var served bool
			for dl := time.Now().Add(15 * time.Second); !served && time.Now().Before(dl); time.Sleep(50 * time.Millisecond) {
				runtime.GC()
				c2 := mcDial(t, m.addr)
				c2.req("/ping")
				served, _ = c2.answered(300 * time.Millisecond)
				_ = c2.Close()
			}
			if !served {
				t.Fatal("after a hijacked connection was dropped and collected, a new connection is still not served: its slot leaked")
			}
		})
	}
}
