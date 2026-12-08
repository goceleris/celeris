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
	// descriptor the old process kept, or a copy such as File() made).
	ShareHandedOver
	// ShareTakenInGap: the address was refused after the engine closed the
	// listener handed to StartWithListener, and that listener's own bind had
	// proved nothing else listened there (HandedAlone): another socket took
	// the port in the moment it was free, before the engine's sockets bound it
	// (celeris#1654).
	ShareTakenInGap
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
	// ShareNo, ShareHandedOver, ShareTakenInGap).
	Share int
}

func (e *InUseError) Error() string {
	head := "celeris: another listener holds the address " + strconv.Quote(e.Addr) + " (bind: " + e.Err.Error() + ")"
	switch e.Share {
	case ShareNo:
		return head + "; it does not share the address (it has no SO_REUSEPORT, or it belongs to another user), so Config.ReusePort cannot help: stop it first"
	case ShareHandedOver:
		return head + ": it is the listener handed to StartWithListener, whose socket is still open elsewhere " +
			"(a descriptor kept by or passed to another process, a socket-activation manager, or a copy in this one). " +
			"The epoll, io_uring and adaptive engines close the listener they are given and bind sockets of their own, " +
			"which cannot share a port with a socket that stays open elsewhere. " +
			"The std engine is the way to serve a socket shared with another process: " +
			"a descriptor hand-off works on the std engine only"
	case ShareTakenInGap:
		return head + ": the address had no listener for a moment, while the engine closed the listener handed to " +
			"StartWithListener and bound sockets of its own (the epoll, io_uring and adaptive engines do not serve the " +
			"given listener itself), and another socket took it then. " +
			"Start the server on Config.Addr, where the engine holds its own port with no such moment, " +
			"or hand the listener to the std engine, which serves it as given"
	}
	return head + "; set Config.ReusePort to share the address on purpose"
}

// Is reports whether target is ErrAddrInUse.
func (e *InUseError) Is(target error) bool { return target == ErrAddrInUse }

// Unwrap returns the bind error.
func (e *InUseError) Unwrap() error { return e.Err }

// TakenInGap returns err, a refusal of the address an engine met after it
// closed a listener handed to StartWithListener, worded as ShareTakenInGap
// when it is an *InUseError; any other error is returned as it is. The engine
// calls it only for a listener whose own bind proved nothing else listened
// there (HandedAlone) and that is not still open elsewhere (HandedOver), and
// only when HandedOver could read /proc (ProcNetReadable): without it a copy
// open elsewhere is refused alike, and the probe's wording is kept.
func TakenInGap(err error) error {
	var inUse *InUseError
	if !errors.As(err, &inUse) {
		return err
	}
	return &InUseError{Addr: inUse.Addr, Err: inUse.Err, Share: ShareTakenInGap}
}
