// Package portcheck lets a native engine refuse to start on an address that
// another listener already holds (celeris#1589).
//
// The epoll and io_uring loops bind their listen sockets with SO_REUSEADDR and
// SO_REUSEPORT, so a second server given the address of a running one binds,
// listens and joins the port's reuseport group, and the kernel splits new
// connections between the two without telling either. The check here runs
// once, before the engine's first loop binds: a probe socket bound to the same
// address with SO_REUSEADDR and without SO_REUSEPORT is refused by the kernel
// (EADDRINUSE) whenever any socket listens on an address that overlaps it,
// the SO_REUSEPORT listeners of another server included, and is not refused
// by the TIME_WAIT and other connection ends an earlier listener left behind.
// resource.Config.ReusePort turns the check off.
package portcheck

import (
	"errors"
	"strconv"
)

// ErrAddrInUse is the sentinel an engine's start error matches (errors.Is)
// when the address it was given already has a listener. celeris re-exports it
// as celeris.ErrAddrInUse.
var ErrAddrInUse = errors.New("celeris: another listener holds the address")

// InUseError is the start error of a refused address. It matches
// ErrAddrInUse and unwraps to the probe's bind error (EADDRINUSE), so
// errors.Is(err, syscall.EADDRINUSE) holds for it as it does for the error
// of a net.Listen on a taken address.
type InUseError struct {
	// Addr is the address the engine was asked to listen on.
	Addr string
	// Err is the probe's bind error.
	Err error
}

func (e *InUseError) Error() string {
	return "celeris: another listener holds the address " + strconv.Quote(e.Addr) +
		" (bind: " + e.Err.Error() + "); set Config.ReusePort to share the address on purpose"
}

// Is reports whether target is ErrAddrInUse.
func (e *InUseError) Is(target error) bool { return target == ErrAddrInUse }

// Unwrap returns the probe's bind error.
func (e *InUseError) Unwrap() error { return e.Err }
