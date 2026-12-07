package keyauth

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// TestAfterNextLeaves_SuccessWorkBeforeResponse: the middleware does all of
// its work, the key in the context and the SuccessHandler call, before
// c.Next() and nothing after it, so both are there for a handler that writes
// its response at once.
func TestAfterNextLeaves_SuccessWorkBeforeResponse(t *testing.T) {
	base := startStdServer(t, func(s *celeris.Server) {
		s.Use(New(Config{
			Validator:      func(_ *celeris.Context, key string) (bool, error) { return key == "k-1", nil },
			SuccessHandler: func(c *celeris.Context) { c.SetHeader("x-auth-ok", "yes") },
		}))
		s.GET("/", func(c *celeris.Context) error { return c.String(200, "%s", KeyFromContext(c)) })
	})
	req, err := http.NewRequest("GET", base+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", "k-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "k-1" {
		t.Fatalf("got %d %q, want 200 k-1", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Auth-Ok"); got != "yes" {
		t.Fatalf("SuccessHandler header = %q, want yes", got)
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
