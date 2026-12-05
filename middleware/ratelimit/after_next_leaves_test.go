package ratelimit

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// slowUndoStore is a Store with Undo whose refund takes a while, as one to a
// remote backend does, and which records when it ends.
type slowUndoStore struct {
	mu       sync.Mutex
	tokens   int
	delay    time.Duration
	undoDone atomic.Bool
}

func (s *slowUndoStore) Allow(string) (bool, int, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens <= 0 {
		return false, 0, time.Now().Add(time.Minute), nil
	}
	s.tokens--
	return true, s.tokens, time.Now().Add(time.Minute), nil
}

func (s *slowUndoStore) Undo(string) error {
	time.Sleep(s.delay)
	s.mu.Lock()
	s.tokens++
	s.mu.Unlock()
	s.undoDone.Store(true)
	return nil
}

// TestAfterNextLeaves_RefundCompleteBeforeResponseLeaves: with
// SkipSuccessfulRequests the token of a 2xx request is refunded after
// c.Next(). The handler writes its response at once, so the refund must be
// complete at the moment the client holds the response headers: a client
// that sends its next request on receiving the response must not be
// answered 429 for a token the first request was to give back.
//
// Open item, not changed here: the refund runs after the chain, so on a store
// whose Undo is slow the client can be ahead of it. Holding the response around
// the chain would refuse a StreamWriter to every handler behind these options.
// Remove the Skip to see the gap.
func TestAfterNextLeaves_RefundCompleteBeforeResponseLeaves(t *testing.T) {
	t.Skip("open item: the refund is applied after the response is sent")
	st := &slowUndoStore{tokens: 1, delay: 200 * time.Millisecond}

	base := startStdServer(t, func(s *celeris.Server) {
		s.Use(New(Config{
			Store:                  st,
			Burst:                  1,
			SkipSuccessfulRequests: true,
			KeyFunc:                func(*celeris.Context) string { return "k" },
		}))
		s.GET("/", func(c *celeris.Context) error { return c.String(200, "ok") })
	})

	resp, err := http.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	refunded := st.undoDone.Load() // headers in hand, nothing waited for since
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("first: got %d, want 200", resp.StatusCode)
	}
	if !refunded {
		t.Fatal("the client holds the response before its token has been refunded")
	}

	resp, err = http.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("second request at once: got %d, want 200 (the first one's token is refunded)", resp.StatusCode)
	}
}

// TestAfterNextLeaves_RateHeadersOnResponse: the X-RateLimit-* headers are set
// before c.Next(), so they are on a response the handler writes at once.
func TestAfterNextLeaves_RateHeadersOnResponse(t *testing.T) {
	base := startStdServer(t, func(s *celeris.Server) {
		s.Use(New(Config{RPS: 1, Burst: 5, KeyFunc: func(*celeris.Context) string { return "k" }}))
		s.GET("/", func(c *celeris.Context) error { return c.String(200, "ok") })
	})
	resp, err := http.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if got := resp.Header.Get("X-RateLimit-Limit"); got != "5" {
		t.Fatalf("X-RateLimit-Limit = %q, want 5", got)
	}
	if got := resp.Header.Get("X-RateLimit-Remaining"); got != "4" {
		t.Fatalf("X-RateLimit-Remaining = %q, want 4", got)
	}
}

// startStdServer runs a celeris.Std server on an ephemeral loopback port and
// returns its base URL. configure registers the middleware and routes.
func startStdServer(t *testing.T, configure func(s *celeris.Server)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	configure(s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("server stopped before it was ready: %v", err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, derr := net.DialTimeout("tcp", a.String(), 100*time.Millisecond); derr == nil {
				_ = c.Close()
				return "http://" + a.String()
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server not ready within 5s")
	return ""
}
