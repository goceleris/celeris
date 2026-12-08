//go:build linux

package portcheck

import (
	"errors"
	"net"
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func parseTakeOver(addr string) (unix.Sockaddr, error) {
	ta, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, err
	}
	if ip4 := ta.IP.To4(); ip4 != nil {
		sa := &unix.SockaddrInet4{Port: ta.Port}
		copy(sa.Addr[:], ip4)
		return sa, nil
	}
	sa := &unix.SockaddrInet6{Port: ta.Port}
	copy(sa.Addr[:], ta.IP.To16())
	return sa, nil
}

func reusePortOf(t *testing.T, fd int) int {
	t.Helper()
	v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT)
	if err != nil {
		t.Fatalf("getsockopt SO_REUSEPORT: %v", err)
	}
	return v
}

func lnFD(t *testing.T, ln net.Listener) (fd int) {
	t.Helper()
	rc, err := ln.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Control(func(f uintptr) { fd = int(f) })
	return fd
}

// TestTakeOverHoldsThePort1654: TakeOver returns a listening socket of the
// engine on the address (SO_REUSEPORT, non-blocking, close-on-exec), the
// connection queued on the handed listener before it, and closes the handed
// listener; a socket without SO_REUSEPORT cannot bind the address after it.
func TestTakeOverHoldsThePort1654(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	queued, err := net.Dial("tcp4", addr) // queued on ln before the hand-over
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = queued.Close() }()

	h, err := TakeOver(ln, addr, parseTakeOver, ListenerInode(ln))
	if err != nil {
		t.Fatalf("TakeOver: %v", err)
	}
	defer h.Close()
	if _, err := ln.Accept(); err == nil {
		t.Error("the handed listener still accepts after TakeOver; want it closed")
	}
	if v, err := unix.GetsockoptInt(h.Listener, unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err != nil || v != 1 {
		t.Errorf("the engine's socket: SO_ACCEPTCONN %d, %v; want a listening socket", v, err)
	}
	if v := reusePortOf(t, h.Listener); v != 1 {
		t.Errorf("the engine's socket: SO_REUSEPORT %d; want 1", v)
	}
	if fl, err := unix.FcntlInt(uintptr(h.Listener), unix.F_GETFL, 0); err != nil || fl&unix.O_NONBLOCK == 0 {
		t.Errorf("the engine's socket: flags %#x, %v; want O_NONBLOCK", fl, err)
	}
	if fl, err := unix.FcntlInt(uintptr(h.Listener), unix.F_GETFD, 0); err != nil || fl&unix.FD_CLOEXEC == 0 {
		t.Errorf("the engine's socket: fd flags %#x, %v; want FD_CLOEXEC", fl, err)
	}
	if len(h.Conns) != 1 {
		t.Fatalf("drained %d connections; want the 1 queued before the hand-over", len(h.Conns))
	}
	if _, err := unix.Write(h.Conns[0].FD, []byte("x")); err != nil {
		t.Errorf("write on the drained connection: %v", err)
	}
	b := make([]byte, 1)
	if n, err := queued.Read(b); err != nil || n != 1 || b[0] != 'x' {
		t.Errorf("the queued client read %q, %v; want the byte written on the drained connection", b[:n], err)
	}
	sa, _ := parseTakeOver(addr)
	if err := Probe(addr, sa); !errors.Is(err, ErrAddrInUse) {
		t.Errorf("a socket without SO_REUSEPORT on the address after TakeOver: %v; want ErrAddrInUse", err)
	}
}

// TestTakeOverRefusedLeavesTheListener1654: when the engine's socket cannot
// bind beside the handed one (a kernel this was not run on), TakeOver leaves
// the listener open and without SO_REUSEPORT, for the engine's close-then-bind
// path.
func TestTakeOverRefusedLeavesTheListener1654(t *testing.T) {
	restore := SetTakeOverRefusedForTest(unix.EADDRINUSE)
	defer restore()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	h, err := TakeOver(ln, ln.Addr().String(), parseTakeOver, ListenerInode(ln))
	if err == nil {
		h.Close()
		t.Fatal("TakeOver succeeded although the engine's socket was refused")
	}
	if !errors.Is(err, ErrNotTakenOver) {
		t.Errorf("error %v; want ErrNotTakenOver", err)
	}
	if v := reusePortOf(t, lnFD(t, ln)); v != 0 {
		t.Errorf("SO_REUSEPORT %d on the listener TakeOver gave back; want 0, as it was", v)
	}
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatalf("the listener TakeOver gave back no longer listens: %v", err)
	}
	_ = c.Close()
}

// TestTakeOverRefusesACopy1654: a handed listener whose socket is also open
// elsewhere (here a copy File made) is refused after the close with the
// error of celeris#1589, and the copy is left without SO_REUSEPORT.
func TestTakeOverRefusesACopy1654(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	addr := ln.Addr().String()
	h, err := TakeOver(ln, addr, parseTakeOver, ListenerInode(ln))
	if err == nil {
		h.Close()
		t.Fatal("TakeOver took over a listener whose socket is open elsewhere")
	}
	var inUse *InUseError
	if !errors.As(err, &inUse) || inUse.Share != ShareHandedOver {
		t.Errorf("error %v; want the *InUseError of a copy open elsewhere", err)
	}
	if v := reusePortOf(t, int(f.Fd())); v != 0 {
		t.Errorf("SO_REUSEPORT %d on the copy; want 0, as it was handed", v)
	}
}

// TestTakeOverLeavesWhatItCannot1654: a listener that already has
// SO_REUSEPORT, one bound elsewhere than the address it is taken over for,
// and an IPv6 one whose IPV6_V6ONLY differs from the host default are left
// as they are, for the close path.
func TestTakeOverLeavesWhatItCannot1654(t *testing.T) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) { _ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1) })
	}}
	shared, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shared.Close() }()
	if h, err := TakeOver(shared, shared.Addr().String(), parseTakeOver, ListenerInode(shared)); !errors.Is(err, ErrNotTakenOver) {
		h.Close()
		t.Errorf("a listener that already had SO_REUSEPORT: %v; want ErrNotTakenOver", err)
	}
	if v := reusePortOf(t, lnFD(t, shared)); v != 1 {
		t.Errorf("SO_REUSEPORT %d; want 1, as it was", v)
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if h, err := TakeOver(ln, other.Addr().String(), parseTakeOver, ListenerInode(ln)); !errors.Is(err, ErrNotTakenOver) {
		h.Close()
		t.Errorf("a listener for an address it is not bound to: %v; want ErrNotTakenOver", err)
	}
	if v := reusePortOf(t, lnFD(t, ln)); v != 0 {
		t.Errorf("SO_REUSEPORT %d on a listener TakeOver left; want 0", v)
	}

	// IPv6-only ("tcp6" sets IPV6_V6ONLY): taken over only where that is the
	// host's default.
	v6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		if os.Getenv("CELERIS_REQUIRE_DUALSTACK") == "1" {
			t.Fatalf("no IPv6 loopback here: %v", err)
		}
		t.Logf("no IPv6 loopback here: %v; the IPV6_V6ONLY case is not run", err)
		return
	}
	defer func() { _ = v6.Close() }()
	h, err := TakeOver(v6, v6.Addr().String(), parseTakeOver, ListenerInode(v6))
	if defaultV6Only() == 0 {
		if !errors.Is(err, ErrNotTakenOver) {
			h.Close()
			t.Errorf("an IPV6_V6ONLY listener on a host whose default is off: %v; want ErrNotTakenOver", err)
		}
	} else {
		t.Logf("host default IPV6_V6ONLY is on: the tcp6 listener is the engine's kind (%v)", err)
		h.Close()
	}
}
