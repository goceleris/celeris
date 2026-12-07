//go:build linux

package portcheck

import (
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

// ports holds the in-process lock of every port a native engine of this
// process is starting on, with the number of starts that want it.
var (
	portsMu sync.Mutex
	ports   = map[int]*portLock{}
)

type portLock struct {
	mu   sync.Mutex
	refs int
}

// Lock takes this process's start lock of port and returns its release. An
// engine holds it from its probe until its loops are listening (or it has
// failed), so of two engines of one process that start on one port at the
// same instant, the second probes only once the first listens, and is
// refused. The lock is per port, not per address: two addresses that
// overlap (0.0.0.0:P and 127.0.0.1:P) share it, and two that do not merely
// wait for each other's start. Port 0 takes no lock (the kernel gives each
// such start a port of its own).
func Lock(port int) (unlock func()) {
	if port == 0 {
		return func() {}
	}
	portsMu.Lock()
	pl := ports[port]
	if pl == nil {
		pl = &portLock{}
		ports[port] = pl
	}
	pl.refs++
	portsMu.Unlock()
	pl.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			pl.mu.Unlock()
			portsMu.Lock()
			pl.refs--
			if pl.refs == 0 {
				delete(ports, port)
			}
			portsMu.Unlock()
		})
	}
}

// Start is the check of an epoll or io_uring engine that is about to bind
// addr on its loops, as parse makes it a socket address (the loops' own
// parse, so the probe has their family and address). It takes the port's
// start lock and probes. When the probe binds, it takes a start hold: a
// socket bound to the same address with SO_REUSEPORT and without
// SO_REUSEADDR that never listens, the hold the engines take for port 0
// (bindiag.ResolvePort0). The engine's loop sockets (same user, SO_REUSEPORT)
// bind and listen beside it; a probe of another server, which sets no
// SO_REUSEPORT, is refused by it. So between this server's probe and its
// first listening loop, the time another process's server could probe and
// start beside it is cut to the moment between the probe's close and the
// hold's bind. Where the kernel refuses the hold (the port still has the
// TIME_WAIT ends of a listener without SO_REUSEPORT), the start goes on
// without it, and the window is the whole time to the first listen.
//
// It returns the release the engine calls once its loops are listening or it
// has failed: it closes the hold and gives the lock back (calling it more than
// once is harmless). On a refusal it releases the lock itself and returns the
// *InUseError. An address parse rejects, or with port 0, is not checked: the
// loops report the first themselves, and the kernel gives the second a port
// nothing is bound to.
func Start(addr string, parse func(string) (unix.Sockaddr, error)) (release func(), err error) {
	sa, perr := parse(addr)
	if perr != nil {
		return func() {}, nil
	}
	port := sockaddrPort(sa)
	if port == 0 {
		return func() {}, nil
	}
	unlock := Lock(port)
	if err := Probe(addr, sa); err != nil {
		unlock()
		return func() {}, err
	}
	hold := startHold(sa)
	var once sync.Once
	return func() {
		once.Do(func() {
			if hold >= 0 {
				_ = unix.Close(hold)
			}
			unlock()
		})
	}, nil
}

// startHold binds the start hold Start describes and returns its descriptor,
// or -1 when the kernel refuses it.
func startHold(sa unix.Sockaddr) int {
	fd, err := unix.Socket(family(sa), unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1
	}
	if unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1) != nil || unix.Bind(fd, sa) != nil {
		_ = unix.Close(fd)
		return -1
	}
	return fd
}

func family(sa unix.Sockaddr) int {
	if _, ok := sa.(*unix.SockaddrInet6); ok {
		return unix.AF_INET6
	}
	return unix.AF_INET
}

func sockaddrPort(sa unix.Sockaddr) int {
	switch s := sa.(type) {
	case *unix.SockaddrInet4:
		return s.Port
	case *unix.SockaddrInet6:
		return s.Port
	}
	return 0
}

// Probe reports whether sa already has a listener: it binds one socket to sa
// in its family with SO_REUSEADDR and without SO_REUSEPORT, never listens on
// it, and closes it. addr is the address as the caller was given it, for the
// error.
//
// The kernel refuses that bind with EADDRINUSE when a socket listens on an
// address that overlaps sa (the same address, a wildcard of the family, or a
// dual-stack IPv6 wildcard), whatever options that socket set, because a
// listening socket shares its port only with sockets that set SO_REUSEPORT,
// and only when both did. It does not refuse it for the connection ends an
// earlier listener left (TIME_WAIT and the like, which carry SO_REUSEADDR
// from the listener): two sockets that both set SO_REUSEADDR may share a port
// while neither listens. So a restart on a port that still has those ends
// starts. The engine's own loop sockets, which set SO_REUSEADDR and
// SO_REUSEPORT, bind and listen beside a bound probe as well.
//
// A refusal is returned as *InUseError (it matches ErrAddrInUse). Any other
// failure (no such address on this host, a privileged port, no socket
// family) returns nil: the probe proves nothing, and the loops' own bind
// reports it with its diagnostics.
//
// IPV6_V6ONLY is left at the host's default, as the loops leave it.
func Probe(addr string, sa unix.Sockaddr) error {
	fd, err := unix.Socket(family(sa), unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		return nil
	}
	if err := unix.Bind(fd, sa); errors.Is(err, unix.EADDRINUSE) {
		return &InUseError{Addr: addr, Err: err, Share: ShareProbe(sa)}
	}
	return nil
}

// ShareProbe tells, on the error path only, whether Config.ReusePort could
// help: it binds one socket to sa with SO_REUSEADDR and SO_REUSEPORT, never
// listening, and closes it. The kernel lets it bind beside a listener only
// when that listener set SO_REUSEPORT too and belongs to the same user, which
// is exactly when the engines' loops would share the port (ShareOK);
// otherwise ShareNo. Any failure but EADDRINUSE proves nothing (ShareUnknown).
func ShareProbe(sa unix.Sockaddr) int {
	fd, err := unix.Socket(family(sa), unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return ShareUnknown
	}
	defer func() { _ = unix.Close(fd) }()
	if unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1) != nil ||
		unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1) != nil {
		return ShareUnknown
	}
	switch err := unix.Bind(fd, sa); {
	case err == nil:
		return ShareOK
	case errors.Is(err, unix.EADDRINUSE):
		return ShareNo
	}
	return ShareUnknown
}
