//go:build linux

package epoll

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/resource"
)

// The limiter of an engine is the user's Config.MaxConns, never the resolved
// default: Resources.Resolve() returns 65536 for a MaxConns nobody set, and an
// engine that read it would limit every server.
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
	// The adaptive engine hands in the limiter both sub-engines share.
	shared := limit.New(3)
	cfg.ConnLimiter = shared
	e, err = New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if e.ConnLimiter() != shared {
		t.Fatal("the engine built its own limiter over the one it was handed")
	}
}

// The slot of Config.MaxConns across the hand-off: a detach for another engine
// keeps it, a refused or lost adoption gives it back exactly once, a
// reclaim on the source keeps it.
func TestLimiterSlotAcrossTheHandoffPaths(t *testing.T) {
	// Detach keeps the slot.
	l := newHandoffLoop(t, nil)
	l.limiter = limit.New(2)
	l.limiter.TryAcquire()
	cs := &connState{fd: socketpairFD(t, l), liveIdx: -1}
	l.detachFromEpoll(cs.fd, cs)
	if n := l.limiter.Count(); n != 1 {
		t.Fatalf("a detach for a transplant moved the count to %d, want 1 (the slot travels)", n)
	}

	// A refused adoption (descriptor outside the table) ends the connection: one release.
	l.refuseAdopt(-1, engine.Carryover{RemoteAddr: "127.0.0.1:7"})
	if n := l.limiter.Count(); n != 0 {
		t.Fatalf("refuseAdopt left the count at %d, want 0", n)
	}

	// An adoption onto an occupied slot loses the connection: one release.
	l.limiter.TryAcquire()
	fd := socketpairFD(t, l)
	l.conns[fd] = &connState{fd: fd}
	l.attachAdoptedFD(context.Background(), fd, engine.Carryover{RemoteAddr: "127.0.0.1:8"}, 1)
	if n := l.limiter.Count(); n != 0 {
		t.Fatalf("an adoption onto an occupied slot left the count at %d, want 0", n)
	}
}
