//go:build linux

package portcheck

import (
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// Accepted is a connection taken from a handed listener's accept queue
// (TakeOver): its descriptor (non-blocking, close-on-exec) and its peer.
type Accepted struct {
	FD   int
	Peer unix.Sockaddr
}

// Handed is what TakeOver leaves the engine: Listener, a listening socket of
// the engine's own on the address (SO_REUSEADDR and SO_REUSEPORT, as the
// loops make theirs), for its first loop to take as its listen socket; and
// Conns, the connections that were queued on the handed listener, for the
// engine to serve as if its loops had accepted them.
type Handed struct {
	Listener int
	Conns    []Accepted
}

// Close closes everything h holds: the refusal path, and a start that fails
// before its loops took the listener.
func (h *Handed) Close() {
	if h == nil {
		return
	}
	if h.Listener >= 0 {
		_ = unix.Close(h.Listener)
		h.Listener = -1
	}
	for _, c := range h.Conns {
		_ = unix.Close(c.FD)
	}
	h.Conns = nil
}

// ErrNotTakenOver wraps why TakeOver left a listener as it was; the engine then
// takes its close-then-bind path with the address check (celeris#1589).
var ErrNotTakenOver = errors.New("the listener is closed and its address checked after the close")

// TakeOver hands a listener given to StartWithListener over to the engine so
// that its port has a listener at every moment (celeris#1654), in this order:
//
//  1. SO_REUSEPORT is set on ln's socket, so that a socket of the engine can
//     bind beside it.
//  2. A listening socket of the engine (SO_REUSEADDR and SO_REUSEPORT) binds
//     and listens on the address: from here the port has a listener that is
//     the engine's own.
//  3. SO_REUSEPORT is cleared on ln's socket again. The kernel keeps routing
//     new connections to it all the same (it stays in the port's
//     SO_REUSEPORT group: the celeris#1654 probe, Linux 7.0); the clear leaves
//     the socket with the option it came with, for a process that may still
//     hold a copy of it.
//  4. Every connection queued on ln is accepted (Conns), to be served.
//  5. ln is closed. A connection the kernel queued on it between the last
//     accept and the close is reset; it is the one connection the hand-over
//     can lose.
//  6. The copy check of celeris#1589: when ln's socket still listens after
//     the close, its descriptor is open in another process (or a copy in this
//     one), and the start is refused with the *InUseError that says so, after
//     the engine's socket and the drained connections are closed.
//
// A socket that is not ln, and that does not set SO_REUSEPORT, cannot bind the
// address at any step: ln listens until the engine's socket does.
//
// TakeOver returns an error wrapping ErrNotTakenOver, and leaves ln as it found
// it, open and with SO_REUSEPORT as it was, when it cannot take ln over; the
// engine then closes ln and checks the address after the close, as before:
//
//   - ln is not a listening socket bound to exactly addr, or not a socket;
//   - ln already has SO_REUSEPORT: other sockets may share it, which only the
//     address check after the close can see;
//   - ln is an IPv6 socket whose IPV6_V6ONLY is not what the engine's sockets
//     get, or one bound to a device: the engine's sockets would not cover the
//     address ln covers, and a listener of the other family could be beside
//     them without the check (read of #1656, (i));
//   - the kernel refuses SO_REUSEPORT on it, or the engine's socket beside it
//     (a kernel this was not run on: the hand-over was run on Linux 7.0).
//
// inode is ln's socket inode (ListenerInode), read by the caller.
func TakeOver(ln net.Listener, addr string, parse func(string) (unix.Sockaddr, error), inode uint64) (*Handed, error) {
	sc, ok := ln.(syscall.Conn)
	if !ok {
		return nil, fmt.Errorf("%w: not a socket listener", ErrNotTakenOver)
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotTakenOver, err)
	}
	sa, err := parse(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotTakenOver, err)
	}
	var h *Handed
	var terr error
	if err := rc.Control(func(fd uintptr) { h, terr = takeOverFD(int(fd), sa) }); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotTakenOver, err)
	}
	if terr != nil {
		return nil, terr
	}
	_ = ln.Close()
	if err := HandedOver(addr, parse, inode); err != nil {
		h.Close()
		return nil, err
	}
	return h, nil
}

func takeOverFD(fd int, sa unix.Sockaddr) (*Handed, error) {
	notTaken := func(why string) (*Handed, error) {
		return nil, fmt.Errorf("%w: %s", ErrNotTakenOver, why)
	}
	if v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err != nil || v != 1 {
		return notTaken("not a listening socket")
	}
	bound, err := unix.Getsockname(fd)
	if err != nil || !sameSockaddr(bound, sa) {
		return notTaken("not bound to the address it reports")
	}
	if v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT); err != nil || v != 0 {
		return notTaken("it already has SO_REUSEPORT, so other sockets may share it")
	}
	if dev, err := unix.GetsockoptString(fd, unix.SOL_SOCKET, unix.SO_BINDTODEVICE); err == nil && dev != "" {
		return notTaken("it is bound to a device")
	}
	if _, ok := sa.(*unix.SockaddrInet6); ok {
		v, err := unix.GetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY)
		if err != nil || v != defaultV6Only() {
			return notTaken("its IPV6_V6ONLY is not the one the engine's sockets get")
		}
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
		return notTaken("SO_REUSEPORT: " + err.Error())
	}
	unset := func() { _ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 0) }
	listen := listenBeside
	if hp := takeOverHook.Load(); hp != nil {
		listen = *hp
	}
	own, err := listen(sa)
	if err != nil {
		unset()
		return notTaken("the engine's socket cannot listen beside it: " + err.Error())
	}
	unset()
	h := &Handed{Listener: own}
	for {
		nfd, peer, err := unix.Accept4(fd, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
		if err == nil {
			h.Conns = append(h.Conns, Accepted{FD: nfd, Peer: peer})
			continue
		}
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) {
			continue
		}
		// EAGAIN: the queue is empty. Any other error ends the drain
		// with what it has; the close below resets what is left.
		break
	}
	return h, nil
}

// listenBeside makes the engine's listening socket on sa: SO_REUSEADDR and
// SO_REUSEPORT, non-blocking and close-on-exec, bound and listening, with the
// listen options the engines' own sockets set before their listen
// (TCP_NODELAY, which a connection the kernel creates on it inherits, and
// TCP_FASTOPEN), so that a connection queued on it before the first loop takes
// it is set up as on any engine socket. TCP_DEFER_ACCEPT, which
// Config.DisableDeferAccept turns off, is the loop's to set (it holds back
// only connections that sent nothing, which the loop then accepts).
func listenBeside(sa unix.Sockaddr) (int, error) {
	fd, err := unix.Socket(family(sa), unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
	_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_FASTOPEN, 256)
	if err := unix.Bind(fd, sa); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if err := unix.Listen(fd, 4096); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// defaultV6Only is the IPV6_V6ONLY a new IPv6 socket gets on this host
// (net.ipv6.bindv6only), which the engines' sockets keep.
func defaultV6Only() int {
	fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1
	}
	defer func() { _ = unix.Close(fd) }()
	v, err := unix.GetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY)
	if err != nil {
		return -1
	}
	return v
}

func sameSockaddr(a, b unix.Sockaddr) bool {
	switch x := a.(type) {
	case *unix.SockaddrInet4:
		y, ok := b.(*unix.SockaddrInet4)
		return ok && x.Port == y.Port && x.Addr == y.Addr
	case *unix.SockaddrInet6:
		y, ok := b.(*unix.SockaddrInet6)
		return ok && x.Port == y.Port && x.Addr == y.Addr
	}
	return false
}

// takeOverHook replaces listenBeside when a test sets it
// (SetTakeOverRefusedForTest). Atomic: a test sets it while an engine of an
// earlier test may still start.
var takeOverHook atomic.Pointer[func(unix.Sockaddr) (int, error)]

// SetTakeOverRefusedForTest makes the engine's socket beside the handed one
// fail with err, as on a kernel that refuses it: a test forces the
// close-then-bind path (celeris#1654 (iv)). It returns the func that puts the
// real one back. Not for use outside tests.
func SetTakeOverRefusedForTest(err error) (restore func()) {
	hook := func(unix.Sockaddr) (int, error) { return -1, err }
	prev := takeOverHook.Swap(&hook)
	return func() { takeOverHook.Store(prev) }
}
