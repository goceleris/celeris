package bodylimit_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/bodylimit"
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

// TestBodyLimitDecidesBeforeHandler: the limit is checked before c.Next, so a
// too-large body gets the 413 and the handler, whose response would leave at
// once, is not run; a body within the limit reaches it.
func TestBodyLimitDecidesBeforeHandler(t *testing.T) {
	var ran atomic.Int32
	base := startAfterNextServer(t, func(s *celeris.Server) {
		s.Use(bodylimit.New(bodylimit.Config{MaxBytes: 16}))
		s.POST("/v", func(c *celeris.Context) error {
			ran.Add(1)
			return c.String(200, "ok")
		})
	})
	post := func(body string) (int, string) {
		resp, err := http.Post(base+"/v", "text/plain", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b)
	}
	if code, _ := post(strings.Repeat("x", 64)); code != 413 {
		t.Errorf("oversized body: status %d, want 413", code)
	}
	if n := ran.Load(); n != 0 {
		t.Errorf("handler ran %d times for a body over the limit", n)
	}
	if code, body := post("small"); code != 200 || body != "ok" {
		t.Errorf("small body: %d %q", code, body)
	}
	if n := ran.Load(); n != 1 {
		t.Errorf("handler ran %d times, want 1", n)
	}
}
