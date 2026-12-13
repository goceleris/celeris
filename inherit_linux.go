//go:build linux

package celeris

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// inheritedListening reports whether ln's descriptor is a listening TCP
// socket (SO_ACCEPTCONN = 1) whose local address is exactly ln.Addr(), the
// address the native engines rebind after they close ln.
func inheritedListening(ln net.Listener) bool {
	want, ok := ln.Addr().(*net.TCPAddr)
	if !ok || want == nil {
		return false
	}
	sc, ok := ln.(syscall.Conn)
	if !ok {
		return false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return false
	}
	var listening bool
	var bound unix.Sockaddr
	if err := rc.Control(func(fd uintptr) {
		v, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
		listening = err == nil && v == 1
		bound, _ = unix.Getsockname(int(fd))
	}); err != nil || !listening {
		return false
	}
	switch b := bound.(type) {
	case *unix.SockaddrInet4:
		return b.Port == want.Port && net.IP(b.Addr[:]).Equal(want.IP)
	case *unix.SockaddrInet6:
		return b.Port == want.Port && net.IP(b.Addr[:]).Equal(want.IP)
	}
	return false
}
