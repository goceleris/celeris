//go:build linux

package celeris_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// listenForStart1104 gives startPicked1104 the listener it picks its port with.
// A variable so a test can make two starters pick the same port, which two
// parallel test cells of one process do now and then: net.Listen on ":0" hands a
// port out again as soon as it is closed.
var listenForStart1104 = func() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }

// startPicked1104 builds a server with cfg (Addr is set here) and routes, starts
// it on a listener it picked, and returns it with its address and Start's result
// channel once ready reports it up. The listener is handed to the server
// (StartWithListener). On the std engine, which serves on that listener, the
// port is never free between the pick and the bind: another cell picking the
// same one gets a different port, and a readiness probe can only be answered by
// this server. The epoll, io_uring and adaptive engines close the supplied
// listener inside Listen and rebind its address with SO_REUSEPORT, so there the
// hand-off only shortens the window to the close and the rebind, and two native
// servers that both win the port both bind it, without an error, and share it
// (see TestStartersForcedOntoOnePortEndOnPortsOfTheirOwn1104). celeris#1584
// closes that window for the starters of this package: pickMu1584 is held from
// the pick until the server's own engine is listening, and the port is then
// checked for listeners that are not this server's (checkOwnListeners1584). A
// ring ENOMEM is retried for the window (startRetrying1104; a fresh server and
// port per try) and a start that fails otherwise fails t. ready is given the
// server, its address and Start's result channel and must return Start's error
// if it comes first.
func startPicked1104(t testing.TB, cfg celeris.Config, routes func(*celeris.Server), ready func(s *celeris.Server, addr string, done <-chan error) error) (*celeris.Server, string, chan error) {
	t.Helper()
	return startPickedWith1104(t, cfg, routes, (*celeris.Server).StartWithListener, ready)
}

// startPickedCtx1104 is startPicked1104 for the starters that stop their server
// by cancelling the context Start runs under: it calls StartWithListenerAndContext,
// which shares StartWithContext's shutdown (listenUntilCancelled). ctx is not
// cancelled here; a try that fails is stopped with Shutdown.
func startPickedCtx1104(ctx context.Context, t testing.TB, cfg celeris.Config, routes func(*celeris.Server), ready func(s *celeris.Server, addr string, done <-chan error) error) (*celeris.Server, string, chan error) {
	t.Helper()
	return startPickedWith1104(t, cfg, routes, func(s *celeris.Server, ln net.Listener) error { return s.StartWithListenerAndContext(ctx, ln) }, ready)
}

// startPickedWith1104 is the body of startPicked1104 and startPickedCtx1104:
// start is how the server is started on the listener.
//
// celeris#1584: two parallel cells of TestShutdownPartialHeadHeld_1225
// (io_uring/ka-frag and adaptive/ka-frag) were started on the same picked port,
// 1.5 ms apart: both native engines closed the picked listener and rebound the
// port with SO_REUSEPORT, so the two servers shared it and each accepted part of
// the other's connections, which no check of the test can tell. Each try
// therefore holds pickMu1584 from the pick until the server's own engine is
// listening (waitOwnListening1584). From then on the port has this engine's
// listening sockets on it, and a later pick of this process (a net.Listen on
// port 0) is never given it. Then the port's listening sockets are counted
// (checkOwnListeners1584): one that is not this server's comes from a starter
// the lock does not order (another helper of the package, another test binary)
// and fails the start loudly: the error is not one retryStart1104 retries, so
// startRetrying1104 fails t with it. ready runs after the lock is released, so a slow
// readiness probe does not hold up the other cells' starts.
func startPickedWith1104(t testing.TB, cfg celeris.Config, routes func(*celeris.Server), start func(*celeris.Server, net.Listener) error, ready func(s *celeris.Server, addr string, done <-chan error) error) (*celeris.Server, string, chan error) {
	t.Helper()
	var (
		s    *celeris.Server
		addr string
		done chan error
	)
	startRetrying1104(t, "server start", func() error {
		pickMu1584.Lock()
		locked := true
		unlock := func() {
			if locked {
				locked = false
				pickMu1584.Unlock()
			}
		}
		defer unlock() // also when t.Fatal ends the goroutine
		ln, err := listenForStart1104()
		if err != nil {
			t.Fatal(err)
		}
		addr = ln.Addr().String()
		cfg.Addr = addr // the adaptive engine wants Addr to be its listener's address
		s = celeris.New(cfg)
		routes(s)
		done = make(chan error, 1)
		go func(s *celeris.Server, ln net.Listener, done chan error) { done <- start(s, ln) }(s, ln, done)
		stop := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.Shutdown(ctx)
			cancel()
			_ = ln.Close()
		}
		if err := waitOwnListening1584(s, done); err != nil {
			unlock()
			stop()
			return fmt.Errorf("Start returned before the server was listening: %w", err)
		}
		var guard error
		if portGuard1584 {
			guard = checkOwnListeners1584(s, addr)
		}
		unlock()
		if guard != nil {
			stop()
			return guard // not retried: startRetrying1104 fails t with it
		}
		if err := ready(s, addr, done); err != nil {
			stop()
			return fmt.Errorf("Start returned before the server was ready: %w", err)
		}
		return nil
	})
	return s, addr, done
}

// pickMu1584 orders the starters of this process (startPickedWith1104) from
// the pick of a port until the server's engine is listening on it
// (celeris#1584).
var pickMu1584 sync.Mutex

// portGuard1584 turns checkOwnListeners1584 on in startPickedWith1104. Only
// the reproduction of celeris#1584 (repro1584_linux_test.go, build tag
// repro1584) turns it off, to put two servers on one port on purpose.
var portGuard1584 = true

// ownListeningWithin1584 bounds the wait for a server's own engine to listen.
const ownListeningWithin1584 = 20 * time.Second

// waitOwnListening1584 returns once s's own engine has bound its address:
// Server.Addr is published by the epoll and io_uring engines only after every
// loop or worker has bound its listener, by adaptive after its active
// sub-engine has, and by std when it serves on the handed listener. A /ping
// answer is not that: another server on the same port can give it. It returns
// Start's error if Start returns first.
func waitOwnListening1584(s *celeris.Server, done <-chan error) error {
	deadline := time.Now().Add(ownListeningWithin1584)
	for s.Addr() == nil {
		select {
		case err := <-done:
			if err == nil {
				err = errors.New("Start returned nil before the engine was listening")
			}
			return err
		default:
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the engine is not listening %v after Start", ownListeningWithin1584)
		}
		time.Sleep(time.Millisecond)
	}
	return nil
}

// checkOwnListeners1584 counts the listening TCP sockets (IPv4 and IPv6) that
// a connect to addr can reach, and fails when there are more than s's own
// engine has: one listening socket per loop (epoll), per worker (io_uring),
// per loop or worker of the active sub-engine (adaptive, whose standby is
// built later, on a switch, and then adds its own to Workers as well), and the
// handed listener (std). The sockets are counted before the engine's Workers
// are read, so a standby built in between can only raise the allowance. A
// count above it is a second server on the port, which the process lock
// cannot see when it was started by another helper of the package or by
// another test binary on the machine.
func checkOwnListeners1584(s *celeris.Server, addr string) error {
	_, sport, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(sport)
	if err != nil {
		return err
	}
	n, err := listenersOn1584(port)
	if err != nil {
		return nil // no /proc/net/tcp: the lock is all there is
	}
	info := s.EngineInfo()
	if info == nil {
		return fmt.Errorf("port %d: the server has no engine after it was listening", port)
	}
	own := info.Metrics.Workers
	if info.Type == celeris.Std {
		own = 1
	}
	if n > own {
		return fmt.Errorf("port %d has %d listening sockets and this server's %s engine has %d: another server is listening on the port picked for this one (celeris#1584)", port, n, info.Type, own)
	}
	return nil
}

// listenersOn1584 counts the sockets in state LISTEN on port in
// /proc/net/tcp and /proc/net/tcp6 whose local address takes a connect to
// 127.0.0.1: 127.0.0.1 itself, the wildcard, and their IPv4-mapped forms.
func listenersOn1584(port int) (int, error) {
	reach := map[string]bool{
		"0100007F":                         true, // 127.0.0.1
		"00000000":                         true, // 0.0.0.0
		"00000000000000000000000000000000": true, // ::
		"0000000000000000FFFF00000100007F": true, // ::ffff:127.0.0.1
		"0000000000000000FFFF000000000000": true, // ::ffff:0.0.0.0
	}
	n := 0
	for i, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(name)
		if err != nil {
			if i == 0 {
				return 0, err
			}
			continue // no IPv6
		}
		for _, line := range strings.Split(string(b), "\n")[1:] {
			f := strings.Fields(line)
			if len(f) < 4 || f[3] != "0A" { // 0A: TCP_LISTEN
				continue
			}
			ip, hexPort, ok := strings.Cut(f[1], ":")
			if !ok || !reach[strings.ToUpper(ip)] {
				continue
			}
			if p, err := strconv.ParseInt(hexPort, 16, 32); err == nil && int(p) == port {
				n++
			}
		}
	}
	return n, nil
}

// startPickedPing1104 is startPicked1104 for the starters of this package that
// register their routes (and a /ping, in whatever order they need) and wait for
// /ping to answer: it also registers the cleanup they all had, a Shutdown of the
// server and a wait for Start to return.
func startPickedPing1104(t testing.TB, cfg celeris.Config, routes func(*celeris.Server)) (*celeris.Server, string) {
	t.Helper()
	s, addr, done := startPicked1104(t, cfg, routes, func(_ *celeris.Server, addr string, done <-chan error) error { return waitReady761(addr, done) })
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Errorf("Start did not return within 15s of Shutdown")
		}
	})
	return s, addr
}

// ping1104 registers the /ping route startPickedPing1104's readiness probe uses.
func ping1104(s *celeris.Server) {
	s.GET("/ping", func(c *celeris.Context) error { return c.String(http.StatusOK, "ok") })
}
