package redis

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/internal/eventloop"
)

// TestClosedClientCallsReturnErrClosed: after Client.Close every call that
// takes a connection from the pool returns an error matching ErrClosed, not
// the inner pool's internal closed error. NewClient dials nothing, so no
// server is needed: each call stops at the closed pool.
func TestClosedClientCallsReturnErrClosed(t *testing.T) {
	c, err := NewClient("127.0.0.1:1")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	calls := []struct {
		name string
		call func() error
	}{
		{"Get", func() error { _, err := c.Get(ctx, "k"); return err }},
		{"Set", func() error { return c.Set(ctx, "k", "v", 0) }},
		{"Do", func() error { _, err := c.Do(ctx, "PING"); return err }},
		{"Ping", func() error { return c.Ping(ctx) }},
		{"Pipeline.Exec", func() error {
			p := c.Pipeline()
			p.Get("k")
			p.Set("k", "v", 0)
			return p.Exec(ctx)
		}},
		{"TxPipeline", func() error { _, err := c.TxPipeline(ctx); return err }},
		{"Subscribe", func() error {
			ps, err := c.Subscribe(ctx, "ch")
			if ps != nil {
				_ = ps.Close()
			}
			return err
		}},
	}
	for _, tc := range calls {
		err := tc.call()
		if !errors.Is(err, ErrClosed) {
			t.Errorf("%s on a closed Client returned %v (%T), which does not match ErrClosed", tc.name, err, err)
		}
	}
}

// TestAcquireOnAReleasedLoopReturnsErrClosed: a dial that meets the event loop
// a closed Client released (its last holder) returns an error matching
// ErrClosed, not the loop's internal closed error. The pool is built on a
// private loop that is already closed, so the dial meets it every time.
func TestAcquireOnAReleasedLoopReturnsErrClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	// Nothing accepts: the kernel completes the connect from the backlog, and
	// the dial fails at the loop before it would write anything.
	defer func() { _ = ln.Close() }()
	loop, err := eventloop.New(1)
	if err != nil {
		t.Fatalf("eventloop.New: %v", err)
	}
	if err := loop.Close(); err != nil {
		t.Fatalf("loop.Close: %v", err)
	}
	p := newPool(Config{Addr: ln.Addr().String()}, loop, false)
	defer func() { _ = p.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if c, err := p.acquireCmd(ctx, -1); !errors.Is(err, ErrClosed) {
		if c != nil {
			p.discardCmd(c)
		}
		t.Errorf("acquireCmd on a closed loop returned %v (%T), which does not match ErrClosed", err, err)
	}
	if c, err := p.acquirePubSub(ctx); !errors.Is(err, ErrClosed) {
		if c != nil {
			p.releasePubSub(c)
		}
		t.Errorf("acquirePubSub on a closed loop returned %v (%T), which does not match ErrClosed", err, err)
	}
}
