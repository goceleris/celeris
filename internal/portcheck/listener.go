package portcheck

import (
	"fmt"
	"net"
)

// UnsupportedListener is the start error of an engine that is handed a listener
// which wraps what it does with a connection.
//
// The epoll, io_uring and adaptive engines read only the address of the listener they are given,
// close it, and bind sockets of their own, so a tls.NewListener, a connection limiter or a PROXY
// protocol reader is never asked to accept a connection (celeris#1682).
type UnsupportedListener struct {
	// Engine is the engine that refused ("epoll", "io_uring" or "adaptive").
	Engine string
	// Type is the Go type of the listener, as %T prints it.
	Type string
}

func (e *UnsupportedListener) Error() string {
	return fmt.Sprintf("celeris: the %s engine cannot serve the listener it is given (%s) as it is: "+
		"it closes that listener and binds sockets of its own, so what the listener does with a connection "+
		"(TLS, a connection limit, the PROXY protocol) is lost. Hand it to the std engine, which serves it "+
		"as given, or terminate TLS in front of the server",
		e.Engine, e.Type)
}

// RefuseUnsupportedListener returns a *UnsupportedListener when engine cannot serve ln as it is.
// A *net.TCPListener, or no listener at all, is accepted.
func RefuseUnsupportedListener(engine string, ln net.Listener) error {
	if ln == nil {
		return nil
	}
	if _, ok := ln.(*net.TCPListener); ok {
		return nil
	}
	return &UnsupportedListener{Engine: engine, Type: fmt.Sprintf("%T", ln)}
}
