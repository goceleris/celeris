package sse

import (
	"context"
	"errors"
	"testing"
)

// A Client used after the handler returned: Send documents that it must not be
// called then, and a goroutine that does call it anyway (std cannot keep a
// stream past the handler) gets an error, never a nil dereference or a send on
// a closed channel.
func TestStaleClientCallsReturnErrors(t *testing.T) {
	pe := NewPreparedEvent(Event{Data: "x"})
	calls := map[string]func(c *Client) error{
		"Send":               func(c *Client) error { return c.Send(Event{Data: "x"}) },
		"SendData":           func(c *Client) error { return c.SendData("x") },
		"SendComment":        func(c *Client) error { return c.SendComment("x") },
		"WritePreparedEvent": func(c *Client) error { return c.WritePreparedEvent(pe) },
		"Close":              func(c *Client) error { return c.Close() },
		"Send after Close":   func(c *Client) error { _ = c.Close(); return c.Send(Event{Data: "x"}) },
	}
	for name, call := range calls {
		t.Run("released/"+name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			c := acquireClient(ctx, nil, cancel, "")
			releaseClient(c) // no Close first: a rejected OnConnect
			if err := call(c); err != nil && !errors.Is(err, ErrClientClosed) && !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected error %v", err)
			}
		})
	}

	t.Run("queued/released", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		c := acquireClient(ctx, nil, cancel, "")
		c.queue = make(chan Event, 1)
		c.queueClosed.Store(true)
		close(c.queue)
		releaseClient(c)
		if err := c.Send(Event{Data: "x"}); !errors.Is(err, ErrClientClosed) && !errors.Is(err, context.Canceled) {
			t.Fatalf("Send after release = %v, want ErrClientClosed", err)
		}
	})

	// The handler's teardown sets queueClosed, cancels and closes the queue;
	// a Send that passed the queueClosed check just before sends on the closed
	// channel. Simulated here by closing the queue with the flag still unset.
	t.Run("queued/close races the check", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c := &Client{ctx: ctx, cancel: cancel, queue: make(chan Event, 1)}
		close(c.queue)
		if err := c.Send(Event{Data: "x"}); !errors.Is(err, ErrClientClosed) {
			t.Fatalf("Send on a closed queue = %v, want ErrClientClosed", err)
		}
		c = &Client{ctx: ctx, cancel: cancel, queue: make(chan Event, 1), onSlowClient: func(*Client, Event) ClientPolicy { return ClientPolicyBlock }}
		c.queue <- Event{} // full: the Block path
		close(c.queue)
		if err := c.Send(Event{Data: "x"}); !errors.Is(err, ErrClientClosed) {
			t.Fatalf("blocking Send on a closed queue = %v, want ErrClientClosed", err)
		}
	})
}

// A goroutine that keeps the Client of request A after A's handler returned
// must not reach request B's stream: the Client is not pooled, so B has its own
// and A's stays closed for good (a pooled Client handed to B would deliver A's
// stale Send into B's queue).
func TestStaleClientDoesNotReachNextRequest(t *testing.T) {
	crossed := 0
	for i := 0; i < 1000; i++ {
		ctxA, cancelA := context.WithCancel(context.Background())
		a := acquireClient(ctxA, nil, cancelA, "")
		cancelA()
		releaseClient(a) // A's handler has returned; a goroutine still holds a

		ctxB, cancelB := context.WithCancel(context.Background())
		b := acquireClient(ctxB, nil, cancelB, "")
		b.queue = make(chan Event, 1) // B in queued mode

		err := a.Send(Event{Data: "from A"}) // the stale goroutine
		if err == nil {
			t.Fatalf("round %d: a stale Send returned nil", i)
		}
		select {
		case e := <-b.queue:
			crossed++
			if crossed == 1 {
				t.Logf("B's queue received %q (a == b: %v)", e.Data, a == b)
			}
		default:
		}
		// a stale Close must not close B's stream either
		_ = a.Close()
		if b.state == clientClosed || ctxB.Err() != nil {
			t.Fatalf("round %d: a stale Close reached B", i)
		}
		cancelB()
		releaseClient(b)
	}
	if crossed > 0 {
		t.Errorf("a stale Client's Send reached the next request in %d of 1000 rounds", crossed)
	}
}
