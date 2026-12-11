//go:build linux

package celeris

import (
	"fmt"
	"net"

	"github.com/goceleris/celeris/internal/adaptive"
	"github.com/goceleris/celeris/internal/cpumon"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/epoll"
	"github.com/goceleris/celeris/internal/engine/iouring"
	"github.com/goceleris/celeris/internal/engine/std"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

func createEngine(cfg resource.Config, handler stream.Handler, cpuMon cpumon.Monitor) (engine.Engine, error) {
	switch cfg.Engine {
	case engine.IOUring, engine.Epoll, engine.Adaptive:
		// Before the engine exists, so before anything closes the listener
		// to take over its address.
		if err := checkNativeListener(cfg.Engine, cfg.Listener); err != nil {
			return nil, err
		}
	}
	switch cfg.Engine {
	case engine.IOUring:
		return iouring.New(cfg, handler)
	case engine.Epoll:
		return epoll.New(cfg, handler)
	case engine.Adaptive:
		return adaptive.New(cfg, handler, cpuMon)
	case engine.Std:
		return std.New(cfg, handler)
	default:
		return nil, fmt.Errorf("unknown engine type: %v", cfg.Engine)
	}
}

// checkNativeListener refuses a listener that the epoll, io_uring and adaptive
// engines cannot serve as given (celeris#1682). Those engines take only the
// listener's address, close it and bind TCP sockets of their own; they never
// call its Accept. Whatever another listener type does with a connection would
// be dropped without an error, so that the port of a tls.NewListener would be
// served without TLS. The check is for *net.TCPListener exactly: a type that
// embeds one is refused too, since an Accept of its own would never run. A nil
// ln means no listener was supplied.
func checkNativeListener(e engine.EngineType, ln net.Listener) error {
	if ln == nil {
		return nil
	}
	if _, ok := ln.(*net.TCPListener); ok {
		return nil
	}
	return fmt.Errorf("celeris: the %s engine cannot serve a listener of type %T: it needs a TCP listener "+
		"of type *net.TCPListener, as net.Listen returns, because it takes only the listener's address "+
		"and binds sockets of its own, so TLS or anything else this listener does with a connection "+
		"would be lost; use Config.Engine: celeris.Std to serve this listener, or terminate TLS in "+
		"front of the server", e, ln)
}
