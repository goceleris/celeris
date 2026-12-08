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

// Why a listener on the address refused the start, as far as the kernel
// tells: what the error text then recommends. The text never names an option
// that cannot help.
const (
	// ShareUnknown: not probed (a platform without the probe, or the std
	// engine on one): the text names ReusePort as the option for sharing.
	ShareUnknown = iota
	// ShareOK: a socket with SO_REUSEPORT could bind beside the holder, so
	// Config.ReusePort would share the address.
	ShareOK
	// ShareNo: not even a socket with SO_REUSEPORT can bind beside the
	// holder (a net.Listen or std listener, or one of another user):
	// ReusePort cannot help.
	ShareNo
	// ShareHandedOver: the holder is the very listener handed to
	// StartWithListener, its descriptor still open elsewhere (a passed
	// descriptor the old process kept, or a copy such as File() made), on the
	// path where the engine closed it instead of keeping it (celeris#1654:
	// a listener from InheritListener, or one Keep refused).
	ShareHandedOver
)

// InUseError is the start error of a refused address. It matches
// ErrAddrInUse and unwraps to the bind error (EADDRINUSE), so
// errors.Is(err, syscall.EADDRINUSE) holds for it as it does for the error
// of a net.Listen on a taken address.
type InUseError struct {
	// Addr is the address the engine was asked to listen on.
	Addr string
	// Err is the bind error.
	Err error
	// Share is what the error-path probe found (ShareUnknown, ShareOK,
	// ShareNo, ShareHandedOver).
	Share int
}

func (e *InUseError) Error() string {
	head := "celeris: another listener holds the address " + strconv.Quote(e.Addr) + " (bind: " + e.Err.Error() + ")"
	switch e.Share {
	case ShareNo:
		return head + "; it does not share the address (it has no SO_REUSEPORT, or it belongs to another user), so Config.ReusePort cannot help: stop it first"
	case ShareHandedOver:
		return head + ": it is the listener handed to StartWithListener, whose descriptor is still open elsewhere (in another process, or a copy in this one). " +
			"The epoll, io_uring and adaptive engines closed this listener and bound their own sockets " +
			"(it came from InheritListener, already had SO_REUSEPORT, or the kernel let no socket bind beside it), " +
			"and their sockets cannot share a port with a listener that stays open elsewhere. " +
			"To restart without refusing connections on these engines, start the new process with Config.ReusePort " +
			"while the old one serves, then stop the old one; the descriptor hand-off of InheritListener works on the std engine only"
	}
	return head + "; set Config.ReusePort to share the address on purpose"
}

// Is reports whether target is ErrAddrInUse.
func (e *InUseError) Is(target error) bool { return target == ErrAddrInUse }

// Unwrap returns the bind error.
func (e *InUseError) Unwrap() error { return e.Err }
