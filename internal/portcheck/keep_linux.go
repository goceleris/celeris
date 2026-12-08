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

// Keep makes a listener handed to StartWithListener one of the engine's own
// listen sockets, so that its port has a listener at every moment of the
// hand-over (celeris#1654). It sets SO_REUSEPORT on ln's socket, which is
// what lets the engine's other sockets bind beside it, checks with a trial
// bind that the kernel lets a socket with the engines' options (SO_REUSEADDR
// and SO_REUSEPORT) bind beside it, duplicates its descriptor (close-on-exec,
// non-blocking) and closes ln. The socket itself is never closed: the
// returned descriptor keeps it listening, and the caller hands it to a loop or
// worker as that loop's listen socket. A connection the kernel queued on ln
// before the hand-over is accepted from it like any other.
//
// A socket that is not ln, and that does not set SO_REUSEPORT, is refused on
// the address at every moment: ln's own bind proved nothing else listened
// there, nothing could bind beside ln while it had no SO_REUSEPORT, and from
// the setsockopt on every listener of the port has the option, which a socket
// without it cannot share. Another process that holds a copy of ln's
// descriptor (a socket-activation manager, the process that passed it) holds
// the same socket, not another listener; this engine accepts from it all the
// same.
//
// Keep returns an error, and leaves ln as it found it (open, and without
// SO_REUSEPORT if it had none), when ln cannot be kept; the engine then takes
// its close-then-bind path with the address check (celeris#1589):
//
//   - ln is not a listening socket bound to exactly addr;
//   - ln already has SO_REUSEPORT: other sockets may have joined it, which
//     the address check must see, after ln is closed, as before;
//   - the kernel refuses SO_REUSEPORT on it, or a socket beside it (a kernel
//     this was not run on: the hand-over was run on Linux 7.0);
//   - the descriptor cannot be duplicated.
func Keep(ln net.Listener, addr string, parse func(string) (unix.Sockaddr, error)) (int, error) {
	sc, ok := ln.(syscall.Conn)
	if !ok {
		return -1, errors.New("not a socket listener")
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return -1, err
	}
	sa, err := parse(addr)
	if err != nil {
		return -1, err
	}
	kept := -1
	var kerr error
	if err := rc.Control(func(fd uintptr) { kept, kerr = keepFD(int(fd), sa) }); err != nil {
		return -1, err
	}
	if kerr != nil {
		return -1, kerr
	}
	// The original descriptor goes; the socket stays, held by kept.
	_ = ln.Close()
	return kept, nil
}

func keepFD(fd int, sa unix.Sockaddr) (int, error) {
	if v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err != nil || v != 1 {
		return -1, errors.New("not a listening socket")
	}
	bound, err := unix.Getsockname(fd)
	if err != nil || !sameSockaddr(bound, sa) {
		return -1, errors.New("not bound to the address it reports")
	}
	if v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT); err != nil || v != 0 {
		return -1, errors.New("it already has SO_REUSEPORT, so other sockets may share it")
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
		return -1, fmt.Errorf("SO_REUSEPORT: %w", err)
	}
	undo := func(err error) (int, error) {
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 0)
		return -1, err
	}
	trial := trialBind
	if h := keepTrialHook.Load(); h != nil {
		trial = *h
	}
	if err := trial(sa); err != nil {
		return undo(fmt.Errorf("a socket cannot bind beside it: %w", err))
	}
	kept, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return undo(fmt.Errorf("dup: %w", err))
	}
	if err := unix.SetNonblock(kept, true); err != nil {
		_ = unix.Close(kept)
		return undo(fmt.Errorf("O_NONBLOCK: %w", err))
	}
	return kept, nil
}

// trialBind binds, and closes at once, a socket with the options the engines'
// listen sockets set (SO_REUSEADDR and SO_REUSEPORT), never listening: what
// the first loop's bind beside the kept socket will meet.
func trialBind(sa unix.Sockaddr) error {
	fd, err := unix.Socket(family(sa), unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		return err
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
		return err
	}
	return unix.Bind(fd, sa)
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

// keepTrialHook replaces trialBind when a test sets it (SetKeepTrialHookForTest).
// Atomic: a test sets it while an engine of an earlier test may still start.
var keepTrialHook atomic.Pointer[func(unix.Sockaddr) error]

// SetKeepTrialHookForTest makes Keep's trial bind return what f returns: a
// test forces the close-then-bind path (celeris#1654 (iv)) with a refusal. It
// returns the func that puts the trial back. Not for use outside tests.
func SetKeepTrialHookForTest(f func() error) (restore func()) {
	hook := func(unix.Sockaddr) error { return f() }
	prev := keepTrialHook.Swap(&hook)
	return func() { keepTrialHook.Store(prev) }
}
