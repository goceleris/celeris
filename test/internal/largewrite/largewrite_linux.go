//go:build linux

// Package largewrite is the situation table of the large-write tests of the
// Redis, PostgreSQL and memcached drivers (celeris#1357, #1362).
//
// On Linux a driver connection that runs on an event loop queues at most
// 64 MiB of outbound bytes (engine.DriverWriteLimit), so a single write above
// it fails with an error that names the limit and matches the driver's
// ErrQueueFull. A connection that writes on a net.Conn has no such limit. Which
// one a client gets depends on how it was opened:
//
//	no WithEngine                                      the driver's own loop (Redis, and a
//	                                                   PostgreSQL Connector with WithStreaming);
//	                                                   the others write on a net.Conn
//	WithEngine, a route marked Async or UsesDriver,
//	  or AsyncHandlers true                            net.Conn, opened before or after Start
//	WithEngine, none of those, opened AFTER Start      net.Conn on epoll, io_uring and adaptive;
//	                                                   the driver's own loop on std
//	WithEngine, none of those, opened BEFORE Start     the driver's own loop, on every engine
//
// Run starts a server of its own for every row of that table and hands the
// test a client opened in the order the row names. Every row runs on a
// loopback server the test starts itself, so a run does not depend on
// CELERIS_CONFORMANCE_ENGINE. The io_uring rows need a kernel with io_uring: a
// kernel without it logs that the rows were not run, and with
// CELERIS_REQUIRE_IOURING_WORKERS=1 (the CI job sets it) fails instead.
package largewrite

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/probe"
)

// Limit is the largest single write the driver loop accepts (64 MiB).
const Limit = celerisengine.DriverWriteLimit

// Sizes are the value sizes the tests write: three the loop accepts (all of
// them above the 4 MiB cap the loop had before #1362) and one above its limit.
var Sizes = []int{5 << 20, 32 << 20, 63 << 20, 65 << 20}

// OverLimit reports whether a write of n bytes is above the loop's limit.
func OverLimit(n int) bool { return n > Limit }

// CheckOverLimitError returns nil when err is the error of a write above the
// limit: it names the limit and matches queueFull, the driver's ErrQueueFull.
func CheckOverLimitError(err, queueFull error) error {
	if err == nil {
		return errors.New("the write succeeded, want an error that names the 64 MiB limit")
	}
	if !errors.Is(err, queueFull) {
		return fmt.Errorf("err = %v, want a match for ErrQueueFull", err)
	}
	if !strings.Contains(err.Error(), "exceeds the per-write limit of 64 MiB") {
		return fmt.Errorf("err = %q does not name the 64 MiB limit", err)
	}
	return nil
}

// Row is one situation of the table.
type Row struct {
	Standalone bool   // the client is opened without WithEngine
	Engine     string // "std", "epoll", "io_uring" or "adaptive"; empty when standalone
	Native     bool   // the engine is epoll, io_uring or adaptive
	Route      string // "no-route", "async-route", "usesdriver-route" or "async-handlers"
	After      bool   // the client is opened after the server started
}

// EngineLoop reports whether a client opened WithEngine in this row is on a
// driver loop, for the drivers whose clients decide it by the server's routes
// (the Redis and memcached clients, and the PostgreSQL Pool): nothing marks the
// server as driver-aware, and the client is opened before Start, or after Start
// on the std engine. It is false for a standalone row: whether a client opened
// without an engine is on a loop is the driver's own rule (Redis: yes; memcached,
// the PostgreSQL Pool and Connector: no).
func (r Row) EngineLoop() bool {
	return !r.Standalone && r.Route == "no-route" && (!r.After || !r.Native)
}

// StreamingConnectorOnLoop reports whether a PostgreSQL Connector with
// WithStreaming is on a driver loop in this row. It does not look at the
// routes: it is on the driver's own loop with no engine, bound before the
// server starts (it stays there once the server has started) and on the std
// engine, and direct when bound to a started epoll, io_uring or adaptive server.
func (r Row) StreamingConnectorOnLoop() bool {
	return r.Standalone || !r.After || !r.Native
}

// Run runs use once for every row of the table. open builds the client: srv is
// the server the client is opened WithEngine on, or nil for the client opened
// without an engine. A write above Limit fails on a client on a driver loop and
// succeeds on one on a net.Conn; use decides which this is from the Row.
func Run[C any](t *testing.T, open func(t *testing.T, srv *celeris.Server) C, use func(t *testing.T, row Row, c C)) {
	t.Helper()
	t.Run("standalone", func(t *testing.T) {
		use(t, Row{Standalone: true}, open(t, nil))
	})
	engines := []struct {
		name   string
		engine celeris.EngineType
		native bool
	}{
		{"std", celeris.Std, false},
		{"epoll", celeris.Epoll, true},
		{"io_uring", celeris.IOUring, true},
		{"adaptive", celeris.Adaptive, true},
	}
	routes := []string{"no-route", "async-route", "usesdriver-route", "async-handlers"}
	for _, e := range engines {
		if e.engine == celeris.IOUring && !ioUringUsable(t) {
			continue
		}
		for _, route := range routes {
			for _, after := range []bool{false, true} {
				order := "before-start"
				if after {
					order = "after-start"
				}
				row := Row{Engine: e.name, Native: e.native, Route: route, After: after}
				t.Run(fmt.Sprintf("%s/%s/%s", e.name, route, order), func(t *testing.T) {
					srv := celeris.New(celeris.Config{Addr: "127.0.0.1:0", Engine: e.engine, AsyncHandlers: route == "async-handlers"})
					r := srv.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
					switch route {
					case "async-route":
						r.Async()
					case "usesdriver-route":
						r.UsesDriver()
					}
					var c C
					if after {
						start(t, srv)
						c = open(t, srv)
					} else {
						c = open(t, srv)
						start(t, srv)
					}
					use(t, row, c)
				})
			}
		}
	}
}

// ioUringUsable reports whether the kernel can run an io_uring engine. Without
// one the io_uring rows are not run and the log says so; with
// CELERIS_REQUIRE_IOURING_WORKERS=1 that is a failure. The probe runs once, and
// with the variable set a probe that finds no usable ring is retried for up to
// 10 s: the ring of an engine stopped a moment ago can still be charged to
// RLIMIT_MEMLOCK (the same reason test/server retries).
func ioUringUsable(t *testing.T) bool {
	t.Helper()
	require := os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1"
	ioProbeOnce.Do(func() {
		ok := func(p celerisengine.CapabilityProfile) bool {
			return p.IOUringTier >= celerisengine.High && p.ProvidedBuffers
		}
		ioProfile = probe.Probe()
		ioUsable = ok(ioProfile)
		for deadline := time.Now().Add(10 * time.Second); require && !ioUsable && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
			ioProfile = probe.Probe()
			ioUsable = ok(ioProfile)
		}
	})
	if ioUsable {
		return true
	}
	if require {
		t.Fatalf("io_uring tier=%s kernel=%s, and CELERIS_REQUIRE_IOURING_WORKERS=1 forbids dropping the io_uring rows", ioProfile.IOUringTier, ioProfile.KernelVersion)
	}
	t.Logf("io_uring tier=%s kernel=%s: the io_uring rows are not run", ioProfile.IOUringTier, ioProfile.KernelVersion)
	return false
}

var (
	ioProbeOnce sync.Once
	ioUsable    bool
	ioProfile   celerisengine.CapabilityProfile
)

// start starts srv on a loopback listener and returns when it answers; the
// cleanup stops it and waits for Start to return. A start that fails with
// ENOMEM (ring memory of an engine stopped a moment ago still charged to
// RLIMIT_MEMLOCK) is retried with a new listener for up to 10 s.
func start(t *testing.T, srv *celeris.Server) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- srv.StartWithListenerAndContext(ctx, ln) }()
		err = waitReady(srv, ln.Addr().String(), done)
		if err == nil {
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(15 * time.Second):
					t.Errorf("the server did not stop in 15 s")
				}
			})
			return
		}
		cancel()
		_ = ln.Close()
		if strings.Contains(err.Error(), "ENOMEM") && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		t.Fatalf("the server did not start: %v", err)
	}
}

// pingClient has a timeout: a server that accepts and never answers must not
// hang the wait past its own deadline.
var pingClient = &http.Client{Timeout: 2 * time.Second}

func waitReady(srv *celeris.Server, addr string, done <-chan error) error {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if err == nil {
				err = errors.New("start returned before the server was ready")
			}
			return err
		default:
		}
		if srv.Addr() != nil {
			if resp, err := pingClient.Get("http://" + addr + "/ping"); err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == 200 {
					return nil
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("the server did not answer in 15 s")
}

// Payload returns n bytes of pseudo-random data (the same bytes on every call,
// so the tests of a run share one buffer): a repeated pattern would not show a
// write that put the right bytes in the wrong place.
func Payload(n int) []byte {
	payloadOnce.Do(func() {
		payloadBuf = make([]byte, Sizes[len(Sizes)-1])
		var seed [32]byte
		copy(seed[:], "celeris-largewrite-1362")
		_, _ = rand.NewChaCha8(seed).Read(payloadBuf)
	})
	return payloadBuf[:n]
}

var (
	payloadOnce sync.Once
	payloadBuf  []byte
)
