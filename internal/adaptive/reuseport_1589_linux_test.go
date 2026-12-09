//go:build linux

package adaptive

import (
	"context"
	"errors"
	"net"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/portcheck"
	"github.com/goceleris/celeris/internal/probe"
	"github.com/goceleris/celeris/internal/resource"
)

// celeris#1589 inside the adaptive engine: New checks the address before it
// takes the port hold, and an address another socket listens on is refused,
// with no hold taken; Listen returns the refusal before the start engine
// binds. The sub-engines never check, so a switch, both ways and back, is
// never refused by the check.

func cfg1589(addr string, share bool) resource.Config {
	return resource.Config{Addr: addr, Protocol: engine.HTTP1, Resources: resource.Resources{Workers: 2}, ReusePort: share}
}

// startRefused1589 runs New and then Listen on cfg and returns the start's
// error: New's, or Listen's, which is where the refusal is returned. An engine
// that starts is stopped, and the error is nil.
func startRefused1589(t *testing.T, cfg resource.Config) error {
	t.Helper()
	e, err := New(cfg, respHandler{}, nil)
	if err != nil {
		return err
	}
	if e.refused != nil && e.portHold.Load() != nil {
		t.Errorf("New refused %q and still took the port hold", cfg.Addr)
	}
	stop, err := startAndServe(t, e)
	if err != nil {
		_ = e.Shutdown(context.Background())
		return err
	}
	stop()
	return nil
}

// TestAdaptiveNewRefusesAListenedAddress1589: an engine on an address a
// net.Listen listener or another adaptive engine listens on is refused
// (ErrAddrInUse, EADDRINUSE) before its start engine binds, with no hold
// taken; with ReusePort it does not check.
func TestAdaptiveNewRefusesAListenedAddress1589(t *testing.T) {
	t.Run("net.Listen", func(t *testing.T) {
		owner, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = owner.Close() }()
		in := owner.Addr().String()
		if err := startRefused1589(t, cfg1589(in, false)); !errors.Is(err, portcheck.ErrAddrInUse) || !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatalf("an engine on %q beside a net.Listen listener: %v, want ErrAddrInUse and EADDRINUSE", in, err)
		}
	})
	for _, se := range startEngines {
		t.Run("adaptive-on-"+se.env, func(t *testing.T) {
			if se.want == engine.IOUring && !probe.Probe().IOUringTier.Available() {
				skipOrFailUpswitch662(t, "io_uring unavailable here: cannot start adaptive on it")
			}
			t.Setenv("CELERIS_ADAPTIVE_START", se.env)
			a, err := New(cfg1589("127.0.0.1:0", false), respHandler{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			stop, err := startAndServe(t, a)
			if err != nil {
				_ = a.Shutdown(context.Background())
				t.Fatalf("first engine: %v", err)
			}
			defer stop()
			in := a.Addr().String()
			if err := startRefused1589(t, cfg1589(in, false)); !errors.Is(err, portcheck.ErrAddrInUse) {
				t.Errorf("an engine on %q beside a running adaptive engine: %v, want ErrAddrInUse", in, err)
			}
			if st, err := getStatus(in); st != 200 {
				t.Errorf("the first engine after the refusal: %d %v", st, err)
			}
		})
	}
}

// TestAdaptiveSwitchesWithTheCheck1589: an adaptive engine with the check on
// switches to the other sub-engine and back, twice, and serves after every
// switch: the incoming sub-engine binds beside the outgoing one's listeners
// and is never refused. A second engine is still refused after the switches.
func TestAdaptiveSwitchesWithTheCheck1589(t *testing.T) {
	t.Setenv("CELERIS_ADAPTIVE_START", "epoll")
	e, err := New(cfg1589("127.0.0.1:0", false), respHandler{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := startAndServe(t, e)
	if err != nil {
		_ = e.Shutdown(context.Background())
		t.Fatal(err)
	}
	defer stop()
	addr := e.Addr().String()
	for i, want := range []engine.EngineType{engine.IOUring, engine.Epoll, engine.IOUring, engine.Epoll} {
		forceSwitchTo(t, e, want)
		for k := range 8 {
			if st, err := getStatus(addr); st != 200 {
				t.Fatalf("switch %d to %v, request %d: %d %v", i+1, want, k, st, err)
			}
		}
	}
	m := e.Metrics()
	t.Logf("celeris1589 adaptive switches: %d, ErrorListenerRecreate %d", m.AdaptiveSwitches, m.ErrorListenerRecreate)
	if m.ErrorListenerRecreate != 0 {
		t.Errorf("ErrorListenerRecreate = %d after the switches", m.ErrorListenerRecreate)
	}
	if err := startRefused1589(t, cfg1589(addr, false)); !errors.Is(err, portcheck.ErrAddrInUse) {
		t.Errorf("a second engine on %s after the switches: %v, want ErrAddrInUse", addr, err)
	}
}

// TestAdaptivePreBoundListenerChecksAfterTheClose1589: with a pre-bound
// listener New checks nothing; the start sub-engine closes the listener and
// then checks, so the listener never trips the check, and a listener whose
// address another engine still listens on is refused at Listen.
func TestAdaptivePreBoundListenerChecksAfterTheClose1589(t *testing.T) {
	t.Setenv("CELERIS_ADAPTIVE_START", "epoll")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := cfg1589("", false)
	c.Listener = ln
	e, err := New(c, respHandler{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := startAndServe(t, e)
	if err != nil {
		_ = e.Shutdown(context.Background())
		t.Fatalf("a pre-bound listener tripped the check: %v", err)
	}
	defer stop()
	port := e.Addr().(*net.TCPAddr).Port
	if st, err := getStatus("127.0.0.1:" + strconv.Itoa(port)); st != 200 {
		t.Fatalf("GET: %d %v", st, err)
	}
	forceSwitchTo(t, e, engine.IOUring)
	if st, err := getStatus("127.0.0.1:" + strconv.Itoa(port)); st != 200 {
		t.Fatalf("GET after the switch: %d %v", st, err)
	}
}

// heldReuseAddr1589 makes, on a free port, the state the TIME_WAIT ends of a
// listener without SO_REUSEPORT leave for the bind rules, without their
// timing: a dual-stack socket bound to [::]:port with SO_REUSEADDR and no
// SO_REUSEPORT, never listening, kept until the test ends. The exclusive hold
// (SO_REUSEPORT, no SO_REUSEADDR) cannot bind beside it, which is asserted as
// leaveTimeWait asserts it; the shared hold, the probe and the sub-engines'
// listeners bind beside it. (leaveTimeWait's TIME_WAIT end failed to appear
// within its 3 s in 2 of about 12 runs of this test in a container; the
// pinned celeris#616 tests keep using it.) It returns the port.
func heldReuseAddr1589(t *testing.T) int {
	t.Helper()
	requireDualStack616(t, false)
	fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	_ = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0)
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		t.Fatalf("SO_REUSEADDR: %v", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrInet6{}); err != nil {
		t.Fatalf("bind [::]:0: %v", err)
	}
	sa, err := unix.Getsockname(fd)
	if err != nil {
		t.Fatalf("getsockname: %v", err)
	}
	port := sa.(*unix.SockaddrInet6).Port
	ex, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	defer func() { _ = unix.Close(ex) }()
	_ = unix.SetsockoptInt(ex, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0)
	_ = unix.SetsockoptInt(ex, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	if err := unix.Bind(ex, &unix.SockaddrInet6{Port: port}); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("fixture: an SO_REUSEPORT-only socket bound beside the SO_REUSEADDR socket on port %d (err %v): the state under test was not made", port, err)
	}
	return port
}

// TestAdaptiveSharedHoldGapIsClosed1589: on a port where the exclusive hold
// cannot be bound (the state the TIME_WAIT ends of a listener without
// SO_REUSEPORT leave; heldReuseAddr1589 makes it), New can take only the
// shared hold, which does not refuse another server's probe, so two engines
// both pass New. The start engine checks again in Listen: of the two, exactly
// one starts, and the other is refused with ErrAddrInUse.
func TestAdaptiveSharedHoldGapIsClosed1589(t *testing.T) {
	for _, se := range startEngines {
		t.Run(se.env, func(t *testing.T) {
			if se.want == engine.IOUring && !probe.Probe().IOUringTier.Available() {
				skipOrFailUpswitch662(t, "io_uring unavailable here: cannot start adaptive on it")
			}
			t.Setenv("CELERIS_ADAPTIVE_START", se.env)
			port := heldReuseAddr1589(t)
			in := ":" + strconv.Itoa(port)
			a, err := New(cfg1589(in, false), respHandler{}, nil)
			if err != nil {
				t.Fatalf("first New: %v", err)
			}
			b, err := New(cfg1589(in, false), respHandler{}, nil)
			if err != nil {
				_ = a.Shutdown(context.Background())
				t.Fatalf("second New beside the first's shared hold: %v (want it to pass New: the gap this test closes is at Listen)", err)
			}
			stopA, errA := startAndServe(t, a)
			stopB, errB := startAndServe(t, b)
			t.Logf("celeris1589 shared hold: start=%s first=%v second=%v", se.env, errA, errB)
			if stopA != nil {
				defer stopA()
			} else {
				_ = a.Shutdown(context.Background())
			}
			if stopB != nil {
				defer stopB()
			} else {
				_ = b.Shutdown(context.Background())
			}
			if errA != nil {
				t.Fatalf("the first engine did not start: %v", errA)
			}
			if !errors.Is(errB, portcheck.ErrAddrInUse) {
				t.Errorf("the second engine on %s: %v, want ErrAddrInUse (both started beside the TIME_WAIT ends)", in, errB)
			}
		})
	}
}
