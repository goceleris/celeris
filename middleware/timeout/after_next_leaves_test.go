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

// TestTimeoutCooperativeOverrunAfterWriteIsNotAnswered pins a documented limit
// of cooperative mode. A handler that ignores the context, outlives the
// deadline and writes its response at once is not answered with 503: the
// response is on the wire before the deadline is checked after c.Next, the 503
// can no longer be sent, and the client gets the late 200. The package
// documents the mode as cooperative (handlers must watch Done), and answering
// the case needs the response buffered on the common path, so it is stated
// here rather than changed. If the client gets the 503, the limit is gone:
// update the package documentation and this test (the Preemptive twin above
// already asserts the 503).
func TestTimeoutCooperativeOverrunAfterWriteIsNotAnswered(t *testing.T) {
	base := startAfterNextServer(t, func(s *celeris.Server) {
		s.Use(timeout.New(timeout.Config{Timeout: 100 * time.Millisecond}))
		s.GET("/slow", func(c *celeris.Context) error {
			time.Sleep(300 * time.Millisecond) // ignores the context
			return c.String(200, "late ok")
		})
	})
	code, body := getStatus(t, base+"/slow")
	if code == 503 {
		t.Fatalf("the limit is gone: a cooperative-mode handler that wrote after the deadline was answered %d %q; update the documentation of the limit and this test", code, body)
	}
	if code != 200 || body != "late ok" {
		t.Errorf("cooperative-mode handler that wrote after the deadline: client got %d %q, want its own 200 %q", code, body, "late ok")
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
