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
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ---- from busy_poll_optin_test.go ----

// SO_BUSY_POLL is opt-in (celeris#1036): Config.SocketBusyPoll
// reaches the engines through toResourceConfig, unset is off, and a value the
// kernel cannot take is a start error (prepare), not a silent no-op.

func TestSocketBusyPollWiring(t *testing.T) {
	if got := (Config{}).toResourceConfig().WithDefaults().Resources.Resolve().SocketBusyPoll; got != 0 {
		t.Errorf("an unset Config resolves SocketBusyPoll to %v, want 0 (off)", got)
	}
	const want = 37 * time.Microsecond
	rc := Config{SocketBusyPoll: want}.toResourceConfig().WithDefaults()
	if got := rc.Resources.Resolve().SocketBusyPoll; got != want {
		t.Errorf("Config.SocketBusyPoll %v resolves to %v through toResourceConfig", want, got)
	}
}

// TestSocketBusyPollRejectedValues goes through Server.prepare (what Start runs), so it also
// proves toResourceConfig hands the raw value to Validate (a negative one
// dropped by a "> 0" guard, as SocketRecvBuf's is, would pass).
func TestSocketBusyPollRejectedValues(t *testing.T) {
	for _, d := range []time.Duration{-1, -time.Microsecond, 100 * time.Nanosecond} {
		s := New(Config{Engine: Std, Addr: "127.0.0.1:0", SocketBusyPoll: d})
		_, err := s.prepare()
		if err == nil {
			t.Errorf("SocketBusyPoll %v: the server was prepared", d)
			continue
		}
		if !strings.Contains(err.Error(), "config validation") || !strings.Contains(err.Error(), "socketBusyPoll") {
			t.Errorf("SocketBusyPoll %v: error %q does not name config validation and socketBusyPoll", d, err)
		}
	}
}

// ---- from busy_poll_server_1228_test.go ----

// celeris#1228: Server.SocketBusyPoll is what a driver opened WithEngine(srv)
// takes as its SO_BUSY_POLL budget. It is the resolved Config.SocketBusyPoll of
// a native engine, 0 (off) by default, and 0 for the std engine, which ignores
// the option. It does not need the server to be started.
func TestServerSocketBusyPoll(t *testing.T) {
	const d = 37 * time.Microsecond
	for _, tc := range []struct {
		name string
		cfg  Config
		want time.Duration
	}{
		{"default engine, unset", Config{}, 0},
		{"epoll, unset", Config{Engine: Epoll}, 0},
		{"epoll", Config{Engine: Epoll, SocketBusyPoll: d}, d},
		{"io_uring", Config{Engine: IOUring, SocketBusyPoll: d}, d},
		{"adaptive", Config{Engine: Adaptive, SocketBusyPoll: d}, d},
		{"std ignores it", Config{Engine: Std, SocketBusyPoll: d}, 0},
		{"negative is off", Config{Engine: Epoll, SocketBusyPoll: -d}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := New(tc.cfg).SocketBusyPoll(); got != tc.want {
				t.Errorf("SocketBusyPoll() = %v, want %v", got, tc.want)
			}
		})
	}
}

// ---- from server_async_test.go ----

// startMixedAsyncServer starts a std-engine server on a random loopback
// port with a mix of sync and async routes, returning the base URL and a
// shutdown func. The std engine runs every request on a net/http goroutine,
// so .Async() is a documented no-op there — this test proves the per-route
// API is wired end-to-end and harmless (correct responses) regardless of
// the flag. The dispatch differential itself is covered by the H2 processor
// tests (per-stream) and the probatorium cluster matrix (iouring/epoll).
func startMixedAsyncServer(t *testing.T, cfg Config) (string, func()) {
	t.Helper()
	cfg.Engine = Std
	s := New(cfg)

	// Sync route (inherits server default when AsyncHandlers=false).
	s.GET("/cpu", func(c *Context) error { return c.String(http.StatusOK, "cpu") })
	// Explicit async route.
	s.GET("/db", func(c *Context) error { return c.String(http.StatusOK, "db") }).Async()
	// Explicit sync override (only meaningful when default is async).
	s.GET("/cached", func(c *Context) error { return c.String(http.StatusOK, "cached") }).Sync()
	// Param + async.
	s.GET("/users/:id", func(c *Context) error {
		return c.String(http.StatusOK, "user:%s", c.Param("id"))
	}).Async()
	// Group async + per-route override inside it.
	api := s.Group("/api").Async()
	api.GET("/products", func(c *Context) error { return c.String(http.StatusOK, "products") })
	api.GET("/static", func(c *Context) error { return c.String(http.StatusOK, "static") }).Sync()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.StartWithListener(ln) }()

	// Fails at once with Start's error if Start returns before the server
	// is ready (celeris#706).
	base := "http://" + waitServerStarted(t, s, done, 5*time.Second)
	return base, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	}
}

func getBody(t *testing.T, url string) (int, string) {
	t.Helper()
	code, body, err := getBodyErr(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return code, body
}

// getBodyErr is getBody without t, for calls from a goroutine (t.Fatalf must
// run on the test goroutine).
func getBodyErr(url string) (int, string, error) {
	// Bounded: a server that stops answering fails the test, not the job.
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(url)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

// TestServerMixedAsync_CorrectResponses verifies every route shape
// (sync, async, sync-override, param-async, group-async, group-override)
// returns the right body on a sync-default server.
func TestServerMixedAsync_CorrectResponses(t *testing.T) {
	base, stop := startMixedAsyncServer(t, Config{AsyncHandlers: false})
	defer stop()

	cases := []struct{ path, want string }{
		{"/cpu", "cpu"},
		{"/db", "db"},
		{"/cached", "cached"},
		{"/users/42", "user:42"},
		{"/api/products", "products"},
		{"/api/static", "static"},
	}
	for _, tc := range cases {
		code, body := getBody(t, base+tc.path)
		if code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", tc.path, code)
		}
		if body != tc.want {
			t.Errorf("%s: body %q, want %q", tc.path, body, tc.want)
		}
	}
}

// TestServerMixedAsync_AsyncDefault verifies the same route surface on an
// async-default server (Config.AsyncHandlers=true) still returns correct
// responses, including the .Sync() overrides.
func TestServerMixedAsync_AsyncDefault(t *testing.T) {
	base, stop := startMixedAsyncServer(t, Config{AsyncHandlers: true})
	defer stop()

	for _, tc := range []struct{ path, want string }{
		{"/cpu", "cpu"}, {"/db", "db"}, {"/cached", "cached"},
		{"/users/7", "user:7"}, {"/api/products", "products"}, {"/api/static", "static"},
	} {
		code, body := getBody(t, base+tc.path)
		if code != http.StatusOK || body != tc.want {
			t.Errorf("%s: got (%d,%q), want (200,%q)", tc.path, code, body, tc.want)
		}
	}
}

// TestServerMixedAsync_ConcurrentNoCrosstalk hammers sync + async routes
// concurrently on the same server and asserts no response cross-talk
// (every request gets exactly its route's body). Guards against shared
// per-request state bleeding across the sync/async dispatch boundary.
func TestServerMixedAsync_ConcurrentNoCrosstalk(t *testing.T) {
	base, stop := startMixedAsyncServer(t, Config{AsyncHandlers: false})
	defer stop()

	routes := []struct{ path, want string }{
		{"/cpu", "cpu"}, {"/db", "db"}, {"/users/99", "user:99"},
		{"/api/products", "products"}, {"/api/static", "static"},
	}
	var wg sync.WaitGroup
	var mismatches atomic.Int64
	var errOnce sync.Once
	var firstErr error
	// At most 32 requests in flight. 200 dials at once overflowed the darwin
	// listen backlog, and the kernel reset some of them (celeris#890 item 53).
	slots := make(chan struct{}, 32)
	for i := 0; i < 200; i++ {
		wg.Add(1)
		slots <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-slots }()
			tc := routes[i%len(routes)]
			code, body, err := getBodyErr(base + tc.path)
			if err != nil {
				errOnce.Do(func() { firstErr = err })
			}
			if err != nil || code != http.StatusOK || body != tc.want {
				mismatches.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if n := mismatches.Load(); n != 0 {
		t.Fatalf("%d concurrent responses mismatched their route (first transport error: %v)", n, firstErr)
	}
}

// TestServerMixedAsync_KeepAliveMixedRoutes reuses a single keep-alive
// connection across sync and async routes (the case that, on iouring/epoll,
// exercises a conn touching both dispatch modes) and asserts ordering +
// correctness.
func TestServerMixedAsync_KeepAliveMixedRoutes(t *testing.T) {
	base, stop := startMixedAsyncServer(t, Config{AsyncHandlers: false})
	defer stop()

	// Single connection, disable keep-alive pooling churn.
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
	seq := []struct{ path, want string }{
		{"/cpu", "cpu"}, {"/db", "db"}, {"/cpu", "cpu"},
		{"/users/1", "user:1"}, {"/api/static", "static"}, {"/api/products", "products"},
	}
	for i := 0; i < 3; i++ {
		for _, tc := range seq {
			resp, err := client.Get(base + tc.path)
			if err != nil {
				t.Fatalf("iter %d %s: %v", i, tc.path, err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(b) != tc.want {
				t.Fatalf("iter %d %s: got (%d,%q), want (200,%q)", i, tc.path, resp.StatusCode, string(b), tc.want)
			}
		}
	}
	_ = fmt.Sprint
}

// ---- from server_start_wait_706_test.go ----

// waitServerStarted waits until s, whose Start runs in a goroutine that sends
// Start's error on done, accepts connections at its own address, and returns
// that address.
//
// A Start that returns before the server is ready means it never will be, so
// waitServerStarted fails at once with Start's error instead of polling out
// the timeout and reporting a bare "not ready" that reads the same as a hang
// (celeris#706). It puts the error back for the caller's shutdown, which may
// receive from done too: done must be buffered, and Start sends on it once.
// It probes s.Addr(), which only a server that started reports, rather than
// the listener the caller handed over: the engines close and rebind that
// listener, and a Start that fails before any engine runs closes it
// (celeris#737), so a dial of it fails until the deadline and says nothing
// about why.
func waitServerStarted(tb testing.TB, s *Server, done chan error, timeout time.Duration) string {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for {
		select {
		case err := <-done:
			done <- err
			tb.Fatalf("server stopped before it was ready: Start returned %v", err)
			return ""
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), 100*time.Millisecond); err == nil {
				_ = c.Close()
				return a.String()
			}
		}
		if !time.Now().Before(deadline) {
			tb.Fatalf("server not ready within %v, and Start has not returned", timeout)
			return ""
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fatalRecorder706 is a testing.TB whose Fatal and Fatalf record the message
// and end the calling goroutine, as t.Fatal ends a test's, without failing
// the test that owns it. Everything else goes to the embedded TB.
type fatalRecorder706 struct {
	testing.TB
	mu     sync.Mutex
	msg    string
	failed bool
}

func (f *fatalRecorder706) Fatal(args ...any) { f.record(fmt.Sprint(args...)) }

func (f *fatalRecorder706) Fatalf(format string, args ...any) {
	f.record(fmt.Sprintf(format, args...))
}

func (f *fatalRecorder706) record(msg string) {
	f.mu.Lock()
	f.msg, f.failed = msg, true
	f.mu.Unlock()
	runtime.Goexit()
}

// TestWaitServerStartedFailsFastOnStartError pins waitServerStarted's
// handling of a Start that returns before the server is ready (celeris#706):
// it fails at once with Start's error, and leaves that error in done for the
// caller's shutdown. The engine type is one no engine factory knows, so
// Start fails at once with "unknown engine type".
func TestWaitServerStartedFailsFastOnStartError(t *testing.T) {
	s := New(Config{Engine: EngineType(250)})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	defer func() { _ = s.Shutdown(context.Background()) }()
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(context.Background(), ln) }()

	rec := &fatalRecorder706{TB: t}
	start := time.Now()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		waitServerStarted(rec, s, done, 30*time.Second)
	}()
	select {
	case <-exited:
	case <-time.After(90 * time.Second):
		t.Fatal("harness: waitServerStarted neither returned nor failed within 90 s")
	}
	elapsed := time.Since(start)
	rec.mu.Lock()
	msg, failed := rec.msg, rec.failed
	rec.mu.Unlock()
	t.Logf("MW706WAIT helper=waitServerStarted failed=%v after=%v msg=%q", failed, elapsed.Round(time.Millisecond), msg)
	if !failed {
		t.Fatal("waitServerStarted reported ready a server whose Start failed")
	}
	if !strings.Contains(msg, "unknown engine type") || elapsed > 5*time.Second {
		t.Fatalf("waitServerStarted failed after %v with %q; want Start's own error (unknown engine type), reported as soon as Start returns", elapsed.Round(time.Millisecond), msg)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "unknown engine type") {
			t.Fatalf("done holds %v after waitServerStarted, want Start's error", err)
		}
	default:
		t.Fatal("waitServerStarted consumed Start's error: a caller's shutdown receiving from done would block for good")
	}
}

// ---- from server_test.go ----

func TestServerEngineInfo(t *testing.T) {
	s := New(Config{})

	// Not started — should be nil.
	if s.EngineInfo() != nil {
		t.Fatal("expected nil EngineInfo before start")
	}

	// Simulate engine set.
	var fe engine.Engine = &fakeEngine{}
	s.engineRef.Store(&fe)
	info := s.EngineInfo()
	if info == nil || info.Type != Std {
		t.Fatalf("expected non-nil EngineInfo of type Std, got %+v", info)
	}
}

func TestNewServer(t *testing.T) {
	s := New(Config{Addr: ":9090"})
	if s == nil || s.config.Addr != ":9090" {
		t.Fatalf("expected non-nil server with addr :9090, got %+v", s)
	}
}

func TestServerRouting(t *testing.T) {
	s := New(Config{})
	s.GET("/hello", func(c *Context) error {
		return c.String(200, "hello")
	})
	s.POST("/echo", func(c *Context) error {
		return c.Blob(200, "text/plain", c.Body())
	})

	adapter := &routerAdapter{server: s}

	// Test GET /hello.
	st, rw := newTestStream("GET", "/hello")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "hello" {
		t.Fatalf("expected 200 hello, got %d %s", rw.status, string(rw.body))
	}
	st.Release()

	// Test POST /echo.
	st2, rw2 := newTestStream("POST", "/echo")
	st2.GetBuf().Write([]byte("payload"))
	if err := adapter.HandleStream(context.Background(), st2); err != nil {
		t.Fatal(err)
	}
	if rw2.status != 200 || string(rw2.body) != "payload" {
		t.Fatalf("expected 200 payload, got %d %s", rw2.status, string(rw2.body))
	}
	st2.Release()
}

func TestServerNotFound(t *testing.T) {
	s := New(Config{})
	s.GET("/exists", func(c *Context) error {
		return c.String(200, "ok")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/missing")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 404 {
		t.Fatalf("expected 404, got %d", rw.status)
	}
	st.Release()
}

func TestServerMiddleware(t *testing.T) {
	s := New(Config{})
	order := ""
	s.Use(func(c *Context) error {
		order += "A"
		_ = c.Next()
		order += "C"
		return nil
	})
	s.GET("/test", func(c *Context) error {
		order += "B"
		return c.String(200, "ok")
	})

	adapter := &routerAdapter{server: s}

	st, _ := newTestStream("GET", "/test")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if order != "ABC" {
		t.Fatalf("expected ABC, got %s", order)
	}
	st.Release()
}

func TestServerGroups(t *testing.T) {
	s := New(Config{})

	api := s.Group("/api")
	api.GET("/users", func(c *Context) error {
		return c.String(200, "users")
	})

	v2 := api.Group("/v2")
	v2.GET("/items", func(c *Context) error {
		return c.String(200, "v2 items")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/api/users")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "users" {
		t.Fatalf("expected 200 users, got %d %s", rw.status, string(rw.body))
	}
	st.Release()

	st2, rw2 := newTestStream("GET", "/api/v2/items")
	if err := adapter.HandleStream(context.Background(), st2); err != nil {
		t.Fatal(err)
	}
	if rw2.status != 200 || string(rw2.body) != "v2 items" {
		t.Fatalf("expected 200 v2 items, got %d %s", rw2.status, string(rw2.body))
	}
	st2.Release()
}

func TestServerParamsViaHandler(t *testing.T) {
	s := New(Config{})
	s.GET("/users/:id", func(c *Context) error {
		return c.String(200, "user-%s", c.Param("id"))
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/users/42")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "user-42" {
		t.Fatalf("expected 200 user-42, got %d %s", rw.status, string(rw.body))
	}
	st.Release()
}

func TestServerHandlerInterface(_ *testing.T) {
	s := New(Config{})
	s.GET("/ping", func(c *Context) error {
		return c.String(200, "pong")
	})

	adapter := &routerAdapter{server: s}
	var _ stream.Handler = adapter // compile-time check
}

func TestServerCustomNotFound(t *testing.T) {
	s := New(Config{})
	s.GET("/exists", func(c *Context) error {
		return c.String(200, "ok")
	})
	s.NotFound(func(c *Context) error {
		return c.JSON(404, map[string]string{"error": "custom not found"})
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/missing")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 404 {
		t.Fatalf("expected 404, got %d", rw.status)
	}
	if !contains(rw.body, "custom not found") {
		t.Fatalf("expected custom response, got %s", string(rw.body))
	}
	st.Release()
}

func TestServerMethodNotAllowed(t *testing.T) {
	s := New(Config{})
	s.GET("/resource", func(c *Context) error {
		return c.String(200, "get")
	})
	s.POST("/resource", func(c *Context) error {
		return c.String(200, "post")
	})

	adapter := &routerAdapter{server: s}

	// DELETE /resource should return 405.
	st, rw := newTestStream("DELETE", "/resource")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 405 {
		t.Fatalf("expected 405, got %d", rw.status)
	}

	// Verify Allow header is present.
	var allowHeader string
	for _, h := range rw.headers {
		if h[0] == "allow" {
			allowHeader = h[1]
			break
		}
	}
	if allowHeader == "" {
		t.Fatal("expected Allow header")
	}
	if !containsStr(allowHeader, "GET") || !containsStr(allowHeader, "POST") {
		t.Fatalf("expected Allow to contain GET and POST, got %s", allowHeader)
	}
	st.Release()
}

func TestServerCustomMethodNotAllowed(t *testing.T) {
	s := New(Config{})
	s.GET("/resource", func(c *Context) error {
		return c.String(200, "ok")
	})
	s.MethodNotAllowed(func(c *Context) error {
		return c.JSON(405, map[string]string{"error": "custom method not allowed"})
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("POST", "/resource")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 405 {
		t.Fatalf("expected 405, got %d", rw.status)
	}
	if !contains(rw.body, "custom method not allowed") {
		t.Fatalf("expected custom response, got %s", string(rw.body))
	}
	st.Release()
}

func TestServerDoubleStart(t *testing.T) {
	s := New(Config{Addr: ":9091"})
	s.GET("/ping", func(c *Context) error {
		return c.String(200, "pong")
	})

	// Simulate engine already set by firing the startOnce.
	s.startOnce.Do(func() {
		var fe engine.Engine = &fakeEngine{}
		s.engineRef.Store(&fe)
	})

	err := s.Start()
	if err == nil {
		t.Fatal("expected error on double start")
	}
	if !containsStr(err.Error(), "already started") {
		t.Fatalf("expected 'already started' error, got %v", err)
	}
}

func TestServerPanicRecovery(t *testing.T) {
	s := New(Config{})
	s.GET("/panic", func(_ *Context) error {
		panic("handler panic")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/panic")
	// Should not panic — caught by safety net.
	err := adapter.HandleStream(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if rw.status != 500 {
		t.Fatalf("expected 500, got %d", rw.status)
	}
	st.Release()
}

func TestServerStatusCodeAfterHandler(t *testing.T) {
	s := New(Config{})
	var capturedStatus int
	s.Use(func(c *Context) error {
		_ = c.Next()
		capturedStatus = c.StatusCode()
		return nil
	})
	s.GET("/test", func(c *Context) error {
		return c.String(201, "created")
	})

	adapter := &routerAdapter{server: s}

	st, _ := newTestStream("GET", "/test")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if capturedStatus != 201 {
		t.Fatalf("expected middleware to see status 201, got %d", capturedStatus)
	}
	st.Release()
}

// helpers

func contains(b []byte, sub string) bool {
	return containsStr(string(b), sub)
}

func containsStr(s, sub string) bool {
	return len(s) >= len(sub) && searchStr(s, sub)
}

func searchStr(s, sub string) bool {
	for i := range len(s) - len(sub) + 1 {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestServerRouteReturnsRoute(t *testing.T) {
	s := New(Config{})
	route := s.GET("/users/:id", func(c *Context) error {
		return c.String(200, "ok")
	})
	if route == nil {
		t.Fatal("expected non-nil Route")
	}
	// Name should be chainable and return the same route.
	named := route.Name("user-by-id")
	if named != route {
		t.Fatal("expected Name to return same Route")
	}
}

func TestGroupRouteReturnsRoute(t *testing.T) {
	s := New(Config{})
	api := s.Group("/api")
	route := api.GET("/items", func(c *Context) error {
		return c.String(200, "items")
	})
	if route == nil {
		t.Fatal("expected non-nil Route from group")
	}
}

func TestServerHTTPErrorResponse(t *testing.T) {
	s := New(Config{})
	s.GET("/err", func(_ *Context) error {
		return NewHTTPError(422, "validation failed")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/err")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 422 {
		t.Fatalf("expected 422, got %d", rw.status)
	}
	if string(rw.body) != "validation failed" {
		t.Fatalf("expected 'validation failed', got '%s'", string(rw.body))
	}
	st.Release()
}

func TestServerBareErrorResponse(t *testing.T) {
	s := New(Config{})
	s.GET("/err", func(_ *Context) error {
		return fmt.Errorf("something broke")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/err")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 500 {
		t.Fatalf("expected 500, got %d", rw.status)
	}
	if string(rw.body) != "Internal Server Error" {
		t.Fatalf("expected 'Internal Server Error', got '%s'", string(rw.body))
	}
	st.Release()
}

func TestServerMiddlewareErrorHandling(t *testing.T) {
	s := New(Config{})
	s.Use(func(c *Context) error {
		err := c.Next()
		if err != nil {
			// Middleware handles the error — returns nil to prevent safety net.
			return c.JSON(400, map[string]string{"error": err.Error()})
		}
		return nil
	})
	s.GET("/fail", func(_ *Context) error {
		return NewHTTPError(400, "bad request")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/fail")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 400 {
		t.Fatalf("expected 400, got %d", rw.status)
	}
	if !contains(rw.body, "bad request") {
		t.Fatalf("expected error message in body, got '%s'", string(rw.body))
	}
	st.Release()
}

// fakeEngine implements engine.Engine for testing double-start guard.
type fakeEngine struct{}

func (e *fakeEngine) Listen(_ context.Context) error   { return nil }
func (e *fakeEngine) Shutdown(_ context.Context) error { return nil }
func (e *fakeEngine) Metrics() engine.EngineMetrics    { return engine.EngineMetrics{} }
func (e *fakeEngine) Type() engine.EngineType          { return engine.Std }
func (e *fakeEngine) Addr() net.Addr                   { return nil }

func TestServerAny(t *testing.T) {
	s := New(Config{})
	routes := s.Any("/any", func(c *Context) error {
		return c.String(200, "%s", c.Method())
	})

	// Any must return one Route per method.
	if len(routes) != 7 {
		t.Fatalf("expected 7 routes, got %d", len(routes))
	}
	for i, r := range routes {
		if r == nil {
			t.Fatalf("route[%d] is nil", i)
		}
	}

	adapter := &routerAdapter{server: s}

	for _, method := range []string{"GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS"} {
		st, rw := newTestStream(method, "/any")
		if err := adapter.HandleStream(context.Background(), st); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if rw.status != 200 {
			t.Fatalf("%s: expected 200, got %d", method, rw.status)
		}
		// HEAD responses may not have body; skip body check for HEAD.
		if method != "HEAD" && string(rw.body) != method {
			t.Fatalf("%s: expected body %q, got %q", method, method, string(rw.body))
		}
		st.Release()
	}
}

func TestServerHandle(t *testing.T) {
	s := New(Config{})
	s.Handle("CUSTOM", "/custom", func(c *Context) error {
		return c.String(200, "custom-method")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("CUSTOM", "/custom")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "custom-method" {
		t.Fatalf("expected 200 custom-method, got %d %s", rw.status, string(rw.body))
	}
	st.Release()
}

func TestGroupMiddleware(t *testing.T) {
	s := New(Config{})

	var groupMWCalled bool
	api := s.Group("/api")
	api.Use(func(c *Context) error {
		groupMWCalled = true
		return c.Next()
	})
	api.GET("/data", func(c *Context) error {
		return c.String(200, "data")
	})

	s.GET("/public", func(c *Context) error {
		return c.String(200, "public")
	})

	adapter := &routerAdapter{server: s}

	// Request to group route should trigger group middleware.
	groupMWCalled = false
	st, rw := newTestStream("GET", "/api/data")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "data" {
		t.Fatalf("expected 200 data, got %d %s", rw.status, string(rw.body))
	}
	if !groupMWCalled {
		t.Fatal("expected group middleware to be called for /api/data")
	}
	st.Release()

	// Request to non-group route should NOT trigger group middleware.
	groupMWCalled = false
	st2, rw2 := newTestStream("GET", "/public")
	if err := adapter.HandleStream(context.Background(), st2); err != nil {
		t.Fatal(err)
	}
	if rw2.status != 200 || string(rw2.body) != "public" {
		t.Fatalf("expected 200 public, got %d %s", rw2.status, string(rw2.body))
	}
	if groupMWCalled {
		t.Fatal("group middleware should not be called for /public")
	}
	st2.Release()
}

func TestGroupHandle(t *testing.T) {
	s := New(Config{})
	api := s.Group("/api")
	api.Handle("PATCH", "/update", func(c *Context) error {
		return c.String(200, "patched")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("PATCH", "/api/update")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "patched" {
		t.Fatalf("expected 200 patched, got %d %s", rw.status, string(rw.body))
	}
	st.Release()
}

func TestServerMiddlewareAppliesToGroup(t *testing.T) {
	s := New(Config{})

	var serverMWCalled bool
	s.Use(func(c *Context) error {
		serverMWCalled = true
		return c.Next()
	})

	api := s.Group("/api")
	api.GET("/data", func(c *Context) error {
		return c.String(200, "ok")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/api/data")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if !serverMWCalled {
		t.Fatal("server-level middleware must run for group routes")
	}
	if rw.status != 200 || string(rw.body) != "ok" {
		t.Fatalf("expected 200 ok, got %d %s", rw.status, string(rw.body))
	}
	st.Release()
}

func TestServerMiddlewareOrderWithGroup(t *testing.T) {
	s := New(Config{})

	var order []string
	s.Use(func(c *Context) error {
		order = append(order, "server")
		return c.Next()
	})

	api := s.Group("/api", func(c *Context) error {
		order = append(order, "group")
		return c.Next()
	})
	api.GET("/x", func(c *Context) error {
		order = append(order, "handler")
		return c.String(200, "ok")
	})

	adapter := &routerAdapter{server: s}

	st, _ := newTestStream("GET", "/api/x")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if len(order) != 3 || order[0] != "server" || order[1] != "group" || order[2] != "handler" {
		t.Fatalf("expected [server group handler], got %v", order)
	}
	st.Release()
}

func TestServerRoutes(t *testing.T) {
	s := New(Config{})
	s.GET("/", func(_ *Context) error { return nil })
	s.GET("/users/:id", func(_ *Context) error { return nil })
	s.POST("/users", func(_ *Context) error { return nil })
	s.GET("/files/*path", func(_ *Context) error { return nil })

	routes := s.Routes()

	// Build a lookup key for assertions.
	type key struct{ method, path string }
	found := make(map[key]int)
	for _, r := range routes {
		found[key{r.Method, r.Path}] = r.HandlerCount
	}

	expected := []key{
		{"GET", "/"},
		{"GET", "/users/:id"},
		{"POST", "/users"},
		{"GET", "/files/*path"},
	}
	for _, e := range expected {
		if _, ok := found[e]; !ok {
			t.Fatalf("missing route %s %s", e.method, e.path)
		}
	}
	if len(routes) != len(expected) {
		t.Fatalf("expected %d routes, got %d", len(expected), len(routes))
	}
}

func TestServerRoutesHandlerCount(t *testing.T) {
	s := New(Config{})
	mw := func(c *Context) error { return c.Next() }
	s.Use(mw)
	s.GET("/test", func(_ *Context) error { return nil })

	routes := s.Routes()
	if len(routes) != 1 {
		t.Fatalf("expected 1 route, got %d", len(routes))
	}
	// Chain = server middleware + handler = 2.
	if routes[0].HandlerCount != 2 {
		t.Fatalf("expected HandlerCount 2, got %d", routes[0].HandlerCount)
	}
}

func TestServerNamedRouteURL(t *testing.T) {
	s := New(Config{})
	s.GET("/users/:id", func(_ *Context) error { return nil }).Name("user")

	u, err := s.URL("user", "42")
	if err != nil {
		t.Fatal(err)
	}
	if u != "/users/42" {
		t.Fatalf("expected /users/42, got %s", u)
	}
}

func TestServerURLMultipleParams(t *testing.T) {
	s := New(Config{})
	s.GET("/users/:id/posts/:pid", func(_ *Context) error { return nil }).Name("user-post")

	u, err := s.URL("user-post", "7", "99")
	if err != nil {
		t.Fatal(err)
	}
	if u != "/users/7/posts/99" {
		t.Fatalf("expected /users/7/posts/99, got %s", u)
	}
}

func TestServerURLCatchAll(t *testing.T) {
	s := New(Config{})
	s.GET("/files/*filepath", func(_ *Context) error { return nil }).Name("files")

	// Without leading slash.
	u, err := s.URL("files", "css/style.css")
	if err != nil {
		t.Fatal(err)
	}
	if u != "/files/css/style.css" {
		t.Fatalf("expected /files/css/style.css, got %s", u)
	}

	// With leading slash (de-duplicated).
	s2 := New(Config{})
	s2.GET("/files/*filepath", func(_ *Context) error { return nil }).Name("files")
	u2, err := s2.URL("files", "/css/style.css")
	if err != nil {
		t.Fatal(err)
	}
	if u2 != "/files/css/style.css" {
		t.Fatalf("expected /files/css/style.css, got %s", u2)
	}
}

func TestServerURLUnknownName(t *testing.T) {
	s := New(Config{})
	_, err := s.URL("nonexistent")
	if !errors.Is(err, ErrRouteNotFound) {
		t.Fatalf("expected ErrRouteNotFound, got %v", err)
	}
}

func TestServerURLWrongParamCount(t *testing.T) {
	s := New(Config{})
	s.GET("/users/:id", func(_ *Context) error { return nil }).Name("user")

	// Too few.
	_, err := s.URL("user")
	if err == nil {
		t.Fatal("expected error for too few params")
	}

	// Too many.
	_, err = s.URL("user", "42", "extra")
	if err == nil {
		t.Fatal("expected error for too many params")
	}
}

func TestServerRoutesAfterSplit(t *testing.T) {
	s := New(Config{})
	s.GET("/api/users", func(_ *Context) error { return nil })
	s.GET("/api/posts", func(_ *Context) error { return nil })

	routes := s.Routes()
	type key struct{ method, path string }
	found := make(map[key]bool)
	for _, r := range routes {
		found[key{r.Method, r.Path}] = true
	}

	if !found[key{"GET", "/api/users"}] {
		t.Fatal("missing GET /api/users")
	}
	if !found[key{"GET", "/api/posts"}] {
		t.Fatal("missing GET /api/posts")
	}
}

func TestRouterSplitPreservesFullPath(t *testing.T) {
	r := newRouter()
	r.addRoute("GET", "/api/users", []HandlerFunc{func(_ *Context) error { return nil }})
	r.addRoute("GET", "/api/posts", []HandlerFunc{func(_ *Context) error { return nil }})

	var params Params
	handlers, fp, _ := r.find("GET", "/api/users", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /api/users")
	}
	if fp != "/api/users" {
		t.Fatalf("expected fullPath /api/users, got %q", fp)
	}

	params = params[:0]
	handlers, fp, _ = r.find("GET", "/api/posts", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /api/posts")
	}
	if fp != "/api/posts" {
		t.Fatalf("expected fullPath /api/posts, got %q", fp)
	}
}

func TestValidatePathEmptyParam(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic for empty param name")
		}
	}()
	s := New(Config{})
	s.GET("/:/:test", func(_ *Context) error { return nil })
}

func TestValidatePathCatchAllNotLast(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic for non-terminal catchAll")
		}
	}()
	s := New(Config{})
	s.GET("/files/*path/extra", func(_ *Context) error { return nil })
}

func TestURLCatchAllEmpty(t *testing.T) {
	s := New(Config{})
	s.GET("/files/*filepath", func(_ *Context) error { return nil }).Name("files")
	url, err := s.URL("files", "")
	if err != nil {
		t.Fatal(err)
	}
	if url != "/files" {
		t.Fatalf("expected /files, got %q", url)
	}
}

func TestURLMap(t *testing.T) {
	s := New(Config{})
	s.GET("/users/:id/posts/:pid", func(_ *Context) error { return nil }).Name("user-post")
	s.GET("/files/*filepath", func(_ *Context) error { return nil }).Name("files")

	// Named param substitution.
	url, err := s.URLMap("user-post", map[string]string{"id": "7", "pid": "99"})
	if err != nil {
		t.Fatal(err)
	}
	if url != "/users/7/posts/99" {
		t.Fatalf("expected /users/7/posts/99, got %s", url)
	}

	// CatchAll.
	url, err = s.URLMap("files", map[string]string{"filepath": "/css/style.css"})
	if err != nil {
		t.Fatal(err)
	}
	if url != "/files/css/style.css" {
		t.Fatalf("expected /files/css/style.css, got %s", url)
	}

	// Missing param.
	_, err = s.URLMap("user-post", map[string]string{"id": "7"})
	if err == nil {
		t.Fatal("expected error for missing param")
	}

	// Route not found.
	_, err = s.URLMap("nope", nil)
	if err != ErrRouteNotFound {
		t.Fatalf("expected ErrRouteNotFound, got %v", err)
	}
}

func TestDuplicateRouteName(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic for duplicate route name")
		}
	}()
	s := New(Config{})
	s.GET("/a", func(_ *Context) error { return nil }).Name("dup")
	s.GET("/b", func(_ *Context) error { return nil }).Name("dup")
}

func TestDoubleSlashNormalization(t *testing.T) {
	s := New(Config{})
	h := func(c *Context) error { return c.String(200, "ok") }
	s.GET("/", h)
	s.GET("/api/data", h)

	var params Params
	// "//" should match "/"
	handlers, _, _ := s.router.find("GET", "//", &params)
	if handlers == nil {
		t.Fatal("expected // to match /")
	}
	// "///api///data" should match "/api/data"
	params = params[:0]
	handlers, fp, _ := s.router.find("GET", "///api///data", &params)
	if handlers == nil {
		t.Fatalf("expected ///api///data to match /api/data")
	}
	if fp != "/api/data" {
		t.Fatalf("expected fullPath /api/data, got %q", fp)
	}
}

func TestServerAddr(t *testing.T) {
	s := New(Config{})
	if s.Addr() != nil {
		t.Fatal("expected nil addr before start")
	}
}

func TestTryNameSuccess(t *testing.T) {
	s := New(Config{})
	route := s.GET("/users/:id", func(_ *Context) error { return nil })
	if err := route.TryName("user"); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	u, err := s.URL("user", "42")
	if err != nil {
		t.Fatal(err)
	}
	if u != "/users/42" {
		t.Fatalf("expected /users/42, got %s", u)
	}
}

func TestTryNameDuplicate(t *testing.T) {
	s := New(Config{})
	r1 := s.GET("/a", func(_ *Context) error { return nil })
	r2 := s.GET("/b", func(_ *Context) error { return nil })

	if err := r1.TryName("dup"); err != nil {
		t.Fatalf("first TryName should succeed: %v", err)
	}
	err := r2.TryName("dup")
	if err == nil {
		t.Fatal("expected error for duplicate name")
	}
	if !errors.Is(err, ErrDuplicateRouteName) {
		t.Fatalf("expected ErrDuplicateRouteName, got %v", err)
	}
}

// Phase 1.2 tests

func TestConfigSurfacePassthrough(t *testing.T) {
	cfg := Config{
		Addr:                 ":9090",
		MaxConcurrentStreams: 200,
		MaxFrameSize:         32768,
		InitialWindowSize:    131072,
		MaxHeaderBytes:       1 << 20,
		DisableKeepAlive:     true,
		BufferSize:           65536,
		SocketRecvBuf:        262144,
		SocketSendBuf:        262144,
		MaxConns:             1000,
		Workers:              4,
	}

	rc := cfg.toResourceConfig()

	if rc.MaxConcurrentStreams != 200 {
		t.Fatalf("MaxConcurrentStreams: got %d", rc.MaxConcurrentStreams)
	}
	if rc.MaxFrameSize != 32768 {
		t.Fatalf("MaxFrameSize: got %d", rc.MaxFrameSize)
	}
	if rc.InitialWindowSize != 131072 {
		t.Fatalf("InitialWindowSize: got %d", rc.InitialWindowSize)
	}
	if rc.MaxHeaderBytes != 1<<20 {
		t.Fatalf("MaxHeaderBytes: got %d", rc.MaxHeaderBytes)
	}
	if !rc.DisableKeepAlive {
		t.Fatal("DisableKeepAlive not mapped")
	}
	if rc.Resources.BufferSize != 65536 {
		t.Fatalf("BufferSize: got %d", rc.Resources.BufferSize)
	}
	if rc.Resources.SocketRecv != 262144 {
		t.Fatalf("SocketRecv: got %d", rc.Resources.SocketRecv)
	}
	if rc.Resources.SocketSend != 262144 {
		t.Fatalf("SocketSend: got %d", rc.Resources.SocketSend)
	}
	if rc.Resources.MaxConns != 1000 {
		t.Fatalf("MaxConns: got %d", rc.Resources.MaxConns)
	}
	if rc.Resources.Workers != 4 {
		t.Fatalf("Workers: got %d", rc.Resources.Workers)
	}
}

func TestConfigZeroValuesNotMapped(t *testing.T) {
	cfg := Config{Addr: ":8080"}
	rc := cfg.toResourceConfig()

	if rc.Resources.BufferSize != 0 {
		t.Fatalf("expected 0 BufferSize, got %d", rc.Resources.BufferSize)
	}
	if rc.Resources.SocketRecv != 0 {
		t.Fatalf("expected 0 SocketRecv, got %d", rc.Resources.SocketRecv)
	}
	if rc.Resources.SocketSend != 0 {
		t.Fatalf("expected 0 SocketSend, got %d", rc.Resources.SocketSend)
	}
	if rc.Resources.MaxConns != 0 {
		t.Fatalf("expected 0 MaxConns, got %d", rc.Resources.MaxConns)
	}
}

// Phase 2.1 tests

func TestRouteUseMiddleware(t *testing.T) {
	s := New(Config{})
	var routeMWCalled bool

	s.GET("/a", func(c *Context) error {
		return c.String(200, "a")
	}).Use(func(c *Context) error {
		routeMWCalled = true
		return c.Next()
	})

	s.GET("/b", func(c *Context) error {
		return c.String(200, "b")
	})

	adapter := &routerAdapter{server: s}

	// Route with middleware.
	routeMWCalled = false
	st, rw := newTestStream("GET", "/a")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "a" {
		t.Fatalf("expected 200 a, got %d %s", rw.status, string(rw.body))
	}
	if !routeMWCalled {
		t.Fatal("expected route middleware to be called")
	}
	st.Release()

	// Route without middleware — should not trigger route-specific middleware.
	routeMWCalled = false
	st2, rw2 := newTestStream("GET", "/b")
	if err := adapter.HandleStream(context.Background(), st2); err != nil {
		t.Fatal(err)
	}
	if rw2.status != 200 || string(rw2.body) != "b" {
		t.Fatalf("expected 200 b, got %d %s", rw2.status, string(rw2.body))
	}
	if routeMWCalled {
		t.Fatal("route middleware should not affect other routes")
	}
	st2.Release()
}

func TestRouteUseChainOrder(t *testing.T) {
	s := New(Config{})
	var order []string

	s.Use(func(c *Context) error {
		order = append(order, "server")
		return c.Next()
	})

	s.GET("/test", func(c *Context) error {
		order = append(order, "handler")
		return c.String(200, "ok")
	}).Use(func(c *Context) error {
		order = append(order, "route")
		return c.Next()
	})

	adapter := &routerAdapter{server: s}
	st, _ := newTestStream("GET", "/test")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if len(order) != 3 || order[0] != "server" || order[1] != "route" || order[2] != "handler" {
		t.Fatalf("expected [server route handler], got %v", order)
	}
	st.Release()
}

// Phase 5.1 tests

func TestInheritListenerNotSet(t *testing.T) {
	ln, err := InheritListener("CELERIS_TEST_NONEXISTENT_ENV_VAR")
	if err != nil {
		t.Fatal(err)
	}
	if ln != nil {
		t.Fatal("expected nil listener when env var not set")
	}
}

func TestStartWithListenerDoubleStart(t *testing.T) {
	s := New(Config{})
	// Simulate engine already set by firing the startOnce.
	s.startOnce.Do(func() {
		var fe engine.Engine = &fakeEngine{}
		s.engineRef.Store(&fe)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	err = s.StartWithListener(ln)
	if !errors.Is(err, ErrAlreadyStarted) {
		t.Fatalf("expected ErrAlreadyStarted, got %v", err)
	}
}

func TestServerDisableMetrics(t *testing.T) {
	s := New(Config{DisableMetrics: true})
	// When DisableMetrics is true, collector should be nil immediately.
	if s.Collector() != nil {
		t.Fatal("expected nil Collector when DisableMetrics is true")
	}
}

func TestServerEagerCollector(t *testing.T) {
	s := New(Config{})
	// Collector should be non-nil before Start is called.
	if s.Collector() == nil {
		t.Fatal("expected non-nil Collector before Start")
	}
}

func TestRoutesOutputOrder(t *testing.T) {
	s := New(Config{})
	s.GET("/b", func(_ *Context) error { return nil })
	s.POST("/a", func(_ *Context) error { return nil })
	s.DELETE("/c", func(_ *Context) error { return nil })
	s.GET("/a", func(_ *Context) error { return nil })

	routes := s.Routes()
	if len(routes) != 4 {
		t.Fatalf("expected 4 routes, got %d", len(routes))
	}

	// Verify deterministic order: sorted by method first.
	// DELETE < GET < POST
	if routes[0].Method != "DELETE" {
		t.Fatalf("expected first method DELETE, got %s", routes[0].Method)
	}
	if routes[1].Method != "GET" {
		t.Fatalf("expected second method GET, got %s", routes[1].Method)
	}

	// Call again and verify same order.
	routes2 := s.Routes()
	for i := range routes {
		if routes[i].Method != routes2[i].Method || routes[i].Path != routes2[i].Path {
			t.Fatalf("Routes() output not deterministic at index %d", i)
		}
	}
}

func TestAdaptHandler(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Adapted", "true")
		w.WriteHeader(201)
		_, _ = w.Write([]byte("adapted"))
	})
	adapted := Adapt(h)
	if adapted == nil {
		t.Fatal("expected non-nil handler from Adapt")
	}

	s := New(Config{})
	s.GET("/adapt", adapted)
	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/adapt")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 201 {
		t.Fatalf("expected 201, got %d", rw.status)
	}
	if string(rw.body) != "adapted" {
		t.Fatalf("expected body 'adapted', got %q", string(rw.body))
	}
	var found bool
	for _, h := range rw.headers {
		if h[0] == "x-adapted" && h[1] == "true" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected x-adapted header")
	}
	st.Release()
}

func TestAdaptFuncHandler(t *testing.T) {
	fn := func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello from " + r.Method))
	}
	adapted := AdaptFunc(fn)
	if adapted == nil {
		t.Fatal("expected non-nil handler from AdaptFunc")
	}

	s := New(Config{})
	s.POST("/func", adapted)
	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("POST", "/func")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	if string(rw.body) != "hello from POST" {
		t.Fatalf("expected 'hello from POST', got %q", string(rw.body))
	}
	st.Release()
}

func TestPrepareFailedThenRetry(t *testing.T) {
	// Use an invalid addr to trigger config validation failure.
	s := New(Config{Addr: "not-a-valid-addr"})
	s.GET("/ping", func(c *Context) error {
		return c.String(200, "pong")
	})

	// First call should fail with config validation error.
	_, err := s.prepare()
	if err == nil {
		t.Fatal("expected error from invalid config")
	}
	if !containsStr(err.Error(), "config validation") {
		t.Fatalf("expected config validation error, got %v", err)
	}

	// Second call should return the same config error (not ErrAlreadyStarted),
	// because sync.Once remembers the first execution's outcome.
	_, err2 := s.prepare()
	if err2 == nil {
		t.Fatal("expected error on retry")
	}
	if err2.Error() != err.Error() {
		t.Fatalf("expected same error on retry, got %v (original: %v)", err2, err)
	}
}

func TestStaticFileServing(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(dir+"/style.css", []byte("body{}"), 0644)

	s := New(Config{})
	s.Static("/assets", dir)

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/assets/style.css")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	if string(rw.body) != "body{}" {
		t.Fatalf("expected body{}, got %s", string(rw.body))
	}
	st.Release()

	// Directory traversal should fail.
	st2, rw2 := newTestStream("GET", "/assets/../../../etc/passwd")
	if err := adapter.HandleStream(context.Background(), st2); err != nil {
		t.Fatal(err)
	}
	if rw2.status != 400 {
		t.Fatalf("expected 400 for traversal, got %d", rw2.status)
	}
	st2.Release()
}

func TestStartRaceGuard(t *testing.T) {
	s := New(Config{Addr: ":0"})
	s.GET("/ping", func(c *Context) error {
		return c.String(200, "pong")
	})

	// Fire the once to prevent actual engine creation.
	s.startOnce.Do(func() {
		var fe engine.Engine = &fakeEngine{}
		s.engineRef.Store(&fe)
	})

	// Multiple concurrent calls should all get ErrAlreadyStarted, no race.
	errs := make(chan error, 10)
	for range 10 {
		go func() {
			_, err := s.prepare()
			errs <- err
		}()
	}
	for range 10 {
		err := <-errs
		if !errors.Is(err, ErrAlreadyStarted) {
			t.Fatalf("expected ErrAlreadyStarted, got %v", err)
		}
	}
}

func TestPauseAcceptNotStarted(t *testing.T) {
	s := New(Config{Addr: ":0"})
	if err := s.PauseAccept(); !errors.Is(err, ErrAcceptControlNotSupported) {
		t.Fatalf("expected ErrAcceptControlNotSupported, got %v", err)
	}
	if err := s.ResumeAccept(); !errors.Is(err, ErrAcceptControlNotSupported) {
		t.Fatalf("expected ErrAcceptControlNotSupported, got %v", err)
	}
}

func TestServerOnErrorHTTPError(t *testing.T) {
	s := New(Config{})
	s.OnError(func(c *Context, err error) {
		var he *HTTPError
		code := 500
		msg := "internal"
		if errors.As(err, &he) {
			code = he.Code
			msg = he.Message
		}
		_ = c.JSON(code, map[string]string{"error": msg})
	})
	s.GET("/fail", func(_ *Context) error {
		return NewHTTPError(422, "validation failed")
	})

	adapter := &routerAdapter{server: s, errorHandler: s.errorHandler}

	st, rw := newTestStream("GET", "/fail")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 422 {
		t.Fatalf("expected 422, got %d", rw.status)
	}
	if !contains(rw.body, "validation failed") {
		t.Fatalf("expected JSON with 'validation failed', got %s", string(rw.body))
	}
	st.Release()
}

func TestServerOnErrorNilHandler(t *testing.T) {
	s := New(Config{})
	s.GET("/fail", func(_ *Context) error {
		return NewHTTPError(400, "bad request")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/fail")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 400 {
		t.Fatalf("expected 400, got %d", rw.status)
	}
	if string(rw.body) != "bad request" {
		t.Fatalf("expected text/plain 'bad request', got %q", string(rw.body))
	}
	st.Release()
}

func TestServerOnErrorNoWrite(t *testing.T) {
	s := New(Config{})
	s.OnError(func(_ *Context, _ error) {
		// Deliberately do nothing — default fallback should apply.
	})
	s.GET("/fail", func(_ *Context) error {
		return fmt.Errorf("something broke")
	})

	adapter := &routerAdapter{server: s, errorHandler: s.errorHandler}

	st, rw := newTestStream("GET", "/fail")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 500 {
		t.Fatalf("expected 500 fallback, got %d", rw.status)
	}
	if string(rw.body) != "Internal Server Error" {
		t.Fatalf("expected 'Internal Server Error' fallback, got %q", string(rw.body))
	}
	st.Release()
}

func TestServerOnErrorChaining(t *testing.T) {
	s := New(Config{})
	result := s.OnError(func(_ *Context, _ error) {})
	if result != s {
		t.Fatal("expected OnError to return *Server for chaining")
	}
}

func TestServerOnShutdown(t *testing.T) {
	s := New(Config{})
	var hookFired bool
	s.OnShutdown(func(_ context.Context) {
		hookFired = true
	})

	// Simulate engine set by firing the startOnce.
	s.startOnce.Do(func() {
		var fe engine.Engine = &fakeEngine{}
		s.engineRef.Store(&fe)
	})

	ctx := context.Background()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if !hookFired {
		t.Fatal("expected OnShutdown hook to fire")
	}
}

func TestServerOnShutdownOrder(t *testing.T) {
	s := New(Config{})
	var order []int
	s.OnShutdown(func(_ context.Context) { order = append(order, 1) })
	s.OnShutdown(func(_ context.Context) { order = append(order, 2) })
	s.OnShutdown(func(_ context.Context) { order = append(order, 3) })

	s.startOnce.Do(func() {
		var fe engine.Engine = &fakeEngine{}
		s.engineRef.Store(&fe)
	})

	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(order) != 3 || order[0] != 1 || order[1] != 2 || order[2] != 3 {
		t.Fatalf("expected [1 2 3], got %v", order)
	}
}

func TestServerOnShutdownChaining(t *testing.T) {
	s := New(Config{})
	result := s.OnShutdown(func(_ context.Context) {})
	if result != s {
		t.Fatal("expected OnShutdown to return *Server for chaining")
	}
}

func TestServerOnShutdownNotStarted(t *testing.T) {
	s := New(Config{})
	var hookFired bool
	s.OnShutdown(func(_ context.Context) { hookFired = true })

	// Shutdown without starting — should return nil and NOT fire hooks.
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hookFired {
		t.Fatal("hook should not fire when server was not started")
	}
}

func TestServerPreMiddleware(t *testing.T) {
	s := New(Config{})
	var preRan bool
	s.Pre(func(c *Context) error {
		preRan = true
		return c.Next()
	})
	s.GET("/test", func(c *Context) error {
		return c.String(200, "ok")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/test")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if !preRan {
		t.Fatal("expected pre-middleware to run")
	}
	if rw.status != 200 || string(rw.body) != "ok" {
		t.Fatalf("expected 200 ok, got %d %s", rw.status, string(rw.body))
	}
	st.Release()
}

func TestServerPreMiddlewarePathRewrite(t *testing.T) {
	s := New(Config{})
	s.Pre(func(c *Context) error {
		if c.Path() == "/old" {
			c.SetPath("/new")
		}
		return c.Next()
	})
	s.GET("/new", func(c *Context) error {
		return c.String(200, "rewritten")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/old")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "rewritten" {
		t.Fatalf("expected 200 rewritten, got %d %s", rw.status, string(rw.body))
	}
	st.Release()
}

func TestServerPreMiddlewareMethodOverride(t *testing.T) {
	s := New(Config{})
	s.Pre(func(c *Context) error {
		if c.Method() == "POST" {
			c.SetMethod("PUT")
		}
		return c.Next()
	})
	s.PUT("/resource", func(c *Context) error {
		return c.String(200, "put-ok")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("POST", "/resource")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "put-ok" {
		t.Fatalf("expected 200 put-ok, got %d %s", rw.status, string(rw.body))
	}
	st.Release()
}

func TestServerPreMiddlewareAbort(t *testing.T) {
	s := New(Config{})
	s.Pre(func(c *Context) error {
		return c.AbortWithStatus(403)
	})
	var handlerRan bool
	s.GET("/secret", func(c *Context) error {
		handlerRan = true
		return c.String(200, "ok")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/secret")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if handlerRan {
		t.Fatal("handler should not run when pre-middleware aborts")
	}
	if rw.status != 403 {
		t.Fatalf("expected 403, got %d", rw.status)
	}
	st.Release()
}

func TestServerPreMiddlewareError(t *testing.T) {
	s := New(Config{})
	s.Pre(func(_ *Context) error {
		return NewHTTPError(429, "rate limited")
	})
	s.GET("/api", func(c *Context) error {
		return c.String(200, "ok")
	})

	adapter := &routerAdapter{server: s}

	st, rw := newTestStream("GET", "/api")
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if rw.status != 429 {
		t.Fatalf("expected 429, got %d", rw.status)
	}
	if string(rw.body) != "rate limited" {
		t.Fatalf("expected 'rate limited', got %q", string(rw.body))
	}
	st.Release()
}

func TestServerPreChaining(t *testing.T) {
	s := New(Config{})
	result := s.Pre(func(c *Context) error { return c.Next() })
	if result != s {
		t.Fatal("expected Pre to return *Server for chaining")
	}
}

func TestGroupAnyReturnsRoutes(t *testing.T) {
	s := New(Config{})
	api := s.Group("/api")
	routes := api.Any("/all", func(c *Context) error {
		return c.String(200, "ok")
	})
	if len(routes) != 7 {
		t.Fatalf("expected 7 routes from group Any, got %d", len(routes))
	}
	for i, r := range routes {
		if r == nil {
			t.Fatalf("group route[%d] is nil", i)
		}
	}
}

// ---- from start_time_1178_test.go ----

// celeris#1178. A request's start is a stamp of the engines' clock, internal/mono's.
// StartTime() is that instant as a time.Time: the TRUE wall time (the logger prints
// it as the request's timestamp) with a monotonic reading (the logger, metrics and
// otel take time.Since of it as the latency). A conversion that took the stamp for
// a Unix time (time.Unix(0, ns)) is wrong by the distance between the two clocks,
// which the skew canary makes an hour.
func TestStartTimeIsTheTrueWallTimeOfTheRequestsStamp1178(t *testing.T) {
	srv := New(Config{})
	got := make(chan time.Time, 1)
	srv.GET("/s", func(c *Context) error {
		got <- c.StartTime()
		return nil
	})
	adapter := &routerAdapter{server: srv}
	s, _ := newTestStream("GET", "/s")
	defer s.Release()
	s.StartTimeNs = mono.Now() // what an engine does
	before := time.Now()
	if err := adapter.HandleStream(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	select {
	case st := <-got:
		if d := st.Sub(before); d < -time.Second || d > time.Second {
			t.Errorf("StartTime() is %v from the real time of the request", d)
		}
		if age := time.Since(st); age < 0 || age > 5*time.Second {
			t.Errorf("time.Since(StartTime()) = %v, want a few ms", age)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not run")
	}
}

// BenchmarkStartTime1178 is StartTime() of a request an engine stamped: the lazy
// conversion the logger, metrics and otel pay once per request.
func BenchmarkStartTime1178(b *testing.B) {
	b.ReportAllocs()
	c := &Context{}
	ns := mono.Now()
	for range b.N {
		c.startTime = time.Time{}
		c.startTimeNs = ns
		_ = c.StartTime()
	}
}

// ---- from stepped_clock_1178_test.go ----

// celeris#1178. A request's start is a stamp of the engines' clock (the native
// engines set Stream.StartTimeNs from it). The latency handed to the metrics
// collector, the elapsed time of the detach snapshot and Context.StartTime()
// (which the logger, metrics and otel take their latency and timestamp from) must
// not count a step of the wall clock during the request. The clock here is the
// seam's: its wall reading steps by 75 s, its monotonic reading runs.

// A step of the wall clock between the request's start and the end of its
// detached handler is not part of the elapsed time of the detach snapshot, and
// StartTime() is the request's true start: within a second of the real wall
// time, and time.Since of it is the request's real age.
func TestRequestLatencyIgnoresAStepOfTheWallClock1178(t *testing.T) {
	var st mono.Stepper
	defer mono.SetStepper(&st)()

	srv := New(Config{})
	type seen struct {
		elapsed time.Duration
		age     time.Duration
		start   time.Time
	}
	got := make(chan seen, 1)
	srv.GET("/d", func(c *Context) error {
		c.OnRelease(func() {
			s := seen{elapsed: -1}
			if snap := c.detachSnap; snap != nil {
				s.elapsed = snap.elapsed
			}
			s.start = c.StartTime()
			s.age = time.Since(s.start)
			got <- s
		})
		done := c.Detach()
		go func() {
			time.Sleep(20 * time.Millisecond)
			st.Add(75 * time.Second) // the step, while the request is in flight
			done()
		}()
		return nil
	})
	adapter := &routerAdapter{server: srv}

	s, _ := newTestStream("GET", "/d")
	defer s.Release()
	s.StartTimeNs = mono.Now()
	started := time.Now()
	if err := adapter.HandleStream(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-got:
		if r.elapsed < 20*time.Millisecond || r.elapsed > 5*time.Second {
			t.Errorf("the detach snapshot's elapsed = %v, want about 20 ms (a step of 75 s is not request time)", r.elapsed)
		}
		if r.age < 0 || r.age > 5*time.Second {
			t.Errorf("time.Since(StartTime()) = %v, want a few ms (the request's real age)", r.age)
		}
		if d := r.start.Sub(started); d < -time.Second || d > time.Second {
			t.Errorf("StartTime() is %v from the real start of the request", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the Context was not released")
	}
}

// The latency the collector records (handler.go: mono.Now() - c.startTimeNs) is the
// request's, whichever way the request was stamped: by an engine (Stream.StartTimeNs)
// or by the fallback every HTTP/2 and std-engine request takes (mono.FromTime of a
// time.Now() the handler takes). A step of the wall clock while the handler runs is
// not part of it. The detach snapshot above is the detached path; this is the plain
// one. (The fallback's c.startTime is a real time.Now(), so the context's own elapsed
// time (time.Since) never counted a step; the collector's duration is what the flip
// changes, and it is red against the wall clock.)
func TestCollectorLatencyIgnoresAStepOfTheWallClock1178(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stamped bool
	}{{"stamped-by-an-engine", true}, {"fallback", false}} {
		t.Run(tc.name, func(t *testing.T) {
			var st mono.Stepper
			defer mono.SetStepper(&st)()

			srv := New(Config{})
			srv.GET("/p", func(c *Context) error {
				time.Sleep(20 * time.Millisecond)
				st.Add(75 * time.Second) // the step, while the handler runs
				return nil
			})
			adapter := &routerAdapter{server: srv}
			s, _ := newTestStream("GET", "/p")
			defer s.Release()
			if tc.stamped {
				s.StartTimeNs = mono.Now()
			}
			before := srv.Collector().Snapshot()
			if err := adapter.HandleStream(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			snap := srv.Collector().Snapshot()
			if snap.RequestsTotal != before.RequestsTotal+1 {
				t.Fatalf("the collector recorded %d requests, want 1", snap.RequestsTotal-before.RequestsTotal)
			}
			// The request took about 20 ms: its bucket's upper bound is well under a
			// second. 75 s lands in the last bucket (bound 5 s, the overflow).
			for i, n := range snap.LatencyBuckets {
				if n <= before.LatencyBuckets[i] {
					continue
				}
				if i >= len(snap.BucketBounds) || snap.BucketBounds[i] >= 1 {
					t.Errorf("the request was recorded in latency bucket %d (bounds %v): a step of 75 s is not request time", i, snap.BucketBounds)
				}
			}
		})
	}
}
