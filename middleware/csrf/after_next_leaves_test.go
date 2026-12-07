package csrf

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
	"github.com/goceleris/celeris/middleware/store"
)

// slowSetKV is a store.KV whose Set takes a while and records when it ends.
type slowSetKV struct {
	store.KV
	delay   time.Duration
	setDone atomic.Bool
}

func (s *slowSetKV) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	time.Sleep(s.delay)
	err := s.KV.Set(ctx, key, value, ttl)
	s.setDone.Store(true)
	return err
}

// TestAfterNextLeaves_TokenIssuedBeforeResponse: a handler that writes its
// response at once (as every handler does on the Std engine) must not leave
// the token unissued: the Set-Cookie and Vary headers are on the response and
// the server-side token is in the store at the moment the client holds the
// response headers. All of the middleware's work runs before c.Next().
func TestAfterNextLeaves_TokenIssuedBeforeResponse(t *testing.T) {
	kv := &slowSetKV{KV: store.NewMemoryKV(), delay: 150 * time.Millisecond}

	base := startStdServer(t, func(s *celeris.Server) {
		s.Use(New(Config{Storage: kv}))
		s.GET("/", func(c *celeris.Context) error { return c.String(200, "ok") })
	})

	resp, err := http.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	// Headers are in hand; nothing has been waited for since.
	stored := kv.setDone.Load()
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("got %d %q, want 200 ok", resp.StatusCode, body)
	}
	var token string
	for _, ck := range resp.Cookies() {
		if ck.Name == "_csrf" {
			token = ck.Value
		}
	}
	if token == "" {
		t.Fatal("response carries no _csrf cookie")
	}
	if !stored {
		t.Fatal("the client holds the token cookie before the store holds the token")
	}
	if v := resp.Header.Values("Vary"); !strings.Contains(strings.Join(v, ","), "Cookie") {
		t.Fatalf("Vary = %v, want it to include Cookie", v)
	}
	if got, ok := storeGet(t, kv.KV, storageKey(token)); !ok || got != token {
		t.Fatalf("store holds %q (found=%v), want the issued token", got, ok)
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
