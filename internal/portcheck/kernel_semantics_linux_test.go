//go:build linux

package portcheck

import (
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The kernel's bind rules the check stands on (celeris#1589), asserted on the
// kernel the test runs on, which it names in its log: the CI runners' kernels
// as well as a developer's. Every socket here is raw, so these are the rules
// themselves, not the engines.
//
// "probe" is the check's socket: SO_REUSEADDR only, bound, never listening.
// "loop" is a native engine's listen socket: SO_REUSEADDR and SO_REUSEPORT,
// bound and listening (epoll and io_uring createListenSocket).

type sockOpts struct {
	v6        bool
	ip        net.IP
	reuseAddr bool
	reusePort bool
	v6only    int // -1: the host's default
	listen    bool
}

func mk(o sockOpts, port int) (int, error) {
	fam := unix.AF_INET
	if o.v6 {
		fam = unix.AF_INET6
	}
	fd, err := unix.Socket(fam, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("socket: %w", err)
	}
	if o.reuseAddr {
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
	}
	if o.reusePort {
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	}
	var sa unix.Sockaddr
	if o.v6 {
		if o.v6only >= 0 {
			_ = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, o.v6only)
		}
		s := &unix.SockaddrInet6{Port: port}
		copy(s.Addr[:], o.ip.To16())
		sa = s
	} else {
		s := &unix.SockaddrInet4{Port: port}
		copy(s.Addr[:], o.ip.To4())
		sa = s
	}
	if err := unix.Bind(fd, sa); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("bind: %w", err)
	}
	if o.listen {
		if err := unix.Listen(fd, 128); err != nil {
			_ = unix.Close(fd)
			return -1, fmt.Errorf("listen: %w", err)
		}
	}
	return fd, nil
}

func freePort(t testing.TB) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return p
}

func kernel() string {
	var u unix.Utsname
	_ = unix.Uname(&u)
	return unix.ByteSliceToString(u.Release[:]) + " " + unix.ByteSliceToString(u.Machine[:])
}

func res(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, unix.EADDRINUSE):
		return "EADDRINUSE"
	default:
		return err.Error()
	}
}

var (
	probe4  = sockOpts{ip: net.IPv4zero, reuseAddr: true, v6only: -1}
	loop4   = sockOpts{ip: net.IPv4zero, reuseAddr: true, reusePort: true, v6only: -1, listen: true}
	loop4b  = sockOpts{ip: net.IPv4zero, reuseAddr: true, reusePort: true, v6only: -1}
	hold4   = sockOpts{ip: net.IPv4zero, reusePort: true, v6only: -1}
	sharH4  = sockOpts{ip: net.IPv4zero, reuseAddr: true, reusePort: true, v6only: -1}
	stdLike = sockOpts{ip: net.IPv4zero, reuseAddr: true, v6only: -1, listen: true}
)

// expect runs one step: mk(o, port) must give want ("ok" or "EADDRINUSE").
// It returns the descriptor (or -1), closed at the end of the test.
func expect(t *testing.T, step string, o sockOpts, port int, want string) int {
	t.Helper()
	fd, err := mk(o, port)
	got := res(err)
	t.Logf("kernel %s: %s: %s", kernel(), step, got)
	if got != want {
		t.Errorf("%s: %s, want %s (kernel %s)", step, got, want, kernel())
	}
	if fd >= 0 {
		t.Cleanup(func() { _ = unix.Close(fd) })
	}
	return fd
}

// TestKernelProbeBesideLoops1589: the loops bind and listen beside a bound
// probe (the check never refuses its own server); a probe is refused by any
// listener on an overlapping address and by the exclusive start hold, and not
// by another probe, a loop that has not listened yet, or the shared hold.
func TestKernelProbeBesideLoops1589(t *testing.T) {
	t.Logf("kernel %s", kernel())

	port := freePort(t)
	p := expect(t, "a probe binds", probe4, port, "ok")
	for i := range 4 {
		expect(t, fmt.Sprintf("loop %d binds and listens beside the bound probe", i), loop4, port, "ok")
	}
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		t.Errorf("a dial to the loops beside the probe: %v", err)
	} else {
		_ = c.Close()
	}
	_ = p
	expect(t, "a second probe while the loops listen", probe4, port, "EADDRINUSE")
	expect(t, "a 127.0.0.1 probe while 0.0.0.0 loops listen", sockOpts{ip: net.IPv4(127, 0, 0, 1), reuseAddr: true, v6only: -1}, port, "EADDRINUSE")

	port = freePort(t)
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	expect(t, "a probe beside a net.Listen listener", probe4, port, "EADDRINUSE")

	port = freePort(t)
	expect(t, "an exclusive hold (adaptive's, the start hold)", hold4, port, "ok")
	expect(t, "a probe beside the exclusive hold", probe4, port, "EADDRINUSE")

	port = freePort(t)
	expect(t, "adaptive's shared hold", sharH4, port, "ok")
	expect(t, "a probe beside the shared hold", probe4, port, "ok")

	port = freePort(t)
	pa, _ := mk(probe4, port)
	expect(t, "the exclusive hold beside a bound probe", hold4, port, "EADDRINUSE")
	_ = unix.Close(pa)

	port = freePort(t)
	expect(t, "a loop socket bound, not yet listening", loop4b, port, "ok")
	expect(t, "a probe beside it", probe4, port, "ok")

	port = freePort(t)
	expect(t, "a probe", probe4, port, "ok")
	expect(t, "another probe beside it", probe4, port, "ok")

	// The start hold of epoll and io_uring (Start): after the probe closes.
	port = freePort(t)
	pa, _ = mk(probe4, port)
	_ = unix.Close(pa)
	expect(t, "the start hold after the probe", hold4, port, "ok")
	expect(t, "another server's probe beside the start hold", probe4, port, "EADDRINUSE")
	for i := range 4 {
		expect(t, fmt.Sprintf("loop %d beside the start hold", i), loop4, port, "ok")
	}
	expect(t, "another server's probe beside the hold and the loops", probe4, port, "EADDRINUSE")
}

// TestKernelRestartBesideTimeWait1589: after a listener stopped with ends in
// TIME_WAIT and ESTABLISHED children still open, the probe and the loops bind
// (a restart at once is not refused); the start hold binds after a native
// engine's listener, not after one without SO_REUSEPORT.
func TestKernelRestartBesideTimeWait1589(t *testing.T) {
	for _, prev := range []struct {
		name     string
		o        sockOpts
		wantHold string
	}{
		{"a native engine's loop", loop4, "ok"},
		{"a net.Listen-like listener", stdLike, "EADDRINUSE"},
	} {
		t.Run(prev.name, func(t *testing.T) {
			port := freePort(t)
			lfd, err := mk(prev.o, port)
			if err != nil {
				t.Fatal(err)
			}
			var kept []int
			for i := range 20 {
				c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Close() })
				nfd, _, err := unix.Accept(lfd)
				if err != nil {
					t.Fatal(err)
				}
				if i < 10 {
					_ = unix.Close(nfd) // the server closes first: TIME_WAIT on its end
				} else {
					kept = append(kept, nfd)
				}
			}
			_ = unix.Close(lfd)
			t.Cleanup(func() {
				for _, fd := range kept {
					_ = unix.Close(fd)
				}
			})
			p, err := mk(probe4, port)
			t.Logf("kernel %s: probe after %s stopped (10 TIME_WAIT, 10 ESTABLISHED): %s", kernel(), prev.name, res(err))
			if err != nil {
				t.Errorf("the probe after %s stopped: %v, want ok: a restart would be refused", prev.name, err)
			} else {
				_ = unix.Close(p)
			}
			h := expect(t, "the start hold", hold4, port, prev.wantHold)
			for i := range 4 {
				expect(t, fmt.Sprintf("loop %d", i), loop4, port, "ok")
			}
			if h >= 0 {
				_ = unix.Close(h)
			}
		})
	}
}

// TestKernelOverlappingAddresses1589: which pairs of addresses refuse a probe.
// A probe is refused by a listener exactly where a net.Listen-like listener
// (SO_REUSEADDR only) refuses it, and that is where the addresses overlap:
// the wildcard of a family covers its addresses, and a dual-stack IPv6
// wildcard covers IPv4 as well.
func TestKernelOverlappingAddresses1589(t *testing.T) {
	if ln, err := net.Listen("tcp6", "[::1]:0"); err != nil {
		if os.Getenv("CELERIS_REQUIRE_DUALSTACK") == "1" {
			t.Fatalf("no IPv6 loopback here: %v", err)
		}
		t.Skipf("no IPv6 loopback here: %v", err)
	} else {
		_ = ln.Close()
	}
	t.Logf("kernel %s", kernel())
	v4mapped := net.IPv4(127, 0, 0, 1)
	addrs := []struct {
		name string
		o    sockOpts
	}{
		{"0.0.0.0", sockOpts{ip: net.IPv4zero, v6only: -1}},
		{"127.0.0.1", sockOpts{ip: net.IPv4(127, 0, 0, 1), v6only: -1}},
		{"[::]/dual", sockOpts{v6: true, ip: net.IPv6zero, v6only: 0}},
		{"[::]/v6only", sockOpts{v6: true, ip: net.IPv6zero, v6only: 1}},
		{"[::1]", sockOpts{v6: true, ip: net.IPv6loopback, v6only: 0}},
		{"[::ffff:127.0.0.1]", sockOpts{v6: true, ip: v4mapped, v6only: 0}},
	}
	// overlap[x] lists the probes a listener on x refuses.
	overlap := map[string][]string{
		"0.0.0.0":            {"0.0.0.0", "127.0.0.1", "[::]/dual", "[::ffff:127.0.0.1]"},
		"127.0.0.1":          {"0.0.0.0", "127.0.0.1", "[::]/dual", "[::ffff:127.0.0.1]"},
		"[::]/dual":          {"0.0.0.0", "127.0.0.1", "[::]/dual", "[::]/v6only", "[::1]", "[::ffff:127.0.0.1]"},
		"[::]/v6only":        {"[::]/dual", "[::]/v6only", "[::1]"},
		"[::1]":              {"[::]/dual", "[::]/v6only", "[::1]"},
		"[::ffff:127.0.0.1]": {"0.0.0.0", "127.0.0.1", "[::]/dual", "[::ffff:127.0.0.1]"},
	}
	for _, x := range addrs {
		for _, y := range addrs {
			for _, kind := range []string{"native", "std-like"} {
				port := freePort(t)
				lo := x.o
				lo.reuseAddr, lo.listen = true, true
				lo.reusePort = kind == "native"
				lfd, err := mk(lo, port)
				if err != nil {
					t.Fatalf("%s listener on %s: %v", kind, x.name, err)
				}
				po := y.o
				po.reuseAddr = true
				pfd, perr := mk(po, port)
				if pfd >= 0 {
					_ = unix.Close(pfd)
				}
				_ = unix.Close(lfd)
				want := "ok"
				if slices.Contains(overlap[x.name], y.name) {
					want = "EADDRINUSE"
				}
				t.Logf("kernel %s: %s listener %-20s probe %-20s: %s", kernel(), kind, x.name, y.name, res(perr))
				if res(perr) != want {
					t.Errorf("%s listener on %s, probe on %s: %s, want %s", kind, x.name, y.name, res(perr), want)
				}
			}
		}
	}
}

// TestKernelStartWindow1589 measures, and only logs, what the check costs and
// how often two raw "servers" released at once both start when neither takes
// a start hold (celeris#1589 cases 3 and 5).
func TestKernelStartWindow1589(t *testing.T) {
	port := freePort(t)
	const n = 2000
	ds := make([]time.Duration, 0, n)
	for range n {
		t0 := time.Now()
		fd, err := mk(probe4, port)
		if err != nil {
			t.Fatal(err)
		}
		_ = unix.Close(fd)
		ds = append(ds, time.Since(t0))
	}
	slices.Sort(ds)
	t.Logf("kernel %s: probe socket+setsockopt+bind+close: median %v p99 %v max %v (n=%d)", kernel(), ds[n/2], ds[n*99/100], ds[n-1], n)

	for _, withHold := range []bool{false, true} {
		const trials = 300
		both := 0
		for range trials {
			port := freePort(t)
			var wg sync.WaitGroup
			var ok [2]bool
			var fds [2][]int
			start := make(chan struct{})
			for s := range 2 {
				wg.Go(func() {
					<-start
					p, err := mk(probe4, port)
					if err != nil {
						return
					}
					_ = unix.Close(p)
					h := -1
					if withHold {
						h, _ = mk(hold4, port)
					}
					var mine []int
					for range 4 {
						fd, err := mk(loop4, port)
						if err != nil {
							break
						}
						mine = append(mine, fd)
					}
					if h >= 0 {
						_ = unix.Close(h)
					}
					ok[s] = len(mine) == 4
					fds[s] = mine
				})
			}
			close(start)
			wg.Wait()
			if ok[0] && ok[1] {
				both++
			}
			for _, f := range fds {
				for _, fd := range f {
					_ = unix.Close(fd)
				}
			}
		}
		t.Logf("kernel %s: two raw servers released at once, start hold %t: both started in %d of %d", kernel(), withHold, both, trials)
	}
}
