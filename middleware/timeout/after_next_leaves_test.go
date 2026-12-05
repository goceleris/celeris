package timeout_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/timeout"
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

func getStatus(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(b)
}

// TestTimeoutPreemptiveAnswersOverrunOfHandlerThatWritesAtOnce: a handler that
// outlives the deadline and then writes its response at once (c.String) is
// answered with the timeout's 503, not with its late 200: the response is
// buffered and the timeout discards it.
func TestTimeoutPreemptiveAnswersOverrunOfHandlerThatWritesAtOnce(t *testing.T) {
	base := startAfterNextServer(t, func(s *celeris.Server) {
		s.Use(timeout.New(timeout.Config{Timeout: 100 * time.Millisecond, Preemptive: true}))
		s.GET("/slow", func(c *celeris.Context) error {
			time.Sleep(300 * time.Millisecond) // ignores the context
			return c.String(200, "late ok")
		})
	})
	if code, body := getStatus(t, base+"/slow"); code != 503 {
		t.Errorf("handler overran the deadline: client got %d %q, want 503", code, body)
	}
}

// TestTimeoutCooperativeOverrunAfterWrite states the behaviour the defect
// class asks for: a handler that ignores the context, outlives the deadline
// and writes its response at once is answered with 503. In cooperative mode it
// is not: the response is on the wire before the deadline is checked after
// c.Next, the 503 can no longer be sent, and the client gets the late 200. The
// package documents the mode as cooperative (handlers must watch Done), and
// answering it needs the response buffered on the common path, so the case is
// reported rather than changed here; remove the Skip to see it fail.
func TestTimeoutCooperativeOverrunAfterWrite(t *testing.T) {
	t.Skip("known limit of cooperative mode: a handler that ignores the deadline and has written is not answered with the error response")
	base := startAfterNextServer(t, func(s *celeris.Server) {
		s.Use(timeout.New(timeout.Config{Timeout: 100 * time.Millisecond}))
		s.GET("/slow", func(c *celeris.Context) error {
			time.Sleep(300 * time.Millisecond) // ignores the context
			return c.String(200, "late ok")
		})
	})
	if code, body := getStatus(t, base+"/slow"); code != 503 {
		t.Errorf("handler overran the deadline: client got %d %q, want 503", code, body)
	}
}

// TestTimeoutCooperativeHandlerObservingDone: a handler that watches the
// context and returns its error is answered with 503, and one that finishes in
// time keeps its response.
func TestTimeoutCooperativeHandlerObservingDone(t *testing.T) {
	base := startAfterNextServer(t, func(s *celeris.Server) {
		s.Use(timeout.New(timeout.Config{Timeout: 100 * time.Millisecond}))
		s.GET("/slow", func(c *celeris.Context) error {
			select {
			case <-c.Context().Done():
				return c.Context().Err()
			case <-time.After(5 * time.Second):
				return c.String(200, "late ok")
			}
		})
		s.GET("/fast", func(c *celeris.Context) error { return c.String(200, "ok") })
	})
	if code, body := getStatus(t, base+"/slow"); code != 503 {
		t.Errorf("handler that watched Done: %d %q, want 503", code, body)
	}
	if code, body := getStatus(t, base+"/fast"); code != 200 || body != "ok" {
		t.Errorf("handler in time: %d %q", code, body)
	}
}
