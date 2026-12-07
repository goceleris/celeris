package logger

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// lockedBuf is a bytes.Buffer the logger goroutine and the test can share.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startStdLeaves starts a Std-engine server on a loopback listener and
// returns its base URL.
func startStdLeaves(t *testing.T, setup func(s *celeris.Server)) string {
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

func getLeaves(t *testing.T, cl *http.Client, url string) (*http.Response, string) {
	t.Helper()
	var resp *http.Response
	var err error
	for deadline := time.Now().Add(5 * time.Second); ; {
		resp, err = cl.Get(url)
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

// TestLoggerRecordsAResponseThatHasAlreadyLeft: on the Std engine the response
// is on the wire as soon as the handler writes it. The logger reads the status
// and the byte count after Next, so a log line for such a response must still
// carry the handler's status, the bytes it wrote and (CaptureResponseBody) its
// body. The Done hook sees the same status, and a request that follows on the
// same connection finds the first one logged.
func TestLoggerRecordsAResponseThatHasAlreadyLeft(t *testing.T) {
	out := &lockedBuf{}
	log := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var doneStatus sync.Map
	mw := New(Config{
		Output:              log,
		CaptureResponseBody: true,
		Done: func(c *celeris.Context, _ time.Duration, status int) {
			doneStatus.Store(c.Path(), status)
		},
	})
	base := startStdLeaves(t, func(s *celeris.Server) {
		s.Use(mw)
		s.GET("/ok", func(c *celeris.Context) error { return c.String(201, "ok") })
		s.GET("/after", func(c *celeris.Context) error { return c.String(200, "after") })
	})

	// One connection, so the second request starts only once the first
	// handler chain has returned.
	cl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxConnsPerHost: 1}}
	resp, body := getLeaves(t, cl, base+"/ok")
	if resp.StatusCode != 201 || body != "ok" {
		t.Fatalf("GET /ok = %d %q, want 201 \"ok\"", resp.StatusCode, body)
	}
	if _, body := getLeaves(t, cl, base+"/after"); body != "after" {
		t.Fatalf("GET /after body = %q", body)
	}

	line := ""
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, "path=/ok") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no log line for /ok before the next request on the same connection finished; log:\n%s", out.String())
	}
	for _, want := range []string{"status=201", "bytes=2", "response_body=ok", "method=GET"} {
		if !strings.Contains(line, want) {
			t.Errorf("log line %q lacks %q", line, want)
		}
	}
	if v, ok := doneStatus.Load("/ok"); !ok || v.(int) != 201 {
		t.Errorf("Done status for /ok = %v (stored %v), want 201", v, ok)
	}
}
