package etag_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/etag"
)

func startAfterNextServer(t *testing.T, setup func(s *celeris.Server)) string {
	t.Helper()
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	setup(s)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop within 10s")
		}
	})
	return "http://" + ln.Addr().String()
}

// TestETagOnResponseOfHandlerThatWritesAtOnce: the tag is computed from the
// buffered response and set before it is sent, so the client has it in the
// headers of the response a handler wrote with c.String, and a request that
// presents it gets a 304.
func TestETagOnResponseOfHandlerThatWritesAtOnce(t *testing.T) {
	base := startAfterNextServer(t, func(s *celeris.Server) {
		s.Use(etag.New())
		s.GET("/v", func(c *celeris.Context) error { return c.String(200, "ok") })
	})
	resp, err := http.Get(base + "/v")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	tag := resp.Header.Get("Etag")
	if resp.StatusCode != 200 || string(b) != "ok" {
		t.Fatalf("status %d body %q", resp.StatusCode, b)
	}
	if tag == "" {
		t.Fatal("the response left without an ETag")
	}
	req, _ := http.NewRequest("GET", base+"/v", nil)
	req.Header.Set("If-None-Match", tag)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 304 {
		t.Errorf("If-None-Match %s: status %d, want 304", tag, resp.StatusCode)
	}
	if got := resp.Header.Get("Etag"); got != tag {
		t.Errorf("304 ETag %q, want %q", got, tag)
	}
}
