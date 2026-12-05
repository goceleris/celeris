package std

import (
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/resource"
)

func TestEngineLimiterIsTheUsersMaxConnsOnly(t *testing.T) {
	cfg := resource.Config{Addr: "127.0.0.1:0", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if got := cfg.Resources.Resolve().MaxConns; got != 65536 {
		t.Fatalf("PREMISE: Resolve().MaxConns = %d for an unset MaxConns; the trap this test guards moved", got)
	}
	e, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if l := e.ConnLimiter(); l != nil {
		t.Fatalf("an unset MaxConns built a limiter of %d", l.Max())
	}
	cfg.Resources.MaxConns = 7
	e, err = New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if l := e.ConnLimiter(); l == nil || l.Max() != 7 {
		t.Fatalf("MaxConns 7: limiter = %v", l)
	}
}

func newLimitedListener(t *testing.T, n int) (*limitListener, *limit.Limiter) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lim := limit.New(n)
	l := newLimitListener(ln, lim)
	t.Cleanup(func() { _ = l.Close() })
	return l, lim
}

// Accept does not call the listener's Accept at the limit, so the connection
// that arrives waits in the kernel's queue; it is taken when a slot frees.
func TestLimitListenerAcceptWaitsForASlot(t *testing.T) {
	l, lim := newLimitedListener(t, 1)
	dial := func() net.Conn {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	dial()
	first, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	dial() // connects: the kernel queues it
	got := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			got <- c
		}
	}()
	select {
	case <-got:
		t.Fatal("Accept returned a connection at the limit")
	case <-time.After(200 * time.Millisecond):
	}
	if n := lim.Count(); n != 1 {
		t.Fatalf("count %d at the limit, want 1", n)
	}
	_ = first.Close()
	_ = first.Close()
	var second net.Conn
	select {
	case second = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return after the slot was freed")
	}
	_ = second.Close()
	if n := lim.Count(); n != 0 {
		t.Fatalf("count %d after both closed, want 0", n)
	}
}

// Close wakes an Accept that waits for a slot, with net.ErrClosed, so that the
// server's shutdown does not hang on it.
func TestLimitListenerCloseEndsAWait(t *testing.T) {
	l, lim := newLimitedListener(t, 1)
	if !lim.TryAcquire() { // the one slot is held elsewhere
		t.Fatal("acquire")
	}
	res := make(chan error, 1)
	go func() { _, err := l.Accept(); res <- err }()
	time.Sleep(100 * time.Millisecond)
	_ = l.Close()
	select {
	case err := <-res:
		if err == nil {
			t.Fatal("Accept returned nil after Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return after Close")
	}
	lim.Release()
}

// A listener error gives the slot back.
func TestLimitListenerAcceptErrorReleases(t *testing.T) {
	l, lim := newLimitedListener(t, 1)
	_ = l.Listener.Close() // the wrapped listener fails; the limit listener is not closed
	if _, err := l.Accept(); err == nil {
		t.Fatal("Accept on a closed listener returned nil")
	}
	if n := lim.Count(); n != 0 {
		t.Fatalf("count %d after a failed Accept, want 0", n)
	}
}
