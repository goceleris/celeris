package sse

import (
	"context"
	"errors"
	"testing"
)

// A Client is pooled, and Send documents that it must not be called after the
// handler returned. A goroutine that does call it anyway (std cannot keep a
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
