//go:build linux

package portcheck

import (
	"net"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// TestHandedAlone1654: a listener's own bind proves the address had no other
// listener only when it has no SO_REUSEPORT, no device, and, for IPv6, the
// host's IPV6_V6ONLY.
func TestHandedAlone1654(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	if !HandedAlone(ln) {
		t.Error("a net.Listen listener on 127.0.0.1: HandedAlone false; want true")
	}

	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) { _ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1) })
	}}
	shared, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shared.Close() }()
	if HandedAlone(shared) {
		t.Error("a listener with SO_REUSEPORT: HandedAlone true; want false")
	}

	// A wrapper whose Addr names another address proves nothing about it.
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if HandedAlone(&addrLie1654{TCPListener: ln.(*net.TCPListener), addr: other.Addr().(*net.TCPAddr)}) {
		t.Error("a listener reporting an address it is not bound to: HandedAlone true; want false")
	}

	if hostV6Only() != 0 {
		t.Logf("host IPV6_V6ONLY default %d: the IPv6 cases are not run", hostV6Only())
		return
	}
	if dual, err := net.Listen("tcp", ":0"); err == nil {
		if !HandedAlone(dual) {
			t.Errorf("the dual-stack wildcard %v: HandedAlone false; want true", dual.Addr())
		}
		_ = dual.Close()
	}
	if v6, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		if HandedAlone(v6) {
			t.Error("an IPV6_V6ONLY listener on a host whose default is off: HandedAlone true; want false")
		}
		_ = v6.Close()
	}
}

type addrLie1654 struct {
	*net.TCPListener
	addr *net.TCPAddr
}

func (l *addrLie1654) Addr() net.Addr { return l.addr }
