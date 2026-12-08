//go:build linux

package busypolltest

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"

	celeris "github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// NewServer returns a celeris server on the epoll engine whose
// Config.SocketBusyPoll is busyPoll, that has not been started: a driver opened
// WithEngine of it cannot reach an event loop of the server, and runs on its own.
func NewServer(busyPoll time.Duration) *celeris.Server {
	return celeris.New(celeris.Config{Addr: "127.0.0.1:0", Engine: celeris.Epoll, SocketBusyPoll: busyPoll})
}

// StartServer runs a celeris server on the epoll engine, on a loopback port
// it binds itself and with no routes, whose Config.SocketBusyPoll is busyPoll, and
// returns it once it is listening. Its event loop is the one a driver opened
// WithEngine(srv) registers its descriptors on. The server is shut down when
// the test ends. A host that cannot run the epoll engine skips the test.
func StartServer(t testing.TB, busyPoll time.Duration) *celeris.Server {
	t.Helper()
	// The engine binds NewServer's 127.0.0.1:0 and holds the port itself, so
	// no other server can take it before the loop binds (nativetest.StartAddr,
	// celeris#1653). Any other Start error means the epoll engine cannot run
	// on this host and skips the test; an address refusal is never read as
	// that (it fails the test after the helper's retries).
	// A server that does not bind fails the test, as it did (the
	// helper never asks Skip or Absent about that).
	r := nativetest.StartAddr(t, func(string) *celeris.Server { return NewServer(busyPoll) }, nativetest.Options[*celeris.Server]{
		Skip: func(error) bool { return true },
	})
	if r.Server.EventLoopProvider() == nil {
		t.Skip("the epoll server has no EventLoopProvider")
	}
	return r.Server
}

// BusyPoll is SO_BUSY_POLL, in microseconds, of fd.
func BusyPoll(t testing.TB, fd int) int {
	t.Helper()
	v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_BUSY_POLL)
	if err != nil {
		t.Fatalf("getsockopt SO_BUSY_POLL on fd %d: %v", fd, err)
	}
	return v
}
