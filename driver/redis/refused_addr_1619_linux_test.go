//go:build linux

package redis

import (
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// refusedAddr1619 returns an address on which every TCP dial is refused, for
// the tests that need a dial to fail before anything is sent. The port is held
// by a socket that is bound and never listens, until the test ends: Linux
// answers a SYN to it with a reset. A port that was listened on and closed
// instead can be taken by another test binary's server between the close and
// the dial (celeris#1658's shape), and the dial then succeeds. The socket does
// not set SO_REUSEADDR, so no other socket can bind the same address while it
// is held. (macOS drops the SYN instead of refusing it, so a dial there waits
// for its timeout; the other platforms keep the closed port.)
func refusedAddr1619(t *testing.T) string {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if err := unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	sa, err := unix.Getsockname(fd)
	if err != nil {
		t.Fatalf("getsockname: %v", err)
	}
	in4, ok := sa.(*unix.SockaddrInet4)
	if !ok || in4.Port == 0 {
		t.Fatalf("getsockname returned %#v, want a bound IPv4 port", sa)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(in4.Port))
	// The tests stand on the refusal: check it once.
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		_ = c.Close()
		t.Fatalf("a dial to the held port %s was accepted, want it refused", addr)
	}
	if !errors.Is(err, unix.ECONNREFUSED) {
		t.Fatalf("a dial to the held port %s: %v, want ECONNREFUSED", addr, err)
	}
	return addr
}
