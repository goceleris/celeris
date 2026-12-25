//go:build linux

package sockopts

import (
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// KeepAlive is the TCP keep-alive a native engine's listen socket carries.
// The kernel counts both times in whole seconds and refuses zero.
type KeepAlive struct {
	Idle     int // seconds with nothing received before the first probe
	Interval int // seconds between probes
	Probes   int // unanswered probes after which the connection is reset
}

// goKeepAlive is what Go's net package sets on a connection net.Listen
// accepts, so what the std engine's connections carry: net's
// defaultTCPKeepAliveIdle, defaultTCPKeepAliveInterval and
// defaultTCPKeepAliveCount.
var goKeepAlive = KeepAlive{Idle: 15, Interval: 15, Probes: 9}

// listenKeepAlive replaces goKeepAlive in tests; nil otherwise. Atomic: an
// engine of an earlier test may still be re-creating a listen socket while a
// test sets it.
var listenKeepAlive atomic.Pointer[KeepAlive]

// SetListenKeepAlive turns TCP keep-alive on, with Go's settings, on a listen
// socket (celeris#1786). Linux copies SO_KEEPALIVE and the three TCP_KEEP*
// values onto every socket accepted from it, so the engines pay nothing per
// accept. Without it a peer that vanishes without a FIN is never noticed on a
// connection that has nothing to send and that no timeout covers.
func SetListenKeepAlive(fd int) error {
	k := goKeepAlive
	if p := listenKeepAlive.Load(); p != nil {
		k = *p
	}
	for _, o := range [...]struct{ level, name, value int }{
		{unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, k.Idle},
		{unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, k.Interval},
		{unix.IPPROTO_TCP, unix.TCP_KEEPCNT, k.Probes},
		{unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1},
	} {
		if err := setsockoptInt(fd, o.level, o.name, o.value); err != nil {
			return err
		}
	}
	return nil
}

// SetListenKeepAliveForTest makes every listen socket set up from now on
// carry k, until restore is called. For this module's tests only: there is no
// Config field, and no program outside the module can import the package.
func SetListenKeepAliveForTest(k KeepAlive) (restore func()) {
	old := listenKeepAlive.Swap(&k)
	return func() { listenKeepAlive.Store(old) }
}
