package idempotency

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
)

// slowSetStore is a KVStore whose Set takes a while and records when it ends.
type slowSetStore struct {
	KVStore
	delay   time.Duration
	setDone atomic.Bool
}

func (s *slowSetStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	time.Sleep(s.delay)
	err := s.KVStore.Set(ctx, key, value, ttl)
	s.setDone.Store(true)
	return err
}

// TestAfterNextLeaves_ResponseStoredBeforeItLeaves: the handler writes its
// response at once. The middleware runs the handler inside a BufferResponse
// envelope, stores the completed entry and only then flushes, so the stored
// response is complete at the moment the client holds the response headers,
// and a retry replays it instead of running the handler again.
func TestAfterNextLeaves_ResponseStoredBeforeItLeaves(t *testing.T) {
	st := &slowSetStore{KVStore: NewMemoryStore(), delay: 150 * time.Millisecond}
	var calls atomic.Int32

	base := startStdServer(t, func(s *celeris.Server) {
		s.Use(New(Config{Store: st}))
		s.POST("/pay", func(c *celeris.Context) error {
			calls.Add(1)
			return c.String(201, "created")
		})
	})

	post := func() (*http.Response, bool, string) {
		req, err := http.NewRequest("POST", base+"/pay", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Idempotency-Key", "key-1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		stored := st.setDone.Load() // headers in hand, nothing waited for since
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, stored, string(b)
	}

	resp, stored, body := post()
	if resp.StatusCode != 201 || body != "created" {
		t.Fatalf("first: got %d %q, want 201 created", resp.StatusCode, body)
	}
	if !stored {
		t.Fatal("the client holds the response before the store holds the completed entry")
	}

	// Retry at once: it must replay, not conflict and not run the handler.
	resp, _, body = post()
	if resp.StatusCode != 201 || body != "created" {
		t.Fatalf("retry: got %d %q, want the replayed 201 created", resp.StatusCode, body)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("handler ran %d times, want 1", n)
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
