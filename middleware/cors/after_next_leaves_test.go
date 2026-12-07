package cors

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// TestAfterNextLeaves_HeadersOnResponse: the middleware sets the CORS response
// headers before c.Next() and does nothing after it, so they are on a response
// the handler writes at once.
func TestAfterNextLeaves_HeadersOnResponse(t *testing.T) {
	base := startStdServer(t, func(s *celeris.Server) {
		s.Use(New(Config{AllowOrigins: []string{"https://app.example"}, ExposeHeaders: []string{"X-Total"}}))
		s.GET("/", func(c *celeris.Context) error { return c.String(200, "ok") })
	})
	req, err := http.NewRequest("GET", base+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://app.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want https://app.example", got)
	}
	if got := resp.Header.Get("Access-Control-Expose-Headers"); got != "X-Total" {
		t.Fatalf("Access-Control-Expose-Headers = %q, want X-Total", got)
	}
	if v := strings.Join(resp.Header.Values("Vary"), ","); !strings.Contains(strings.ToLower(v), "origin") {
		t.Fatalf("Vary = %q, want it to include Origin", v)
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
