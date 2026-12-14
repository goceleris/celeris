//go:build !linux

package portcheck

import (
	"errors"
	"net"
	"runtime"
)

// ErrReusePortUnsupported is the start error of a server with
// Config.ReusePort on a platform where celeris does not share a port
// (celeris#1589): the option is never ignored silently.
var ErrReusePortUnsupported = errors.New("celeris: Config.ReusePort is supported on Linux only: on " + runtime.GOOS +
	" the kernel does not split new connections among listeners that share a port the way Linux's SO_REUSEPORT does")

// StdListen is the std engine's listen outside Linux: net.Listen, refusing
// Config.ReusePort, and an address another listener holds is an *InUseError
// (it matches ErrAddrInUse as well as the system's error).
func StdListen(addr string, reusePort bool) (net.Listener, error) {
	if reusePort {
		return nil, ErrReusePortUnsupported
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil && isAddrInUse(err) {
		return nil, &InUseError{Addr: addr, Err: err}
	}
	return ln, err
}
