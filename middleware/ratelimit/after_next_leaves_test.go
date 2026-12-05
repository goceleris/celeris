package ratelimit

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// gatedUndoStore is a Store with Undo whose refund waits until the test lets it
// go, standing in for a slow remote backend, so the order of the refund and the
// response does not depend on timing. The wait is bounded so a test that fails
// cannot hang.
type gatedUndoStore struct {
	mu      sync.Mutex
	tokens  int
	release chan struct{} // closed by the test to let Undo finish
	undone  chan struct{} // closed when the first Undo has finished
	once    sync.Once
}

func (s *gatedUndoStore) Allow(string) (bool, int, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens <= 0 {
		return false, 0, time.Now().Add(time.Minute), nil
	}
	s.tokens--
	return true, s.tokens, time.Now().Add(time.Minute), nil
}

func (s *gatedUndoStore) Undo(string) error {
	select {
	case <-s.release:
	case <-time.After(10 * time.Second):
	}
	s.mu.Lock()
	s.tokens++
	s.mu.Unlock()
	s.once.Do(func() { close(s.undone) })
	return nil
}

func (s *gatedUndoStore) refunded() bool {
	select {
	case <-s.undone:
		return true
	default:
		return false
	}
}

// TestAfterNextLeaves_RefundFollowsResponseOnSlowStore pins a documented limit
// (celeris#1546). With SkipSuccessfulRequests the token of a 2xx request is
// refunded after c.Next(), and the handler writes its response at once, so the
// client holds the response before the refund is complete: on a store whose
// Undo is slow, a client that sends its next request on receiving the response
// is answered 429 for a token the first request is about to give back. Holding
// the response around the chain would refuse a StreamWriter to every handler
// behind these options, so the order is stated in Config and here, not changed.
//
// The store holds Undo until the test lets it go, so the order is exact: the
// first response arrives while the refund is blocked, and the next request is
// refused. If the client does not get the response until the refund is done,
// the limit is gone: update the Config documentation and this test.
func TestAfterNextLeaves_RefundFollowsResponseOnSlowStore(t *testing.T) {
	st := &gatedUndoStore{tokens: 1, release: make(chan struct{}), undone: make(chan struct{})}
	var released sync.Once
	release := func() { released.Do(func() { close(st.release) }) }
	t.Cleanup(release)

	base := startStdServer(t, func(s *celeris.Server) {
		s.Use(New(Config{
			Store:                  st,
			Burst:                  1,
			SkipSuccessfulRequests: true,
			KeyFunc:                func(*celeris.Context) string { return "k" },
		}))
		s.GET("/", func(c *celeris.Context) error { return c.String(200, "ok") })
	})
	// One connection per request: the first connection's handler is still in
	// Undo, so a second request on it would wait for the handler to return.
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

	resp, err := client.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("first: got %d, want 200", resp.StatusCode)
	}
	if st.refunded() {
		t.Fatal("the limit is gone: the client got the response only after its token was refunded; update the Config documentation of SkipSuccessfulRequests and this test")
	}

	// The refund is still held: the token is not back, so the next request is
	// refused.
	resp, err = client.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("second request while the refund is pending: got %d, want 429", resp.StatusCode)
	}

	// Once the refund finishes the token is back.
	release()
	select {
	case <-st.undone:
	case <-time.After(10 * time.Second):
		t.Fatal("the refund did not finish after it was released")
	}
	resp, err = client.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("after the refund: got %d, want 200", resp.StatusCode)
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
