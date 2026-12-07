package cache_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/cache"
)

// slowFillStore is a store whose Set takes a while and records when it has
// finished, to tell whether the fill is complete when a client has the response.
type slowFillStore struct {
	*cache.MemoryStore
	delay   time.Duration
	started atomic.Int32
	done    atomic.Int32
}

func (s *slowFillStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	s.started.Add(1)
	time.Sleep(s.delay)
	err := s.MemoryStore.Set(ctx, key, value, ttl)
	s.done.Add(1)
	return err
}

// startAfterNextServer runs a Std-engine server on a loopback listener and
// returns its base URL.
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

// TestCacheFillCompleteWhenClientHasResponse: the cache stores the response
// before it puts it on the wire, so a client that has the MISS response finds
// the entry stored: Set has finished, and the next request is a HIT.
func TestCacheFillCompleteWhenClientHasResponse(t *testing.T) {
	for _, noSF := range []bool{false, true} {
		name := "singleflight"
		if noSF {
			name = "no-singleflight"
		}
		t.Run(name, func(t *testing.T) {
			kv := &slowFillStore{MemoryStore: cache.NewMemoryStore(), delay: 100 * time.Millisecond}
			defer kv.Close()
			var handled atomic.Int32
			base := startAfterNextServer(t, func(s *celeris.Server) {
				s.Use(cache.New(cache.Config{Store: kv, TTL: time.Minute, DisableSingleflight: noSF}))
				s.GET("/v", func(c *celeris.Context) error {
					handled.Add(1)
					return c.String(200, "ok")
				})
			})
			get := func() (*http.Response, int32) {
				resp, err := http.Get(base + "/v")
				if err != nil {
					t.Fatal(err)
				}
				// The headers are in: what is complete now is what the client
				// can rely on.
				doneAtHeaders := kv.done.Load()
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if string(b) != "ok" {
					t.Fatalf("body %q", b)
				}
				return resp, doneAtHeaders
			}
			resp, doneAtHeaders := get()
			if got := resp.Header.Get("X-Cache"); got != "MISS" {
				t.Fatalf("first request: X-Cache %q, want MISS", got)
			}
			if doneAtHeaders != 1 {
				t.Errorf("the client had the response before the store write finished (Set done=%d, want 1)", doneAtHeaders)
			}
			resp, _ = get()
			if got := resp.Header.Get("X-Cache"); got != "HIT" {
				t.Errorf("second request: X-Cache %q, want HIT", got)
			}
			if n := handled.Load(); n != 1 {
				t.Errorf("handler ran %d times, want 1", n)
			}
		})
	}
}
