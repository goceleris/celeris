//go:build linux

package portcheck

import (
	"context"
	"errors"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// StdListen is the std engine's listen (celeris#1589): net.Listen, with
// SO_REUSEPORT set on the socket when reusePort is, so that Config.ReusePort
// means on std what it means on the native engines (several servers or
// processes share the address, the kernel splitting new connections among
// them). An address another listener holds is refused as net.Listen refuses
// it, and the error is an *InUseError: it matches ErrAddrInUse as well as
// syscall.EADDRINUSE, and says whether ReusePort could help.
func StdListen(addr string, reusePort bool) (net.Listener, error) {
	lc := net.ListenConfig{}
	if reusePort {
		lc.Control = func(_, _ string, c syscall.RawConn) error {
			var serr error
			if err := c.Control(func(fd uintptr) {
				serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
			}); err != nil {
				return err
			}
			return serr
		}
	}
	ln, err := lc.Listen(context.Background(), "tcp", addr)
	if err != nil && errors.Is(err, syscall.EADDRINUSE) {
		share := ShareUnknown
		if sa := stdSockaddr(addr); sa != nil {
			share = ShareProbe(sa)
		}
		return nil, &InUseError{Addr: addr, Err: err, Share: share}
	}
	return ln, err
}

// stdSockaddr is addr as net.Listen binds it, for the error-path probe: a
// wildcard host is the dual-stack IPv6 wildcard (net.Listen's choice on a host
// with IPv6), a named address its own family. nil when addr does not resolve.
func stdSockaddr(addr string) unix.Sockaddr {
	ta, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil
	}
	if ip4 := ta.IP.To4(); ip4 != nil && !ta.IP.IsUnspecified() {
		sa := &unix.SockaddrInet4{Port: ta.Port}
		copy(sa.Addr[:], ip4)
		return sa
	}
	sa := &unix.SockaddrInet6{Port: ta.Port}
	if ta.IP != nil && !ta.IP.IsUnspecified() {
		copy(sa.Addr[:], ta.IP.To16())
	}
	return sa
}
