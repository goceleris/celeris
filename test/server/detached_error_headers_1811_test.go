package celeris_test

// celeris#1811: the headers of a detached Context belong to its goroutine. An
// error answer that celeris or a middleware would write on such a Context is
// refused (ErrDetached), and nothing may be done to the headers on the way:
// dropping the content-type and content-length there was a data race that
// could end the process.

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/debug"
	"github.com/goceleris/celeris/middleware/healthcheck"
	"github.com/goceleris/celeris/middleware/idempotency"
	"github.com/goceleris/celeris/middleware/recovery"
	"github.com/goceleris/celeris/middleware/static"
)

func detachEngines1811() []celeris.EngineType {
	if runtime.GOOS == "linux" {
		return []celeris.EngineType{celeris.Std, celeris.Epoll, celeris.IOUring, celeris.Adaptive}
	}
	return []celeris.EngineType{celeris.Std}
}

func startDetach1811(t *testing.T, eng celeris.EngineType, routes func(*celeris.Server)) string {
	t.Helper()
	cfg := celeris.Config{
		Engine: eng, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if eng != celeris.Std {
		cfg.Workers = 2
	}
	s := celeris.New(cfg)
	routes(s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithContext(ctx) }()
	for range 600 {
		select {
		case err := <-done:
			cancel()
			t.Skipf("engine %v did not start here: %v", eng, err)
		default:
		}
		if a := s.Addr(); a != nil {
			t.Cleanup(func() {
				cancel()
				if err := <-done; err != nil {
					t.Log(err)
				}
			})
			return a.String()
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	t.Fatalf("engine %v: no address", eng)
	return ""
}

// send1811 puts one request on the wire. A detached request that nothing
// answers gets no response, so the caller waits for the server side.
func send1811(t *testing.T, addr, request string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatal(err)
	}
	return conn
}

// A middleware detaches and calls Next: every error answer further down runs on
// a detached Context. Its goroutine reads the headers once the chain is over.
func TestErrorAnswersLeaveADetachedContextsHeaders1811(t *testing.T) {
	const declaredType, declaredLength = "application/problem+json", "100000"
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, []byte("static body"), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := make(chan [][2]string, 1)
	taker := func(c *celeris.Context) error {
		c.SetHeader("content-type", declaredType)
		c.SetHeader("content-length", declaredLength)
		if c.Path() == "/adapt" {
			c.SetMethod("no method")
		}
		done := c.Detach()
		over := make(chan struct{})
		go func() {
			defer done()
			<-over
			seen <- slices.Clone(c.ResponseHeaders())
		}()
		defer close(over)
		return c.Next()
	}
	ok := func(c *celeris.Context) error { return c.String(200, "ok") }
	routes := func(s *celeris.Server) {
		s.Use(taker)
		s.GET("/panic", func(*celeris.Context) error { panic("after detach") })
		s.GET("/recovery", func(*celeris.Context) error { panic("after detach") }).
			Use(recovery.New(recovery.Config{Logger: quiet}))
		s.GET("/error", func(*celeris.Context) error { return celeris.NewHTTPError(418, "teapot") })
		s.POST("/mna", ok)
		s.GET("/livez", ok).Use(healthcheck.New(healthcheck.Config{
			LiveChecker: func(*celeris.Context) bool { return false },
		}))
		s.POST("/idem", ok).Use(idempotency.New(idempotency.Config{MaxKeyLength: 4}))
		s.GET("/dbg/*p", ok).Use(debug.New(debug.Config{Prefix: "/dbg", AuthFunc: func(*celeris.Context) bool { return false }}))
		s.GET("/static/*p", ok).Use(static.New(static.Config{Root: dir, Prefix: "/static"}))
		s.GET("/file", func(c *celeris.Context) error { return c.File(file) })
		s.GET("/adapt", celeris.AdaptFunc(func(http.ResponseWriter, *http.Request) {}))
	}
	get := func(path, extra string) string { return "GET " + path + " HTTP/1.1\r\nHost: x\r\n" + extra + "\r\n" }
	requests := map[string]string{
		"panic":       get("/panic", ""),
		"recovery":    get("/recovery", ""),
		"error":       get("/error", ""),
		"nf404":       get("/nowhere", ""),
		"mna405":      get("/mna", ""),
		"healthcheck": get("/livez", ""),
		"idempotency": "POST /idem HTTP/1.1\r\nHost: x\r\nIdempotency-Key: too-long\r\nContent-Length: 0\r\n\r\n",
		"debug":       get("/dbg/status", ""),
		"staticrange": get("/static/f.txt", "Range: bytes=100-200\r\n"),
		"filerange":   get("/file", "Range: bytes=100-200\r\n"),
		"adapt":       get("/adapt", ""),
	}
	for _, eng := range detachEngines1811() {
		t.Run(eng.String(), func(t *testing.T) {
			addr := startDetach1811(t, eng, routes)
			for name, request := range requests {
				t.Run(name, func(t *testing.T) {
					conn := send1811(t, addr, request)
					defer func() { _ = conn.Close() }()
					select {
					case headers := <-seen:
						for _, want := range [][2]string{{"content-type", declaredType}, {"content-length", declaredLength}} {
							if !slices.Contains(headers, want) {
								t.Errorf("the goroutine's headers %q lost %q", headers, want)
							}
						}
					case <-time.After(5 * time.Second):
						t.Fatal("the request did not reach the goroutine")
					}
				})
			}
		})
	}
}

// The handler detaches, its goroutine goes on using the headers, and the handler
// panics under recovery: the answer must not touch them. Repeated, for the race
// detector.
func TestPanicAfterDetachUnderRecoveryDoesNotRace1811(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	seen := make(chan string, 1)
	routes := func(s *celeris.Server) {
		s.GET("/d", func(c *celeris.Context) error {
			c.SetHeader("content-type", "text/x-detached")
			c.SetHeader("content-length", "100000")
			done := c.Detach()
			started := make(chan struct{})
			go func() {
				defer done()
				close(started)
				var types strings.Builder
				for i := range 2000 {
					c.SetHeader("x-g", "1")
					if i == 1999 {
						for _, h := range c.ResponseHeaders() {
							if h[0] == "content-type" {
								types.WriteString(h[1])
							}
						}
					}
				}
				seen <- types.String()
			}()
			<-started
			panic("after detach")
		}).Use(recovery.New(recovery.Config{Logger: quiet}))
	}
	for _, eng := range detachEngines1811() {
		t.Run(eng.String(), func(t *testing.T) {
			addr := startDetach1811(t, eng, routes)
			for range 40 {
				conn := send1811(t, addr, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
				select {
				case got := <-seen:
					_ = conn.Close()
					if got != "text/x-detached" {
						t.Fatalf("the goroutine sees content-type %q", got)
					}
				case <-time.After(5 * time.Second):
					_ = conn.Close()
					t.Fatal("the goroutine did not finish")
				}
			}
		})
	}
}
