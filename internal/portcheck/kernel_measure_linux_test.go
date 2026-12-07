//go:build linux

package portcheck

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// sockOpts describes one socket of the measurement: its family, address,
// reuse options, IPV6_V6ONLY, and whether it listens.
type sockOpts struct {
	v6        bool
	ip        net.IP
	reuseAddr bool
	reusePort bool
	v6only    int // -1: leave the default
	listen    bool
}

func mk(t testing.TB, o sockOpts, port int) (int, error) {
	t.Helper()
	fam := unix.AF_INET
	if o.v6 {
		fam = unix.AF_INET6
	}
	fd, err := unix.Socket(fam, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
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
		if o.ip != nil {
			copy(s.Addr[:], o.ip.To16())
		}
		sa = s
	} else {
		s := &unix.SockaddrInet4{Port: port}
		if o.ip != nil {
			copy(s.Addr[:], o.ip.To4())
		}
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

var (
	probe4   = sockOpts{ip: net.IPv4zero, reuseAddr: true, v6only: -1}
	loop4    = sockOpts{ip: net.IPv4zero, reuseAddr: true, reusePort: true, v6only: -1, listen: true}
	loop4b   = sockOpts{ip: net.IPv4zero, reuseAddr: true, reusePort: true, v6only: -1}
	exclHold = sockOpts{ip: net.IPv6zero, v6: true, reusePort: true, v6only: 0}
	shrdHold = sockOpts{ip: net.IPv6zero, v6: true, reuseAddr: true, reusePort: true, v6only: 0}
)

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

func TestMeasureCase1(t *testing.T) {
	t.Logf("kernel %s", kernel())
	port := freePort(t)

	// 1a: probe bound, four loops bind and listen beside it, a dial is served.
	p, err := mk(t, probe4, port)
	if err != nil {
		t.Fatalf("1a probe: %v", err)
	}
	var loops []int
	for i := range 4 {
		fd, err := mk(t, loop4, port)
		t.Logf("1a loop %d beside the bound probe: %s", i, res(err))
		if err != nil {
			t.FailNow()
		}
		loops = append(loops, fd)
	}
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	t.Logf("1a dial while probe bound and loops listen: %s", res(err))
	if c != nil {
		_ = c.Close()
	}
	// 1b: a second server's probe while the loops listen.
	p2, err := mk(t, probe4, port)
	t.Logf("1b second probe while loops listen: %s", res(err))
	if err == nil {
		_ = unix.Close(p2)
	}
	// 1b': a second probe on 127.0.0.1 (specific) against 0.0.0.0 loops.
	p3, err := mk(t, sockOpts{ip: net.IPv4(127, 0, 0, 1), reuseAddr: true, v6only: -1}, port)
	t.Logf("1b' specific-address probe while wildcard loops listen: %s", res(err))
	if err == nil {
		_ = unix.Close(p3)
	}
	_ = unix.Close(p)
	for _, fd := range loops {
		_ = unix.Close(fd)
	}

	// 1c: probe against a std net.Listen listener.
	port = freePort(t)
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatal(err)
	}
	p, err = mk(t, probe4, port)
	t.Logf("1c probe vs net.Listen(\":p\") listener: %s", res(err))
	if err == nil {
		_ = unix.Close(p)
	}
	_ = ln.Close()

	// 1d: probe against adaptive's holds (bound, never listening).
	for _, h := range []struct {
		name string
		o    sockOpts
	}{{"exclusive hold (REUSEPORT only)", exclHold}, {"shared hold (REUSEADDR+REUSEPORT)", shrdHold}} {
		port = freePort(t)
		hfd, err := mk(t, h.o, port)
		if err != nil {
			t.Fatalf("hold: %v", err)
		}
		p, err = mk(t, probe4, port)
		t.Logf("1d probe vs %s: %s", h.name, res(err))
		if err == nil {
			// and the exclusive hold taken after a probe
			_ = unix.Close(p)
		}
		_ = unix.Close(hfd)
	}
	port = freePort(t)
	p, _ = mk(t, probe4, port)
	h, err := mk(t, exclHold, port)
	t.Logf("1d' exclusive hold taken while a probe is bound: %s", res(err))
	if err == nil {
		_ = unix.Close(h)
	}
	_ = unix.Close(p)

	// 1e: probe against a bound, not yet listening loop socket (a second
	// server mid-start): the window.
	port = freePort(t)
	lb, _ := mk(t, loop4b, port)
	p, err = mk(t, probe4, port)
	t.Logf("1e probe vs bound-not-listening loop socket: %s", res(err))
	if err == nil {
		_ = unix.Close(p)
	}
	_ = unix.Close(lb)

	// 1g: probe against another server's bound probe: does keeping a probe
	// bound narrow anything?
	port = freePort(t)
	pa, _ := mk(t, probe4, port)
	pb, err := mk(t, probe4, port)
	t.Logf("1g probe vs another bound probe: %s", res(err))
	if err == nil {
		_ = unix.Close(pb)
	}
	_ = unix.Close(pa)

	// 1h: after its probe, server A swaps to an exclusive hold
	// (REUSEPORT only, IPv4 0.0.0.0): B's probe, B's loops, A's loops.
	port = freePort(t)
	pa, _ = mk(t, probe4, port)
	_ = unix.Close(pa)
	ha, err := mk(t, sockOpts{ip: net.IPv4zero, reusePort: true, v6only: -1}, port)
	t.Logf("1h exclusive v4 hold after the probe: %s", res(err))
	pb, err = mk(t, probe4, port)
	t.Logf("1h B's probe vs A's exclusive hold: %s", res(err))
	if err == nil {
		_ = unix.Close(pb)
	}
	var al []int
	for range 4 {
		fd, err := mk(t, loop4, port)
		t.Logf("1h A's loop bind+listen beside its exclusive hold: %s", res(err))
		if err == nil {
			al = append(al, fd)
		}
	}
	pb, err = mk(t, probe4, port)
	t.Logf("1h B's probe vs A's hold and listening loops: %s", res(err))
	if err == nil {
		_ = unix.Close(pb)
	}
	_ = unix.Close(ha)
	for _, fd := range al {
		_ = unix.Close(fd)
	}

	// 1f: TIME_WAIT and FIN_WAIT leftovers of a stopped listener: restart.
	for _, prev := range []struct {
		name string
		o    sockOpts
	}{{"celeris-like loop (REUSEADDR+REUSEPORT)", loop4}, {"net.Listen-like (REUSEADDR)", sockOpts{ip: net.IPv4zero, reuseAddr: true, v6only: -1, listen: true}}} {
		port = freePort(t)
		lfd, err := mk(t, prev.o, port)
		if err != nil {
			t.Fatal(err)
		}
		// Ten connections; the server closes first so its ends go to TIME_WAIT,
		// and ten more it keeps open (ESTABLISHED children), then the listener goes.
		var kept []int
		var clients []net.Conn
		for i := range 20 {
			c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				t.Fatal(err)
			}
			clients = append(clients, c)
			nfd, _, err := unix.Accept(lfd)
			if err != nil {
				t.Fatal(err)
			}
			if i < 10 {
				_ = unix.Close(nfd)
			} else {
				kept = append(kept, nfd)
			}
		}
		_ = unix.Close(lfd)
		time.Sleep(50 * time.Millisecond)
		p, err = mk(t, probe4, port)
		t.Logf("1f probe after a %s stopped (10 TIME_WAIT, 10 ESTABLISHED children): %s", prev.name, res(err))
		if p >= 0 {
			_ = unix.Close(p)
			p = -1
		}
		h, herr := mk(t, sockOpts{ip: net.IPv4zero, reusePort: true, v6only: -1}, port)
		t.Logf("1f   exclusive v4 hold after it: %s", res(herr))
		if herr == nil {
			defer unix.Close(h)
		}
		var nl []int
		for range 4 {
			fd, err := mk(t, loop4, port)
			t.Logf("1f   loop bind+listen after it: %s", res(err))
			if err == nil {
				nl = append(nl, fd)
			}
		}
		if p >= 0 {
			_ = unix.Close(p)
		}
		for _, fd := range append(kept, nl...) {
			_ = unix.Close(fd)
		}
		for _, c := range clients {
			_ = c.Close()
		}
	}
}

func TestMeasureCase2(t *testing.T) {
	t.Logf("kernel %s", kernel())
	addrs := []struct {
		name string
		o    sockOpts
	}{
		{"0.0.0.0", sockOpts{ip: net.IPv4zero}},
		{"127.0.0.1", sockOpts{ip: net.IPv4(127, 0, 0, 1)}},
		{"[::] V6ONLY=0", sockOpts{v6: true, ip: net.IPv6zero, v6only: 0}},
		{"[::] V6ONLY=1", sockOpts{v6: true, ip: net.IPv6zero, v6only: 1}},
		{"[::1]", sockOpts{v6: true, ip: net.IPv6loopback, v6only: 0}},
		{"[::ffff:127.0.0.1]", sockOpts{v6: true, ip: net.IPv4(127, 0, 0, 1), v6only: 0}},
	}
	t.Logf("rows: a listener (REUSEADDR+REUSEPORT) on X; cols: a probe (REUSEADDR only) on Y; then a loop socket (REUSEADDR+REUSEPORT, listen) on Y")
	for _, x := range addrs {
		for _, y := range addrs {
			port := freePort(t)
			lo := x.o
			lo.reuseAddr, lo.reusePort, lo.listen = true, true, true
			if !lo.v6 {
				lo.v6only = -1
			}
			lfd, err := mk(t, lo, port)
			if err != nil {
				t.Logf("listener %s: %v", x.name, err)
				continue
			}
			po := y.o
			po.reuseAddr = true
			if !po.v6 {
				po.v6only = -1
			}
			pfd, perr := mk(t, po, port)
			if perr == nil {
				_ = unix.Close(pfd)
			}
			yo := y.o
			yo.reuseAddr, yo.reusePort, yo.listen = true, true, true
			if !yo.v6 {
				yo.v6only = -1
			}
			yfd, yerr := mk(t, yo, port)
			if yerr == nil {
				_ = unix.Close(yfd)
			}
			// and a std-like listener (REUSEADDR only) on X against a probe on Y
			so := x.o
			so.reuseAddr, so.listen = true, true
			if !so.v6 {
				so.v6only = -1
			}
			_ = unix.Close(lfd)
			port2 := freePort(t)
			sfd, serr := mk(t, so, port2)
			var p2err error = errors.New("n/a")
			if serr == nil {
				var p2 int
				p2, p2err = mk(t, po, port2)
				if p2err == nil {
					_ = unix.Close(p2)
				}
				_ = unix.Close(sfd)
			}
			t.Logf("2 listener %-20s probe %-20s -> %-10s | celeris loop -> %-10s | probe vs std-like listener -> %s",
				x.name, y.name, res(perr), res(yerr), res(p2err))
		}
	}
}

func TestMeasureCase3and5(t *testing.T) {
	t.Logf("kernel %s", kernel())
	// 5: the cost of one probe: socket, setsockopt, bind, close.
	port := freePort(t)
	const n = 2000
	var ds []time.Duration
	for range n {
		t0 := time.Now()
		fd, err := mk(t, probe4, port)
		if err != nil {
			t.Fatal(err)
		}
		_ = unix.Close(fd)
		ds = append(ds, time.Since(t0))
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	t.Logf("5 probe socket+setsockopt+bind+close: median %v p99 %v max %v (n=%d)", ds[n/2], ds[n*99/100], ds[n-1], n)

	// 3: two "servers" start at the same instant; each probes, then binds
	// and listens four loop sockets, then closes its probe. Count the
	// trials where both start.
	const trials = 500
	both, one, none := 0, 0, 0
	var win []time.Duration
	for range trials {
		port := freePort(t)
		var wg sync.WaitGroup
		var ok [2]bool
		var fds [2][]int
		var mu sync.Mutex
		start := make(chan struct{})
		for s := range 2 {
			wg.Go(func() {
				<-start
				t0 := time.Now()
				p, err := mk(t, probe4, port)
				if err != nil {
					return
				}
				var mine []int
				for range 4 {
					fd, err := mk(t, loop4, port)
					if err != nil {
						break
					}
					mine = append(mine, fd)
					if len(mine) == 1 {
						mu.Lock()
						win = append(win, time.Since(t0))
						mu.Unlock()
					}
				}
				_ = unix.Close(p)
				ok[s] = len(mine) == 4
				fds[s] = mine
			})
		}
		close(start)
		wg.Wait()
		switch {
		case ok[0] && ok[1]:
			both++
		case ok[0] || ok[1]:
			one++
		default:
			none++
		}
		for _, f := range fds {
			for _, fd := range f {
				_ = unix.Close(fd)
			}
		}
	}
	sort.Slice(win, func(i, j int) bool { return win[i] < win[j] })
	t.Logf("3 raw window probe-bind -> first loop listening: median %v p99 %v max %v", win[len(win)/2], win[len(win)*99/100], win[len(win)-1])
	t.Logf("3 simultaneous start, no lock: both started %d, one %d, none %d of %d", both, one, none, trials)
}
