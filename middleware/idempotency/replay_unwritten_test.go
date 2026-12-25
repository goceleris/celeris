package idempotency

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

// TestReplayOfAHandlerThatWroteNothing pins the replay of a first request whose
// handler returned nil without writing: the server answered it with an empty
// 200, and every retry with the key must be answered the same way, on a
// connection that goes on serving.
func TestReplayOfAHandlerThatWroteNothing(t *testing.T) {
	ran := 0
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	s.POST("/x", func(*celeris.Context) error { ran++; return nil }).Use(New())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })

	client := &http.Client{Timeout: 5 * time.Second}
	for i := range 3 {
		req, err := http.NewRequest("POST", "http://"+ln.Addr().String()+"/x", strings.NewReader("b"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Idempotency-Key", "key-1")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || len(body) != 0 {
			t.Fatalf("request %d: status %d body %q err %v, want an empty 200", i+1, resp.StatusCode, body, err)
		}
	}
	if ran != 1 {
		t.Fatalf("the handler ran %d times, want 1 (the retries are replays)", ran)
	}
}
