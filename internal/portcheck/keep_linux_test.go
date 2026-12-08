//go:build linux

package portcheck

import (
	"errors"
	"net"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func parse4Keep(addr string) (unix.Sockaddr, error) {
	ta, err := net.ResolveTCPAddr("tcp4", addr)
	if err != nil {
		return nil, err
	}
	sa := &unix.SockaddrInet4{Port: ta.Port}
	copy(sa.Addr[:], ta.IP.To4())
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

// TestKeepTakesTheSocket1654: Keep returns a listening descriptor of the
// handed socket with SO_REUSEPORT set, closes the listener it was given, and
// a connection queued on the listener before Keep is accepted from the kept
// descriptor; a socket with the engines' options binds beside it, and one
// without SO_REUSEPORT does not.
func TestKeepTakesTheSocket1654(t *testing.T) {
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

	fd, err := Keep(ln, addr, parse4Keep)
	if err != nil {
		t.Fatalf("Keep: %v", err)
	}
	defer func() { _ = unix.Close(fd) }()
	if _, err := ln.Accept(); err == nil {
		t.Error("the handed listener still accepts after Keep; want it closed")
	}
	if v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err != nil || v != 1 {
		t.Errorf("kept descriptor: SO_ACCEPTCONN %d, %v; want a listening socket", v, err)
	}
	if v := reusePortOf(t, fd); v != 1 {
		t.Errorf("kept descriptor: SO_REUSEPORT %d; want 1", v)
	}
	if fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); err != nil || fl&unix.O_NONBLOCK == 0 {
		t.Errorf("kept descriptor: flags %#x, %v; want O_NONBLOCK", fl, err)
	}
	if fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || fl&unix.FD_CLOEXEC == 0 {
		t.Errorf("kept descriptor: fd flags %#x, %v; want FD_CLOEXEC", fl, err)
	}
	sa, _ := parse4Keep(addr)
	if err := trialBind(sa); err != nil {
		t.Errorf("a socket with SO_REUSEADDR and SO_REUSEPORT beside the kept one: %v; want it to bind", err)
	}
	if err := Probe(addr, sa); !errors.Is(err, ErrAddrInUse) {
		t.Errorf("a socket without SO_REUSEPORT beside the kept one: %v; want ErrAddrInUse", err)
	}
	// The connection queued before the hand-over is there to accept.
	for range 200 {
		nfd, _, err := unix.Accept4(fd, unix.SOCK_CLOEXEC)
		if err == nil {
			_ = unix.Close(nfd)
			return
		}
		if !errors.Is(err, unix.EAGAIN) {
			t.Fatalf("accept on the kept descriptor: %v", err)
		}
		_, _ = unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 10)
	}
	t.Error("the connection queued on the handed listener was not accepted from the kept descriptor")
}

// TestKeepRefusedLeavesTheListener1654: when the trial bind is refused (the
// kernel this was not run on), Keep leaves the listener open and without
// SO_REUSEPORT, for the engine's close-then-bind path.
func TestKeepRefusedLeavesTheListener1654(t *testing.T) {
	restore := SetKeepTrialHookForTest(func() error { return unix.EADDRINUSE })
	defer restore()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	if fd, err := Keep(ln, ln.Addr().String(), parse4Keep); err == nil {
		_ = unix.Close(fd)
		t.Fatal("Keep succeeded although its trial bind was refused")
	}
	if v := reusePortOf(t, lnFD(t, ln)); v != 0 {
		t.Errorf("SO_REUSEPORT %d on the listener Keep gave back; want 0, as it was", v)
	}
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatalf("the listener Keep gave back no longer listens: %v", err)
	}
	_ = c.Close()
}

// TestKeepRefusesWhatItCannotKeep1654: a listener that already has
// SO_REUSEPORT, and one bound elsewhere than the address it is kept for, are
// left as they are.
func TestKeepRefusesWhatItCannotKeep1654(t *testing.T) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) { _ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1) })
	}}
	shared, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shared.Close() }()
	if fd, err := Keep(shared, shared.Addr().String(), parse4Keep); err == nil {
		_ = unix.Close(fd)
		t.Error("Keep took a listener that already had SO_REUSEPORT")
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
	if fd, err := Keep(ln, other.Addr().String(), parse4Keep); err == nil {
		_ = unix.Close(fd)
		t.Error("Keep took a listener for an address it is not bound to")
	}
	if v := reusePortOf(t, lnFD(t, ln)); v != 0 {
		t.Errorf("SO_REUSEPORT %d on a listener Keep refused; want 0", v)
	}
}
