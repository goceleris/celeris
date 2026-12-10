// Package nativetest starts a server for a test on a loopback port the test
// binds itself, the way a test hands a listener to a native engine
// (celeris#1653).
//
// On the epoll, io_uring and adaptive engines StartWithListener takes the
// address from the listener, closes it, and the engine's loops bind their own
// sockets. In that gap another server of the same test binary can take the
// port (127.0.0.1:0 hands out a port just freed), and the loops are then
// refused with an address-in-use error (celeris#1606). A test that only logs
// Start's error and does not wait for its own server sends its requests to
// the other server and reads its answers.
//
// [Start] and [StartOpts] close that hole for every test that starts a server
// this way:
//
//   - a Start that returns an error fails the test at once;
//   - no address is handed to the test before the server it started has
//     bound it: the wait reads the server's own state ([Server.Addr]), and the
//     address returned is that server's, never the listener's;
//   - an address-in-use refusal starts a new server on a fresh port, at most
//     [AddrInUseRetries] times, each logged with t.Logf;
//   - an io_uring start refused for ring memory still charged to
//     RLIMIT_MEMLOCK (ENOMEM, "cannot allocate memory") is retried with a new
//     server for up to [MemlockWindow], as the tests' own helpers did.
//
// The package does not import the celeris root package, so the root
// package's own tests can use it: [Server] is the part of *celeris.Server it
// calls.
package nativetest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/portcheck"
)

// Server is what the helper calls on a server: *celeris.Server has it.
type Server interface {
	StartWithListener(ln net.Listener) error
	Addr() net.Addr
	Shutdown(ctx context.Context) error
}

const (
	// AddrInUseRetries is how many times an address-in-use refusal is
	// answered with a new server on a fresh port before the test fails.
	AddrInUseRetries = 5
	// MemlockWindow is how long an io_uring start refused with ENOMEM is
	// retried with a new server: the window of the helpers this one
	// replaced (the drain-order test's own loop, and the middleware tests').
	MemlockWindow = 10 * time.Second
	// ReadyTimeout bounds the wait for a started server to bind its address.
	ReadyTimeout = 30 * time.Second
	// StopTimeout is the Shutdown deadline of [Started.Stop], and the time
	// it then waits for Start to return.
	StopTimeout = 10 * time.Second

	pollEvery = 2 * time.Millisecond
)

// Options changes how [StartOpts] starts the server. The zero value is what
// [Start] uses.
type Options[S Server] struct {
	// Start starts s on ln and returns when the server stops, as
	// StartWithListener does. Nil means s.StartWithListener(ln). A test
	// that stops its server by a context passes a func that calls
	// StartWithListenerAndContext.
	Start func(s S, ln net.Listener) error
	// Listen binds the listener each attempt hands to Start. Nil means
	// net.Listen("tcp", "127.0.0.1:0"). It must bind a fresh port at every
	// call.
	Listen func() (net.Listener, error)
	// Skip, when set, is asked first about every Start error but an
	// address-in-use refusal: true skips the test with that error (an
	// engine this host does not have) instead of retrying or failing it.
	Skip func(err error) bool
	// Absent, when set, is asked next about the same errors: true makes
	// StartOpts log the error and return nil, for a test that leaves out
	// the mode of an engine this host cannot run. A refusal of the address
	// is never taken for an absent engine: it is retried, then fails.
	Absent func(err error) bool

	// NoMemlockRetry turns off the ENOMEM retry: such a start fails at once
	// (or goes to Skip or Absent), for a test that must not wait on it.
	NoMemlockRetry bool

	// startAddr, set by StartAddr, starts the server on the address its
	// Config holds (port 0), with no listener: Listen and Start are unused.
	startAddr func(s S) error
}

// Started is a server [Start] started and saw bind its address.
type Started[S Server] struct {
	// Server is the server that serves on Addr.
	Server S
	// Addr is the address Server reported once it was bound (Server.Addr),
	// as host:port.
	Addr string

	t        testing.TB
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
	stopOnce sync.Once
}

// Done is closed when Start has returned.
func (r *Started[S]) Done() <-chan struct{} { return r.done }

// Err is what Start returned. It is valid once Done is closed.
func (r *Started[S]) Err() error { return r.err }

// Stop shuts the server down unless Start has returned already (with a
// [StopTimeout] deadline), waits up to
// [StopTimeout] for Start to return, and returns what Start returned. A test
// that has already stopped the server some other way (a cancelled context or
// its own Shutdown) may still call it. Only the first call shuts the server
// down; a later call returns the same value. The test's cleanup calls it.
func (r *Started[S]) Stop() error {
	r.stopOnce.Do(func() {
		// A server whose Start has returned is stopped already; a Shutdown
		// would only run its OnShutdown hooks a second time.
		select {
		case <-r.done:
			return
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), StopTimeout)
		defer cancel()
		_ = r.Server.Shutdown(ctx)
		select {
		case <-r.done:
		case <-time.After(StopTimeout):
			r.t.Errorf("nativetest: Start on %s did not return within %v of Shutdown", r.Addr, StopTimeout)
		}
	})
	select {
	case <-r.done:
		return r.err
	default:
		return errors.New("nativetest: Start has not returned")
	}
}

// Start builds a server with mk, starts it with StartWithListener on a
// listener bound to 127.0.0.1:0, waits until that server has bound its
// address, and returns it. It is [StartOpts] with the zero [Options].
func Start[S Server](t testing.TB, mk func() S) *Started[S] {
	t.Helper()
	return StartOpts(t, mk, Options[S]{})
}

// Port0 is the address [StartAddr] hands to mk for Config.Addr.
const Port0 = "127.0.0.1:0"

// AddrServer is a [Server] that can bind its own address, as *celeris.Server
// can.
type AddrServer interface {
	Server
	StartWithContext(ctx context.Context) error
}

// StartAddr is the gap-free form, for a test that does not need a listener of
// its own: mk builds the server with Config.Addr set to the addr it is given
// ([Port0]), and the server is started by StartWithContext under a context of
// its own, which [Started.Cancel] cancels. The engine then picks the port and
// holds it from the pick to its loops' bind (the epoll and io_uring engines'
// port-0 hold, and adaptive's), so no other server can take it in between,
// as it can in the close and rebind of a listener handed to
// StartWithListener. The rest is [StartOpts]: a Start error fails the test
// at once, the address returned is the server's own, ENOMEM is retried, and
// o.Skip is asked first; o.Listen and o.Start are not used.
func StartAddr[S AddrServer](t testing.TB, mk func(addr string) S, o Options[S]) *Started[S] {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	o.startAddr = func(s S) error { return s.StartWithContext(ctx) }
	r := StartOpts(t, func() S { return mk(Port0) }, o)
	if r != nil {
		r.cancel = cancel
	}
	return r
}

// ContextServer is a [Server] that can also be started under a context, as
// *celeris.Server can.
type ContextServer interface {
	Server
	StartWithListenerAndContext(ctx context.Context, ln net.Listener) error
}

// StartContext is [Start] with the server started by
// StartWithListenerAndContext under a context of its own, which
// [Started.Cancel] cancels (the test's cleanup cancels it too).
func StartContext[S ContextServer](t testing.TB, mk func() S) *Started[S] {
	t.Helper()
	return StartContextOpts(t, mk, Options[S]{})
}

// StartContextOpts is [StartContext] with o.Listen; o.Start is replaced by
// the call to StartWithListenerAndContext.
func StartContextOpts[S ContextServer](t testing.TB, mk func() S, o Options[S]) *Started[S] {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	o.Start = func(s S, ln net.Listener) error { return s.StartWithListenerAndContext(ctx, ln) }
	r := StartOpts(t, mk, o)
	if r != nil {
		r.cancel = cancel
	}
	return r
}

// Cancel asks the server to stop and returns at once: it cancels the
// context of a server [StartContext] started, and starts [Started.Stop] on
// its own goroutine for one [Start] started. [Started.Wait] or
// [Started.Done] tells when Start has returned.
func (r *Started[S]) Cancel() {
	if r.cancel != nil {
		r.cancel()
		return
	}
	go func() { _ = r.Stop() }()
}

// Wait waits for Start to return and returns what it returned.
func (r *Started[S]) Wait() error {
	<-r.done
	return r.err
}

// StartOpts builds a server with mk, starts it on a fresh loopback listener
// with o.Start, and returns it once the server reports its own address.
//
// mk is called again for every new attempt, since a server whose start
// failed cannot start again: it registers the routes each time. The test
// fails at once when Start returns an error, except for an address-in-use
// refusal, which is retried on a fresh port up to [AddrInUseRetries] times,
// and an io_uring ENOMEM, retried for [MemlockWindow]. Each address-in-use
// retry is logged. It returns nil only for an error o.Absent accepts. The
// test's cleanup stops the server ([Started.Stop]) and logs a Start error.
func StartOpts[S Server](t testing.TB, mk func() S, o Options[S]) *Started[S] {
	t.Helper()
	start := o.Start
	if start == nil {
		start = func(s S, ln net.Listener) error { return s.StartWithListener(ln) }
	}
	listen := o.Listen
	if listen == nil {
		listen = func() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	}
	memlockUntil := time.Now().Add(MemlockWindow)
	inUse, memlock := 0, 0
	for {
		var ln net.Listener
		want := Port0
		if o.startAddr == nil {
			var err error
			if ln, err = listen(); err != nil {
				t.Fatalf("nativetest: listen: %v", err)
			}
			want = ln.Addr().String()
		}
		s := mk()
		r := &Started[S]{Server: s, t: t, done: make(chan struct{})}
		go func() {
			defer close(r.done)
			if ln == nil {
				r.err = o.startAddr(s)
				return
			}
			r.err = start(s, ln)
		}()
		addr, err := r.waitBound(want)
		if err == nil {
			if memlock > 0 {
				t.Logf("nativetest: the start on %s came after %d retries on io_uring ENOMEM", addr, memlock)
			}
			r.Addr = addr
			t.Cleanup(func() {
				if err := r.Stop(); err != nil {
					t.Logf("nativetest: Start on %s returned %v", addr, err)
				}
			})
			return r
		}
		// The engine closes ln on every path but one (ErrAlreadyStarted);
		// a second Close only returns an error.
		if ln != nil {
			_ = ln.Close()
		}
		r.abandon()
		// A refusal of the address, and the helper's own finding that the
		// server did not bind (it hung, or returned nil, or bound another
		// port), are never taken for an engine this host cannot run: Skip
		// and Absent are not asked about them, and they are not retried as
		// ENOMEM.
		refused := errors.Is(err, portcheck.ErrAddrInUse) || errors.Is(err, syscall.EADDRINUSE)
		var we *waitError
		judged := !refused && !errors.As(err, &we)
		switch {
		case judged && o.Skip != nil && o.Skip(err):
			t.Skipf("nativetest: the server cannot start on this host: %v", err)
		case judged && o.Absent != nil && o.Absent(err):
			t.Logf("nativetest: the server cannot start on this host, left out: %v", err)
			return nil
		case refused && inUse < AddrInUseRetries:
			inUse++
			t.Logf("nativetest: the start on %s was refused (%v); starting a new server on a fresh port (retry %d of %d)",
				want, err, inUse, AddrInUseRetries)
		case judged && !o.NoMemlockRetry && isMemlock(err) && time.Now().Before(memlockUntil):
			memlock++
			time.Sleep(pollEvery)
		default:
			t.Fatalf("nativetest: the server did not start on %s: %v", want, err)
		}
	}
}

// waitBound waits until the server reports the address it bound, or Start
// returns, or ReadyTimeout passes. It returns the server's address; an
// address whose port is not the listener's is an error.
func (r *Started[S]) waitBound(want string) (string, error) {
	_, wantPort, _ := net.SplitHostPort(want)
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	timeout := time.NewTimer(ReadyTimeout)
	defer timeout.Stop()
	for {
		// A Start that has returned decides, even when the server published
		// its address first (std does, before its Serve fails).
		select {
		case <-r.done:
			if r.err == nil {
				return "", &waitError{"nativetest: Start returned nil before the server bound its address"}
			}
			return "", r.err
		default:
		}
		if a := r.Server.Addr(); a != nil {
			got := a.String()
			if _, port, err := net.SplitHostPort(got); err != nil || port == "0" || (wantPort != "0" && port != wantPort) {
				return "", &waitError{fmt.Sprintf("nativetest: the server reports %s, not the port of the listener it was given (%s)", got, want)}
			}
			return got, nil
		}
		select {
		case <-r.done:
			if r.err == nil {
				return "", &waitError{"nativetest: Start returned nil before the server bound its address"}
			}
			return "", r.err
		case <-timeout.C:
			return "", &waitError{fmt.Sprintf("nativetest: the server did not bind %s within %v", want, ReadyTimeout)}
		case <-tick.C:
		}
	}
}

// abandon stops a server whose start failed or did not finish, and waits for
// its Start to return. A Start that has returned released what it held
// (celeris#737, #747), and a Shutdown would run the server's OnShutdown
// hooks, which a test may have shared with the server of the next attempt:
// only a start that did not finish is shut down.
func (r *Started[S]) abandon() {
	select {
	case <-r.done:
		return
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), StopTimeout)
	defer cancel()
	_ = r.Server.Shutdown(ctx)
	select {
	case <-r.done:
	case <-time.After(StopTimeout):
		r.t.Errorf("nativetest: an abandoned Start did not return within %v of Shutdown", StopTimeout)
	}
}

// waitError is the helper's own finding that a started server did not bind:
// never a reason to skip, leave a mode out, or retry.
type waitError struct{ msg string }

func (e *waitError) Error() string { return e.msg }

// isMemlock reports an io_uring ring that could not be set up because the
// memory of an earlier ring is still charged to RLIMIT_MEMLOCK: the engine's
// "io_uring_setup: cannot allocate memory", or the same pressure one step
// earlier, at the capability probe, which reads a failed ring as no io_uring
// ("io_uring not available on this system"; see test/server's isRingENOMEM).
// A test reaches the helper with io_uring only after its own probe found it,
// so that text here is the transient; on a kernel without io_uring the start
// fails after MemlockWindow instead of at once.
func isMemlock(err error) bool {
	if errors.Is(err, syscall.ENOMEM) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "cannot allocate memory") || strings.Contains(msg, "io_uring not available on this system")
}
