//go:build linux

package h2cclose1759test

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/probe"
)

// The helpers below are COPIES of helpers of middleware/sse's own tests (package
// sse_test), which this package cannot import: each carries a one-line comment
// naming its original. They are unchanged in behaviour.

// Copied from middleware/sse/sse_disconnect_linux_test.go: sseNativeEngineKinds (the original stays; change both).
// sseNativeEngineKinds enumerates the native engines under test, mirroring
// middleware/websocket's engineKinds: epoll always, io_uring only when the
// probe reports a tier that actually works (High+ with provided buffers -
// see the inclusion policy in websocket/engine_linux_test.go).
func sseNativeEngineKinds(t *testing.T) []celeris.EngineType {
	t.Helper()
	kinds := []celeris.EngineType{celeris.Epoll}
	p := probe.Probe()
	if p.IOUringTier >= celerisengine.High && p.ProvidedBuffers {
		kinds = append(kinds, celeris.IOUring)
		t.Logf("io_uring tier=%s kernel=%s - including in test matrix", p.IOUringTier.String(), p.KernelVersion)
	} else {
		t.Logf("io_uring tier=%s kernel=%s - skipping IOUring sub-tests", p.IOUringTier.String(), p.KernelVersion)
	}
	return kinds
}

// Copied from middleware/sse/sse_disconnect_linux_test.go: startSSEServerCfg (the original stays; change both).
// startSSEServerCfg is startSSEServer with the server's Config given whole,
// for a test that sets timeouts (celeris#888 item 38).
func startSSEServerCfg(tb testing.TB, cfg celeris.Config, routeAsync bool, h celeris.HandlerFunc) (string, func()) {
	tb.Helper()
	began := time.Now()
	deadline := began.Add(startRetryWindow)
	retries := 0
	for {
		addr, shutdown, err := trySSEServer(tb, cfg, routeAsync, h)
		if err == nil {
			if retries > 0 {
				tb.Logf("startSSEServer: started after %d retries in %v", retries, time.Since(began).Round(time.Millisecond))
			}
			return addr, shutdown
		}
		switch classifyStart(err.Error(), func() bool { return ioUringExists(tb) }, time.Now().Before(deadline)) {
		case startRetry:
			if retries == 0 {
				tb.Logf("startSSEServer: retrying a Start that failed: %v", err)
			}
			retries++
			time.Sleep(2 * time.Millisecond)
		case startSkip:
			tb.Skipf("engine unavailable on this runner: %v", err)
		default:
			tb.Fatalf("server start (after %d retries): %v", retries, err)
		}
	}
}

// Copied from middleware/sse/sse_disconnect_linux_test.go: trySSEServer (the original stays; change both). DIFFERENCE: this copy skips the 300 ms rebind wait for std (std does not rebind), to keep this package short; the original keeps it for every engine, as on main.
// trySSEServer is one attempt at startSSEServer: a new server and a new
// listener, so a retry never reuses a listener that a failed Start closed.
// It returns the error instead of failing the test, so the caller can
// classify it (classifyStart).
func trySSEServer(tb testing.TB, cfg celeris.Config, routeAsync bool, h celeris.HandlerFunc) (string, func(), error) {
	tb.Helper()
	s := celeris.New(cfg)
	r := s.GET("/events", h)
	if routeAsync {
		r.Async()
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	serverCtx, serverCancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(serverCtx, ln) }()

	// Readiness poll: the native engines rebind the port via SO_REUSEPORT,
	// so the listener we passed in is not the one that ends up serving.
	// A Start that returns first is reported at once, with its own error,
	// not after the 30 s deadline (celeris#706).
	deadline := time.Now().Add(30 * time.Second)
	var addr string
	for addr == "" {
		select {
		case err := <-done:
			_ = ln.Close()
			serverCancel()
			if err != nil {
				return "", nil, err
			}
			return "", nil, errors.New("server start returned nil before the server was ready")
		default:
		}
		if time.Now().After(deadline) {
			serverCancel()
			_ = ln.Close()
			return "", nil, errors.New("server not ready within 30s, and Start has not returned")
		}
		if a := s.Addr(); a != nil {
			c, err := net.DialTimeout("tcp", a.String(), 100*time.Millisecond)
			if err == nil {
				_ = c.Close()
				addr = a.String()
			}
		}
		if addr == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	// Let the SO_REUSEPORT close-and-rebind settle before driving real
	// clients (a probe connection can be accepted and RST during the flip).
	// (std does not rebind: nothing flips, so nothing to wait for.)
	if cfg.Engine != celeris.Std {
		time.Sleep(300 * time.Millisecond)
	}
	return addr, func() {
		serverCancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			tb.Log("server goroutine did not exit within 10s")
		}
	}, nil
}

// Copied from middleware/sse/sse_start_retry_linux_test.go: startRetryWindow (the original stays; change both).
// The start helpers of this package (startSSEServer and TestSSEOnNativeEngines)
// share one rule for a Start that fails. The io_uring ring memory is charged to
// RLIMIT_MEMLOCK per user, so a start made while another test binary holds
// rings fails although nothing is wrong: either io_uring_setup answers ENOMEM,
// or the engine's own probe does and the engine reports "io_uring not
// available". Both are retried with a new server and listener for
// startRetryWindow, as startSSE732 does, when io_uring exists on this host
// (ioUringExists). After the window the test fails; it skips only when io_uring
// does not exist here at all.
const startRetryWindow = 10 * time.Second

// Copied from middleware/sse/sse_start_retry_linux_test.go: startFailure (the original stays; change both).
// startFailure is what a helper does with a Start that failed.
type startFailure int

const (
	startRetry startFailure = iota // a new server and listener, after a pause
	startFail                      // a real failure: fail the test
	startSkip                      // io_uring does not work on this runner: skip
)

// Copied from middleware/sse/sse_start_retry_linux_test.go: classifyStart (the original stays; change both).
// classifyStart decides what a failed Start means. msg is the Start error.
// exists is consulted only for an io_uring failure that is not ENOMEM, and
// reports whether io_uring exists on this host (works, or is only short of
// memory). retryLeft says whether the retry window is still open.
func classifyStart(msg string, exists func() bool, retryLeft bool) startFailure {
	if strings.Contains(msg, "cannot allocate memory") {
		// io_uring_setup answered ENOMEM, so io_uring exists on this host; the
		// RLIMIT_MEMLOCK charge of other rings is what is failing. The probe
		// would fail with the same ENOMEM and report "no io_uring", so it is
		// not consulted: inside the window the start is retried, after it the
		// test fails (it must not skip where io_uring works).
		if retryLeft {
			return startRetry
		}
		return startFail
	}
	if strings.Contains(msg, "io_uring") || strings.Contains(msg, "not available") {
		// The engine's own probe can fail with that ENOMEM and then reports
		// "io_uring not available on this system", without the word ENOMEM
		// (celeris#888 item 31, seen at 4 MiB of memlock). So the answer is
		// the test's own look at the host: io_uring does not exist (skip), or it
		// does and the start failed (retry inside the window, fail after it).
		if !exists() {
			return startSkip
		}
		if retryLeft {
			return startRetry
		}
		return startFail
	}
	return startFail
}

// Copied from middleware/sse/sse_start_retry_linux_test.go: ioUringExists (the original stays; change both).
// ioUringExists reports whether io_uring exists on this host: a raw
// io_uring_setup answers ENOMEM (it exists, and is short of memory), or the
// probe finds a tier of High or better with provided buffers (it works).
func ioUringExists(tb testing.TB) bool {
	if ioUringSetupErrno() == unix.ENOMEM {
		return true
	}
	usable, _ := c714ProbeIOUring(tb)
	return usable
}

// Copied from middleware/sse/sse_start_retry_linux_test.go: ioUringSetupErrno (the original stays; change both).
// ioUringSetupErrno makes one io_uring_setup call and returns its errno, 0 when
// it worked (the ring is closed again).
func ioUringSetupErrno() unix.Errno {
	var params [120]byte // sizeof(struct io_uring_params)
	fd, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 4, uintptr(unsafe.Pointer(&params[0])), 0)
	if errno == 0 {
		_ = unix.Close(int(fd))
	}
	return errno
}

// Copied from middleware/sse/lasteventid_alias_linux_test.go: c714ProbeIOUring (the original stays; change both).
// c714ProbeIOUring probes the kernel's io_uring support. With
// CELERIS_REQUIRE_IOURING_WORKERS=1 a probe that finds no usable ring is
// retried for up to 10 s before the io_uring arms count as missing: the
// probe's ring can fail with ENOMEM against RLIMIT_MEMLOCK while the rings
// of engines stopped moments ago, or of another test binary run by the same
// user, are still charged (internal/engine/iouring/ring_budget_linux_test.go).
func c714ProbeIOUring(tb testing.TB) (usable bool, p celerisengine.CapabilityProfile) {
	p = probe.Probe()
	usable = p.IOUringTier >= celerisengine.High && p.ProvidedBuffers
	if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") != "1" {
		return usable, p
	}
	deadline := time.Now().Add(10 * time.Second)
	for round := 1; !usable && time.Now().Before(deadline); round++ {
		// One line per round, so a CI log shows that the probe fired and how long it
		// kept failing. Rounds are 10 ms apart, so this is at most about 1000 lines.
		tb.Logf("c714ProbeIOUring: retry round %d, no usable io_uring ring yet (tier %v, provided buffers %t)", round, p.IOUringTier, p.ProvidedBuffers)
		time.Sleep(10 * time.Millisecond)
		p = probe.Probe()
		usable = p.IOUringTier >= celerisengine.High && p.ProvidedBuffers
	}
	return usable, p
}

// Copied from middleware/sse/sse_nonreading_888_linux_test.go: nonReadCell888 (the original stays; change both).
// nonReadCell888 is one engine configuration of the matrix.
type nonReadCell888 struct {
	name   string
	engine celeris.EngineType
	async  bool
	// routeAsync marks /events .Async(): on HTTP/2 the stream then runs on the
	// worker pool (the cells of sse_nonreading_h2c_884_linux_test.go).
	routeAsync bool
}

// Copied from middleware/sse/sse_nonreading_888_linux_test.go: nonReadCells888 (the original stays; change both).
func nonReadCells888(t *testing.T) []nonReadCell888 {
	t.Helper()
	var cells []nonReadCell888
	hasURing := false
	for _, kind := range sseNativeEngineKinds(t) {
		if kind == celeris.IOUring {
			hasURing = true
		}
		cells = append(cells,
			nonReadCell888{kind.String() + "/async", kind, true, false},
			nonReadCell888{kind.String() + "/sync", kind, false, false},
		)
	}
	if hasURing {
		cells = append(cells, nonReadCell888{"adaptive/async", celeris.Adaptive, true, false})
	}
	// std is the control: its writes are bounded by WriteTimeout one at a time.
	return append(cells, nonReadCell888{"std/async", celeris.Std, true, false})
}
