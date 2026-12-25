//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/testhooks"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1505: an SSE stream over HTTP/2 on a route that runs on a native
// event-loop thread (epoll, io_uring, adaptive) held that loop for the whole
// life of the stream: every other connection of the loop waited, and the client
// got neither header nor event before the stream ended. HTTP/2 has no detach
// hook, so the middleware cannot hand the stream to a goroutine and runs it in
// the goroutine that runs the handler. A route whose own handler came from
// sse.New therefore runs its HTTP/2 streams on the h2 worker pool with no mark,
// as a route marked .Async() does. Where the stream would still run on the loop
// (the route is marked Sync, the handler is wrapped in a function of the
// user's own, or the SSE middleware is mounted with Use) it is refused with a
// 500 before anything of it is written, with one Warn for the route that says
// to mark it .Async(). HTTP/1 and the std engine are as before.
//
// Every cell runs with Workers 2, so the server has two loops, and asks the
// bystander question the same way: 16 new HTTP/1 connections, each with a GET
// /ping, while the stream is (or would be) open. A held loop answers none of
// its share of them.

// bystanderWait1505 is how long a bystander has to be answered. An answer takes
// a few milliseconds; a held loop answers when the stream ends, which is never
// within this.
const bystanderWait1505 = 5 * time.Second

// warnLog1505 keeps what a server logged at Warn and above.
type warnLog1505 struct {
	mu    sync.Mutex
	msgs  []string
	delay time.Duration // how long a record takes to log (a slow logger)
}

func (w *warnLog1505) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (w *warnLog1505) Handle(_ context.Context, r slog.Record) error {
	time.Sleep(w.delay)
	w.mu.Lock()
	w.msgs = append(w.msgs, r.Message)
	w.mu.Unlock()
	return nil
}
func (w *warnLog1505) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warnLog1505) WithGroup(string) slog.Handler      { return w }

// refusals returns the warnings that are the guard's.
func (w *warnLog1505) refusals() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, m := range w.msgs {
		if strings.Contains(m, "refused on route") {
			out = append(out, m)
		}
	}
	return out
}

// The ways rig1505 registers /events.
const (
	routePlain1505     = "plain"     // the route's handler is sse.New's, no mark
	routeAsync1505     = "async"     // the same, marked .Async()
	routeSync1505      = "sync"      // the same, marked .Sync()
	routeGroupSync1505 = "groupsync" // the same, on a group marked .Sync()
	routeWrapped1505   = "wrapped"   // sse.New's handler inside a function of the user's
	routeUse1505       = "use"       // sse.New mounted with Server.Use
)

// inlineRoutes1505 are the registrations whose HTTP/2 stream would still run on
// the event loop, and so is refused.
var inlineRoutes1505 = []string{routeWrapped1505, routeSync1505, routeGroupSync1505, routeUse1505}

// rig1505 is a server with an SSE route /events (registered as one of the ways
// above) whose stream stays open until release is closed, and a /ping.
type rig1505 struct {
	srv     *celeris.Server
	addr    string
	logs    *warnLog1505
	opened  atomic.Int32 // runs of the SSE handler
	ended   atomic.Int32 // returns of the SSE handler
	started chan struct{}
	release chan struct{}
	once    sync.Once
	rel     sync.Once
}

// releaseAll ends every stream of the rig.
func (r *rig1505) releaseAll() { r.rel.Do(func() { close(r.release) }) }

func startRig1505(t *testing.T, cfg celeris.Config, kind string) *rig1505 {
	t.Helper()
	return startRigLog1505(t, cfg, kind, &warnLog1505{})
}

// startRigLog1505 is startRig1505 with the logger's behaviour given.
func startRigLog1505(t *testing.T, cfg celeris.Config, kind string, logs *warnLog1505) *rig1505 {
	t.Helper()
	r := &rig1505{logs: logs, started: make(chan struct{}), release: make(chan struct{})}
	cfg.Workers = 2
	cfg.ShutdownTimeout = 2 * time.Second
	cfg.Logger = slog.New(r.logs)
	r.srv, r.addr = startPickedPing1104(t, cfg, func(s *celeris.Server) {
		events := sse.New(sse.Config{
			HeartbeatInterval: -1,
			Skip:              func(c *celeris.Context) bool { return c.Path() == "/ping" },
			Handler: func(c *sse.Client) {
				r.opened.Add(1)
				defer r.ended.Add(1)
				r.once.Do(func() { close(r.started) })
				_ = c.Send(sse.Event{Data: "hello"})
				select {
				case <-r.release:
				case <-c.Context().Done():
				}
			},
		})
		switch kind {
		case routePlain1505:
			s.GET("/events", events)
		case routeAsync1505:
			s.GET("/events", events).Async()
		case routeSync1505:
			s.GET("/events", events).Sync()
		case routeGroupSync1505:
			s.Group("").Sync().GET("/events", events)
		case routeWrapped1505:
			s.GET("/events", func(c *celeris.Context) error { return events(c) })
		case routeUse1505:
			s.Use(events)
			s.GET("/events", func(c *celeris.Context) error { return c.String(200, "not reached") })
		default:
			t.Errorf("unknown route kind %q", kind)
		}
		ping1104(s)
	})
	// Runs before the server's shutdown (cleanups run last in, first out): a
	// loop held by a stream is let go, so the shutdown is not what waits for it.
	t.Cleanup(r.releaseAll)
	return r
}

// h2cTransport1505 is a client that speaks prior-knowledge h2c, one connection
// to addr.
func h2cTransport1505(addr string) *http.Transport {
	only := new(http.Protocols)
	only.SetUnencryptedHTTP2(true)
	return &http.Transport{Protocols: only, DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, n, addr)
	}}
}

// bystanders1505 returns how many of n new HTTP/1.1 connections, each asking
// /ping, were not answered with a 200 within wait.
func bystanders1505(addr string, n int, wait time.Duration) int {
	var unanswered atomic.Int32
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl := &http.Client{Timeout: wait, Transport: &http.Transport{DisableKeepAlives: true}}
			resp, err := cl.Get("http://" + addr + "/ping")
			if err != nil {
				unanswered.Add(1)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 200 {
				unanswered.Add(1)
			}
		}()
	}
	wg.Wait()
	return int(unanswered.Load())
}

// answer1505 is what an h2c client got for GET /events: the status line and
// headers, and the body to its end.
type answer1505 struct {
	status int
	proto  int
	ctype  string
	body   string
	err    error
}

// getH2C1505 asks GET /events over h2c on a new connection and reads the whole
// response, giving up after wait.
func getH2C1505(addr string, wait time.Duration) answer1505 {
	tr := h2cTransport1505(addr)
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/events", nil)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return answer1505{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return answer1505{status: resp.StatusCode, proto: resp.ProtoMajor, ctype: resp.Header.Get("Content-Type"), body: string(body), err: err}
}

// loopCells1505 is the engines and AsyncHandlers settings the cells run on:
// the native engines, io_uring only where the kernel has it.
type loopCell1505 struct {
	name  string
	eng   celeris.EngineType
	async bool
}

func loopCells1505(t *testing.T) []loopCell1505 {
	t.Helper()
	var cells []loopCell1505
	type eng struct {
		name string
		kind celeris.EngineType
	}
	engs := []eng{{"epoll", celeris.Epoll}}
	if ok, p := keptProbeIOUring(t); ok {
		engs = append(engs, eng{"io_uring", celeris.IOUring})
	} else {
		t.Logf("io_uring tier=%s kernel=%s: the io_uring cells are not run (no usable ring on this kernel)", p.IOUringTier, p.KernelVersion)
	}
	engs = append(engs, eng{"adaptive", celeris.Adaptive})
	for _, e := range engs {
		cells = append(cells,
			loopCell1505{e.name + "/AsyncHandlers=off", e.kind, false},
			loopCell1505{e.name + "/AsyncHandlers=on", e.kind, true})
	}
	return cells
}

// TestSSEOverH2CInlineRouteIsRefusedNotHeld1505: an SSE stream over h2c that
// would run on the loop (inlineRoutes1505) is refused, whatever AsyncHandlers
// says, the first time and every time after. Before the refusal: the handler ran
// on the loop, the loop's share of the bystanders was not answered while it ran,
// and the client had no header until the stream ended.
func TestSSEOverH2CInlineRouteIsRefusedNotHeld1505(t *testing.T) {
	for _, kind := range inlineRoutes1505 {
		for _, cell := range loopCells1505(t) {
			t.Run(kind+"/"+cell.name, func(t *testing.T) { refusedNotHeld1505(t, cell, kind) })
		}
	}
}

func refusedNotHeld1505(t *testing.T, cell loopCell1505, kind string) {
	r := startRig1505(t, celeris.Config{Engine: cell.eng, AsyncHandlers: cell.async}, kind)

	first := make(chan answer1505, 1)
	go func() { first <- getH2C1505(r.addr, 20*time.Second) }()

	// Either the handler started (the stream is open: before) or the
	// request was answered (after).
	var got *answer1505
	select {
	case <-r.started:
	case a := <-first:
		got = &a
	case <-time.After(10 * time.Second):
		t.Fatal("the handler did not start and the request was not answered within 10 s")
	}

	if n := bystanders1505(r.addr, 16, bystanderWait1505); n > 0 {
		t.Errorf("%d of 16 other connections were not answered within %v while the stream was open: the loop is held", n, bystanderWait1505)
	}
	r.releaseAll() // a held loop is let go, so the first request ends in either case
	if got == nil {
		select {
		case a := <-first:
			got = &a
		case <-time.After(15 * time.Second):
			t.Fatal("the first request was not answered within 15 s of the release")
		}
	}
	assertRefused1505(t, "first attempt", *got, r)

	// The second attempt, on a new connection. With AsyncHandlers off the
	// route is not timed, and it is refused the same way. With AsyncHandlers
	// on the adaptive classifier times every run of the route, and a first
	// refusal that took over 2 ms (a loaded runner, a slow logger) promotes
	// the route: the second stream is then served on the h2 worker pool for
	// the length of the promotion (5 s). That is correct, and it is not
	// something a test can order, so with AsyncHandlers on the second
	// attempt is either refused or served, and in both outcomes the route
	// warned once and the other connections are answered.
	second := getH2C1505(r.addr, 15*time.Second)
	if cell.async && second.err == nil && second.status == 200 {
		if second.proto != 2 || !strings.HasPrefix(second.ctype, "text/event-stream") ||
			!strings.HasPrefix(second.body, "data: hello") || r.opened.Load() != 1 {
			t.Errorf("second attempt served: HTTP/%d content-type %q body %q, %d handler runs; want an HTTP/2 event stream and 1 run",
				second.proto, second.ctype, second.body, r.opened.Load())
		}
	} else {
		assertRefused1505(t, "second attempt", second, r)
	}
	if n := len(r.logs.refusals()); n != 1 {
		t.Errorf("%d warnings for 2 attempts on one route, want 1: %q", n, r.logs.refusals())
	}
	if ws := r.logs.refusals(); len(ws) == 1 {
		if !strings.Contains(ws[0], "GET /events") || !strings.Contains(ws[0], ".Async()") {
			t.Errorf("the warning %q does not name the route or say .Async()", ws[0])
		}
		if got.body != ws[0] {
			t.Errorf("the error sent to the client is %q, want the warning's own sentence %q", got.body, ws[0])
		}
	}
	if n := bystanders1505(r.addr, 16, bystanderWait1505); n > 0 {
		t.Errorf("%d of 16 other connections were not answered after the refusals", n)
	}
}

// assertRefused1505 checks an answer that is the guard's: a plain 500 with the
// message, no header of a stream, and no run of the handler.
func assertRefused1505(t *testing.T, what string, a answer1505, r *rig1505) {
	t.Helper()
	if a.err != nil {
		t.Errorf("%s: %v", what, a.err)
		return
	}
	if a.proto != 2 || a.status != 500 {
		t.Errorf("%s: HTTP/%d status %d, want HTTP/2 500", what, a.proto, a.status)
	}
	if strings.HasPrefix(a.ctype, "text/event-stream") {
		t.Errorf("%s: the answer carries the header of a stream (content-type %q)", what, a.ctype)
	}
	if strings.Contains(a.body, "data:") {
		t.Errorf("%s: the body has an event: %q", what, a.body)
	}
	if !strings.Contains(a.body, "GET /events") || !strings.Contains(a.body, ".Async()") {
		t.Errorf("%s: the body %q does not name the route and say .Async()", what, a.body)
	}
	if n := r.opened.Load(); n != 0 {
		t.Errorf("%s: the SSE handler ran %d times, want 0", what, n)
	}
}

// TestSSEOverH2CSlowRefusalPromotesTheRoute1505: with AsyncHandlers on, the
// adaptive classifier times every run of an unmarked route, the refusal's too
// (here a wrapped SSE handler, which gets no mark of its own).
// A refusal run over 2 ms (here a logger that takes 50 ms for the warning) is
// a slow run like any other and promotes the route, and the streams of the next
// 5 s are served on the h2 worker pool. That is correct, and it is why the
// other cells do not assert that the second attempt is refused: whether a
// refusal crosses 2 ms depends on the runner. The delay here only lengthens the
// run, so this one cannot flake by being fast.
func TestSSEOverH2CSlowRefusalPromotesTheRoute1505(t *testing.T) {
	for _, cell := range loopCells1505(t) {
		if !cell.async {
			continue
		}
		t.Run(cell.name, func(t *testing.T) {
			r := startRigLog1505(t, celeris.Config{Engine: cell.eng, AsyncHandlers: true}, routeWrapped1505, &warnLog1505{delay: 50 * time.Millisecond})
			assertRefused1505(t, "first attempt", getH2C1505(r.addr, 15*time.Second), r)
			tr := h2cTransport1505(r.addr)
			defer tr.CloseIdleConnections()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+r.addr+"/events", nil)
			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatalf("second attempt: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			if resp.StatusCode != 200 || err != nil || !strings.HasPrefix(line, "data: hello") {
				t.Fatalf("second attempt after a slow refusal: status %d, first line %q, %v; want the stream, served on the pool", resp.StatusCode, line, err)
			}
			if n := bystanders1505(r.addr, 16, bystanderWait1505); n > 0 {
				t.Errorf("%d of 16 other connections were not answered while the promoted stream was open", n)
			}
			if n := len(r.logs.refusals()); n != 1 {
				t.Errorf("%d warnings, want 1: %q", n, r.logs.refusals())
			}
			r.releaseAll()
		})
	}
}

// TestSSEGuardWarnsOncePerSentinelNotPerMethod1505: SSE mounted as server-level
// middleware also runs on the chains of a request that matches no route, where
// the method is whatever token the client sent. Fifty different methods to a
// path with no route give one warning and one entry in the guard's dedupe set,
// which is bounded by the routes and the sentinels, not by what clients send.
func TestSSEGuardWarnsOncePerSentinelNotPerMethod1505(t *testing.T) {
	logs := &warnLog1505{}
	logger := slog.New(logs)
	_, addr := startPickedPing1104(t, celeris.Config{Engine: celeris.Epoll, Workers: 2, ShutdownTimeout: 2 * time.Second, Logger: logger}, func(s *celeris.Server) {
		s.Use(sse.New(sse.Config{
			HeartbeatInterval: -1,
			Skip:              func(c *celeris.Context) bool { return c.Path() == "/ping" },
			Handler:           func(c *sse.Client) {},
		}))
		ping1104(s)
	})
	tr := h2cTransport1505(addr)
	defer tr.CloseIdleConnections()
	for i := range 50 {
		req, _ := http.NewRequest("X"+strconv.Itoa(i), "http://"+addr+"/nope", nil)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("method X%d: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 500 || !strings.Contains(string(body), ".Async()") || strings.Contains(string(body), "X"+strconv.Itoa(i)+" ") {
			t.Fatalf("method X%d: status %d body %q, want the 500 of the guard without the client's method", i, resp.StatusCode, body)
		}
	}
	if n := len(logs.refusals()); n != 1 {
		t.Errorf("%d warnings for 50 methods on one sentinel, want 1: %q", n, logs.refusals())
	}
	if n := testhooks.LoopStreamWarnEntries(logger); n != 1 {
		t.Errorf("%d entries in the dedupe set for 50 methods on one sentinel, want 1", n)
	}
}

// TestSSEOverH2CRouteStreams1505: a route whose handler came from sse.New,
// with no mark or marked .Async(), runs its HTTP/2 stream on the h2 worker
// pool: the events reach the client while the stream is open, nothing is
// refused or warned, and the other connections are answered.
func TestSSEOverH2CRouteStreams1505(t *testing.T) {
	for _, kind := range []string{routePlain1505, routeAsync1505} {
		for _, cell := range loopCells1505(t) {
			t.Run(kind+"/"+cell.name, func(t *testing.T) { routeStreams1505(t, cell, kind) })
		}
	}
}

func routeStreams1505(t *testing.T, cell loopCell1505, kind string) {
	r := startRig1505(t, celeris.Config{Engine: cell.eng, AsyncHandlers: cell.async}, kind)
	tr := h2cTransport1505(r.addr)
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+r.addr+"/events", nil)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("no response head: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ProtoMajor != 2 || resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("HTTP/%d status %d content-type %q, want an HTTP/2 200 event stream", resp.ProtoMajor, resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "data: hello") {
		t.Fatalf("first line %q, %v; want the event while the stream is open", line, err)
	}
	if n := bystanders1505(r.addr, 16, bystanderWait1505); n > 0 {
		t.Errorf("%d of 16 other connections were not answered while the stream was open", n)
	}
	if ws := r.logs.refusals(); len(ws) != 0 {
		t.Errorf("a route that streams was warned about: %q", ws)
	}
	r.releaseAll()
	if _, err := io.Copy(io.Discard, br); err != nil {
		t.Errorf("the stream did not end cleanly after the handler returned: %v", err)
	}
}

// TestSSEOverH2COnStdStreams1505: the std engine has no event loop: an
// unmarked route streams over h2c, nothing is refused.
func TestSSEOverH2COnStdStreams1505(t *testing.T) {
	r := startRig1505(t, celeris.Config{Engine: celeris.Std}, routePlain1505)
	tr := h2cTransport1505(r.addr)
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+r.addr+"/events", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("no response head: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ProtoMajor != 2 || resp.StatusCode != 200 {
		t.Fatalf("HTTP/%d status %d, want an HTTP/2 200", resp.ProtoMajor, resp.StatusCode)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "data: hello") {
		t.Fatalf("first line %q, %v; want the event while the stream is open", line, err)
	}
	if ws := r.logs.refusals(); len(ws) != 0 {
		t.Errorf("std was warned about: %q", ws)
	}
	r.releaseAll()
}

// TestSSEOverHTTP1StreamsOnTheNativeEngines1505: over HTTP/1 the stream is
// handed to a goroutine (the engine has a detach hook), so an unmarked route
// streams and the loop is not held, with AsyncHandlers on and off.
func TestSSEOverHTTP1StreamsOnTheNativeEngines1505(t *testing.T) {
	for _, cell := range loopCells1505(t) {
		t.Run(cell.name, func(t *testing.T) {
			r := startRig1505(t, celeris.Config{Engine: cell.eng, AsyncHandlers: cell.async}, routePlain1505)
			cl := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+r.addr+"/events", nil)
			req.Header.Set("Accept", "text/event-stream")
			resp, err := cl.Do(req)
			if err != nil {
				t.Fatalf("no response head: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.ProtoMajor != 1 || resp.StatusCode != 200 {
				t.Fatalf("HTTP/%d status %d, want an HTTP/1 200", resp.ProtoMajor, resp.StatusCode)
			}
			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "data: hello") {
				t.Fatalf("first line %q, %v; want the event while the stream is open", line, err)
			}
			if n := bystanders1505(r.addr, 16, bystanderWait1505); n > 0 {
				t.Errorf("%d of 16 other connections were not answered while an HTTP/1 stream was open", n)
			}
			if ws := r.logs.refusals(); len(ws) != 0 {
				t.Errorf("HTTP/1 was warned about: %q", ws)
			}
			r.releaseAll()
		})
	}
}

// upgraded1505 is what a client that asked for the h2c upgrade got for stream 1.
type upgraded1505 struct {
	switched bool   // the 101 came
	status   string // :status of stream 1, "" when no HEADERS arrived
	ctype    string
	body     string
	err      error // why the read of stream 1 ended early, nil when its END_STREAM came or the headers did
}

func (u upgraded1505) String() string {
	return fmt.Sprintf("{101:%t stream 1 status:%q content-type:%q body:%q err:%v}", u.switched, u.status, u.ctype, u.body, u.err)
}

// upgradeAndRead1505 sends GET /events as an HTTP/1.1 request with
// Upgrade: h2c, reads the 101, then speaks HTTP/2: the preface and SETTINGS
// (the server's stream 1 is the request itself, answered on stream 1), and
// reads frames until the headers of stream 1 arrive, then its body to its end
// when end is true. wait bounds the whole read.
func upgradeAndRead1505(addr string, wait time.Duration, end bool) upgraded1505 {
	var out upgraded1505
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		out.err = err
		return out
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(wait))
	const req = "GET /events HTTP/1.1\r\n" +
		"Host: example.com\r\n" +
		"Accept: text/event-stream\r\n" +
		"Connection: Upgrade, HTTP2-Settings\r\n" +
		"Upgrade: h2c\r\n" +
		"HTTP2-Settings: AAMAAABkAAQAoAAAAAIAAAAA\r\n" +
		"\r\n"
	if _, err := io.WriteString(c, req); err != nil {
		out.err = err
		return out
	}
	br := bufio.NewReader(c)
	status, err := br.ReadString('\n')
	if err != nil {
		out.err = err
		return out
	}
	if !strings.HasPrefix(status, "HTTP/1.1 101") {
		out.err = &net.OpError{Op: "read", Err: io.ErrUnexpectedEOF}
		out.status = strings.TrimSpace(status)
		return out
	}
	out.switched = true
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			out.err = err
			return out
		}
		if line == "\r\n" {
			break
		}
	}
	var pre bytes.Buffer
	pre.WriteString(http2.ClientPreface)
	fw := http2.NewFramer(&pre, nil)
	if err := fw.WriteSettings(); err != nil {
		out.err = err
		return out
	}
	if _, err := c.Write(pre.Bytes()); err != nil {
		out.err = err
		return out
	}
	fr := http2.NewFramer(io.Discard, br)
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	wfr := http2.NewFramer(c, nil)
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			out.err = err
			return out
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = wfr.WriteSettingsAck()
			}
		case *http2.MetaHeadersFrame:
			if f.StreamID != 1 {
				continue
			}
			out.status = f.PseudoValue("status")
			for _, h := range f.RegularFields() {
				if h.Name == "content-type" {
					out.ctype = h.Value
				}
			}
			if !end || f.StreamEnded() {
				return out
			}
		case *http2.DataFrame:
			if f.StreamID == 1 {
				out.body += string(f.Data())
				if f.StreamEnded() {
					return out
				}
			}
		}
	}
}

// TestSSEOverH2CUpgrade1505: the request that asks for the h2c upgrade (an
// HTTP/1.1 request with Upgrade: h2c) becomes stream 1 of the HTTP/2 connection
// the engine switches to, and the stream is dispatched as any other: an sse.New
// route, marked or not, streams it; a wrapped handler runs on the loop, and it
// is refused with the same 500, one Warn for the route.
func TestSSEOverH2CUpgrade1505(t *testing.T) {
	for _, cell := range loopCells1505(t) {
		t.Run(cell.name+"/wrapped", func(t *testing.T) {
			r := startRig1505(t, celeris.Config{Engine: cell.eng, AsyncHandlers: cell.async}, routeWrapped1505)
			got := upgradeAndRead1505(r.addr, 15*time.Second, true)
			t.Logf("upgrade, wrapped handler: %+v", got)
			if !got.switched || got.status != "500" || strings.HasPrefix(got.ctype, "text/event-stream") ||
				!strings.Contains(got.body, ".Async()") || r.opened.Load() != 0 {
				t.Errorf("want the 101 and then stream 1 refused with a 500 that says .Async() and no run of the handler; got %+v, %d runs", got, r.opened.Load())
			}
			if n := len(r.logs.refusals()); n != 1 {
				t.Errorf("%d warnings, want 1: %q", n, r.logs.refusals())
			}
			if n := bystanders1505(r.addr, 16, bystanderWait1505); n > 0 {
				t.Errorf("%d of 16 other connections were not answered after the refusal", n)
			}
		})
		for _, kind := range []string{routePlain1505, routeAsync1505} {
			t.Run(cell.name+"/"+kind, func(t *testing.T) {
				r := startRig1505(t, celeris.Config{Engine: cell.eng, AsyncHandlers: cell.async}, kind)
				got := upgradeAndRead1505(r.addr, 15*time.Second, false)
				t.Logf("upgrade, %s route: %+v", kind, got)
				// The head goes out before the handler runs (the middleware flushes it
				// first), so the run is waited for, not read off the counter.
				select {
				case <-r.started:
				case <-time.After(10 * time.Second):
				}
				if !got.switched || got.status != "200" || !strings.HasPrefix(got.ctype, "text/event-stream") || r.opened.Load() != 1 {
					t.Errorf("want the 101 and then the head of a stream on stream 1 while the handler runs; got %+v, %d runs", got, r.opened.Load())
				}
				if n := bystanders1505(r.addr, 16, bystanderWait1505); n > 0 {
					t.Errorf("%d of 16 other connections were not answered while the upgraded stream was open", n)
				}
				r.releaseAll()
			})
		}
	}
}

// openH2C1505 opens GET /events over h2c and reads the first event, failing the
// test when the stream does not start. The caller's cancel ends the request.
func openH2C1505(t *testing.T, r *rig1505) (*bufio.Reader, context.CancelFunc) {
	t.Helper()
	tr := h2cTransport1505(r.addr)
	t.Cleanup(tr.CloseIdleConnections)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+r.addr+"/events", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("no response head: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if resp.StatusCode != 200 || err != nil || !strings.HasPrefix(line, "data: hello") {
		t.Fatalf("status %d, first line %q, %v; want the event while the stream is open", resp.StatusCode, line, err)
	}
	return br, cancel
}

// waitEnded1505 waits for the SSE handler of the one stream to return.
func waitEnded1505(t *testing.T, r *rig1505, after string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); r.ended.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the SSE handler did not return within 10 s of %s", after)
		}
	}
}

// TestSSEOverH2CClientGoneAndShutdownEndTheStream1505: a stream on the h2
// worker pool of a server that is otherwise synchronous (no .Async() route,
// AsyncHandlers off) ends as one of an async server does: when its client
// cancels it, and when the server shuts down.
func TestSSEOverH2CClientGoneAndShutdownEndTheStream1505(t *testing.T) {
	for _, kind := range []string{routePlain1505, routeAsync1505} {
		for _, cell := range loopCells1505(t) {
			t.Run(kind+"/"+cell.name+"/client-gone", func(t *testing.T) {
				r := startRig1505(t, celeris.Config{Engine: cell.eng, AsyncHandlers: cell.async}, kind)
				_, cancel := openH2C1505(t, r)
				cancel()
				waitEnded1505(t, r, "the client's cancel")
			})
			t.Run(kind+"/"+cell.name+"/shutdown", func(t *testing.T) {
				r := startRig1505(t, celeris.Config{Engine: cell.eng, AsyncHandlers: cell.async}, kind)
				openH2C1505(t, r)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				began := time.Now()
				err := r.srv.Shutdown(ctx)
				t.Logf("Shutdown returned after %v: %v", time.Since(began).Round(time.Millisecond), err)
				waitEnded1505(t, r, "Shutdown")
			})
		}
	}
}

// TestSSEOnlyRouteLeavesTheServerSync1505: an sse.New route with no mark changes
// the dispatch of its own HTTP/2 streams and nothing else: the server does not
// report async handlers and counts no async route, so HTTP/1 and the other
// routes run as on a server with no SSE route.
func TestSSEOnlyRouteLeavesTheServerSync1505(t *testing.T) {
	for _, cell := range loopCells1505(t) {
		if cell.async {
			continue
		}
		t.Run(cell.name, func(t *testing.T) {
			r := startRig1505(t, celeris.Config{Engine: cell.eng}, routePlain1505)
			if r.srv.AsyncHandlers() {
				t.Error("Server.AsyncHandlers() is true on a server whose only special route is an sse.New one")
			}
			info := r.srv.EngineInfo()
			if info == nil {
				t.Fatal("no engine info")
			}
			if n := info.Metrics.AsyncRoutes; n != 0 {
				t.Errorf("Metrics.AsyncRoutes = %d, want 0", n)
			}
		})
	}
}

// TestSSEOverH2CMarkFollowsRegistration1505: what gets the mark is the route's
// own handler, read when the route is registered: every sse.New handler, on a
// static, parameter, catch-all, group or Any route, behind middleware too, and
// not a function of the user's that calls one. Registering the route again
// replaces the answer with the new handler's.
func TestSSEOverH2CMarkFollowsRegistration1505(t *testing.T) {
	newEvents := func() celeris.HandlerFunc {
		return sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) { _ = c.Send(sse.Event{Data: "hello"}) }})
	}
	wrapped := func() celeris.HandlerFunc {
		h := newEvents()
		return func(c *celeris.Context) error { return h(c) }
	}
	pass := func(c *celeris.Context) error { return c.Next() }
	for _, cell := range loopCells1505(t) {
		t.Run(cell.name, func(t *testing.T) {
			logs := &warnLog1505{}
			_, addr := startPickedPing1104(t, celeris.Config{Engine: cell.eng, AsyncHandlers: cell.async, Workers: 2, ShutdownTimeout: 2 * time.Second, Logger: slog.New(logs)}, func(s *celeris.Server) {
				s.GET("/static", newEvents())
				s.GET("/second", newEvents())
				s.GET("/param/:id/events", newEvents())
				s.GET("/all/*rest", newEvents())
				s.Group("/group", pass).GET("/events", newEvents())
				s.Any("/any", newEvents())
				s.GET("/behind", pass, newEvents())
				s.GET("/used", newEvents()).Use(pass)
				s.GET("/wrapped", wrapped())
				s.GET("/replaced", newEvents())
				s.GET("/replaced", wrapped())
				s.GET("/restored", wrapped())
				s.GET("/restored", newEvents())
				s.GET("/syncthenasync", newEvents()).Sync().Async()
				ping1104(s)
			})
			tr := h2cTransport1505(addr)
			defer tr.CloseIdleConnections()
			ask := func(method, path string, streams bool) {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				req, _ := http.NewRequestWithContext(ctx, method, "http://"+addr+path, nil)
				resp, err := tr.RoundTrip(req)
				if err != nil {
					t.Errorf("%s %s: %v", method, path, err)
					return
				}
				defer func() { _ = resp.Body.Close() }()
				body, err := io.ReadAll(resp.Body)
				if streams {
					if err != nil || resp.ProtoMajor != 2 || resp.StatusCode != 200 || !strings.HasPrefix(string(body), "data: hello") {
						t.Errorf("%s %s: HTTP/%d status %d body %q %v; want the stream", method, path, resp.ProtoMajor, resp.StatusCode, body, err)
					}
				} else if resp.StatusCode != 500 || !strings.Contains(string(body), ".Async()") {
					t.Errorf("%s %s: status %d body %q; want the refusal", method, path, resp.StatusCode, body)
				}
			}
			for _, path := range []string{"/static", "/static?x=1", "/second", "/param/7/events", "/all/a/b", "/group/events", "/any", "/behind", "/used", "/restored", "/syncthenasync"} {
				ask("GET", path, true)
			}
			ask("POST", "/any", true)
			ask("GET", "/wrapped", false)
			ask("GET", "/replaced", false)
		})
	}
}
