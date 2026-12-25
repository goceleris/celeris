//go:build linux

package singleflight

import (
	"sync/atomic"
	"testing"

	"github.com/goceleris/celeris"
)

// TestWaiterAnswersAsTheLeaderClientWasAnswered pins what a waiter gets when
// the leader's handler wrote a status outside 100 to 999: the leader's client
// gets 500 with the body, and so must the waiter. A status of 0 is a response
// that was written, not a handler that wrote nothing.
func TestWaiterAnswersAsTheLeaderClientWasAnswered(t *testing.T) {
	handlers := []struct {
		name string
		h    celeris.HandlerFunc
		body string
	}{
		{"string-0", func(c *celeris.Context) error { return c.String(0, "x") }, "x"},
		{"string-0-empty", func(c *celeris.Context) error { return c.String(0, "") }, ""},
		{"blob-0", func(c *celeris.Context) error { return c.Blob(0, "", []byte("data")) }, "data"},
		{"nocontent-0", func(c *celeris.Context) error { return c.NoContent(0) }, ""},
		{"string-1000", func(c *celeris.Context) error { return c.String(1000, "y") }, "y"},
	}
	for _, h := range handlers {
		for _, a := range sfArms(t) {
			for _, proto := range []string{"h1", "h2c"} {
				t.Run(h.name+"/"+a.name+"/"+proto, func(t *testing.T) {
					joined := make(chan struct{}, 1)
					prev := testHookWaiterJoined
					testHookWaiterJoined = func() { joined <- struct{}{} }
					t.Cleanup(func() { testHookWaiterJoined = prev })
					leaderIn := make(chan struct{}, 1)
					gate, release := sfGate()

					addr, stop := sfStartServer(t, func() *celeris.Server {
						srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
						srv.GET("/x", func(c *celeris.Context) error {
							leaderIn <- struct{}{}
							<-gate
							return h.h(c)
						}).Use(New()).Async()
						srv.GET("/next", func(c *celeris.Context) error { return c.String(200, "next") })
						return srv
					})
					defer stop()
					defer release()

					leader := sfClient(t, addr, proto)
					waiter := sfClient(t, addr, proto)
					lead := make(chan sfAnswer, 1)
					wait := make(chan sfAnswer, 1)
					go func() { lead <- leader("/x") }()
					sfReceive(t, leaderIn, "the leader never ran")
					go func() { wait <- waiter("/x") }()
					sfReceive(t, joined, "the waiter never joined")
					release()

					l := sfReceive(t, lead, "no answer for the leader")
					w := sfReceive(t, wait, "no answer for the waiter")
					if l.err != nil || l.status != 500 || l.body != h.body {
						t.Errorf("leader: %d %q err=%v, want 500 %q", l.status, l.body, l.err, h.body)
					}
					if w.err != nil || w.status != 500 || w.body != h.body {
						t.Errorf("waiter: %d %q err=%v, want 500 %q", w.status, w.body, w.err, h.body)
					}
					if n := waiter("/next"); n.err != nil || n.status != 200 || n.body != "next" {
						t.Errorf("next request on the waiter's connection: %d %q err=%v", n.status, n.body, n.err)
					}
				})
			}
		}
	}
}

// TestWaiterUnderPreRunsItsOwnChain pins a coalesced request when singleflight
// is pre-routing middleware: the route's handler runs after the pre chain has
// returned, so the leader has no response to copy, and the waiter runs its own.
func TestWaiterUnderPreRunsItsOwnChain(t *testing.T) {
	for _, a := range sfArms(t) {
		for _, proto := range []string{"h1", "h2c"} {
			t.Run(a.name+"/"+proto, func(t *testing.T) {
				joined := make(chan struct{}, 1)
				prev := testHookWaiterJoined
				testHookWaiterJoined = func() { joined <- struct{}{} }
				t.Cleanup(func() { testHookWaiterJoined = prev })
				preIn := make(chan struct{}, 1)
				gate, release := sfGate()
				var runs atomic.Int32

				addr, stop := sfStartServer(t, func() *celeris.Server {
					srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
					srv.Pre(New(), func(c *celeris.Context) error {
						if c.Path() == "/x" {
							select {
							case preIn <- struct{}{}:
							default:
							}
							<-gate
						}
						return nil
					})
					srv.GET("/x", func(c *celeris.Context) error { runs.Add(1); return c.String(201, "handled") }).Async()
					srv.GET("/next", func(c *celeris.Context) error { return c.String(200, "next") })
					return srv
				})
				defer stop()
				defer release()

				leader := sfClient(t, addr, proto)
				waiter := sfClient(t, addr, proto)
				lead := make(chan sfAnswer, 1)
				wait := make(chan sfAnswer, 1)
				go func() { lead <- leader("/x") }()
				sfReceive(t, preIn, "the leader never ran")
				go func() { wait <- waiter("/x") }()
				sfReceive(t, joined, "the waiter never joined")
				release()

				l := sfReceive(t, lead, "no answer for the leader")
				w := sfReceive(t, wait, "no answer for the waiter")
				if l.err != nil || l.status != 201 || l.body != "handled" {
					t.Errorf("leader: %d %q err=%v, want 201 handled", l.status, l.body, l.err)
				}
				if w.err != nil || w.status != 201 || w.body != "handled" {
					t.Fatalf("waiter: %d %q err=%v, want 201 handled", w.status, w.body, w.err)
				}
				if got := runs.Load(); got != 2 {
					t.Errorf("the handler ran %d times for the two requests, want 2", got)
				}
				if n := waiter("/next"); n.err != nil || n.status != 200 || n.body != "next" {
					t.Errorf("next request on the waiter's connection: %d %q err=%v", n.status, n.body, n.err)
				}
			})
		}
	}
}
