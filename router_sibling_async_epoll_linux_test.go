//go:build linux

package celeris

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

// A route marked Async keeps running off the event loop when a sibling that
// shares its path prefix is registered afterwards, on the real epoll engine:
// while eight requests to the slow route are in flight, a request to a
// third route is answered at once. With the mark lost, the slow handlers hold
// the two workers and the quick request waits for them.
func TestSiblingRegistrationKeepsAsyncEpoll(t *testing.T) {
	const slow = 600 * time.Millisecond
	for _, order := range []string{"async then sibling", "sibling then async"} {
		t.Run(order, func(t *testing.T) {
			// The engine picks the port itself (port 0): it holds the number it
			// is given until its loops listen, so no other server of the
			// runner can take it. A listener picked here and handed to
			// StartWithListener would be closed and its number free until the
			// loops bind again.
			s := New(Config{Addr: "127.0.0.1:0", Engine: Epoll, Workers: 2})
			block := func(c *Context) error {
				time.Sleep(slow)
				return c.NoContent(204)
			}
			quick := func(c *Context) error { return c.NoContent(204) }
			if order == "async then sibling" {
				s.GET("/u/:id/profile", block).Async()
				s.GET("/u/:id/projects", quick)
			} else {
				r := s.GET("/u/:id/profile", block)
				s.GET("/u/:id/projects", quick)
				r.Async()
			}
			s.GET("/quick", quick)

			done := make(chan error, 1)
			go func() { done <- s.Start() }()
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = s.Shutdown(ctx)
			}()
			addr := waitServerStarted(t, s, done, 5*time.Second)

			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
					if resp, err := c.Get("http://" + addr + "/u/1/profile"); err == nil {
						_ = resp.Body.Close()
					}
				})
			}
			time.Sleep(100 * time.Millisecond)
			c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
			var worst time.Duration
			for range 8 {
				start := time.Now()
				resp, err := c.Get("http://" + addr + "/quick")
				if err != nil {
					t.Fatalf("GET /quick: %v", err)
				}
				_ = resp.Body.Close()
				worst = max(worst, time.Since(start))
			}
			wg.Wait()
			if worst > slow/2 {
				t.Errorf("a request to /quick waited %v behind the slow route: the route's Async mark was lost", worst)
			}
		})
	}
}
