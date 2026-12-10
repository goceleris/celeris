package middleware_test

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/ratelimit"
)

// TestChain_DefaultLimiterOneKeyManyConnections: the default in-memory
// limiter on a real server, 16 keep-alive connections all from one client
// address (one key), 2 s. Upper bound: burst plus the rate over the time to
// the last response received, because every committed timestamp precedes
// the response that carries it. Lower bound: the rate over the window.
func TestChain_DefaultLimiterOneKeyManyConnections(t *testing.T) {
	cleanupCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const (
		conns = 16
		burst = 20
		rps   = 200.0
		win   = 2 * time.Second
	)
	url := liveServer(t, func(s *celeris.Server) {
		s.Use(ratelimit.New(ratelimit.Config{
			RPS:            rps,
			Burst:          burst,
			CleanupContext: cleanupCtx,
			DisableHeaders: true,
		}))
		s.GET("/ok", func(c *celeris.Context) error {
			return c.String(http.StatusOK, "ok")
		})
	})

	tr := &http.Transport{MaxConnsPerHost: conns, MaxIdleConnsPerHost: conns}
	cli := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	var admitted, limited atomic.Int64
	start := time.Now()
	deadline := start.Add(win)
	var wg sync.WaitGroup
	for i := 0; i < conns; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				resp, err := cli.Get(url + "/ok")
				if err != nil {
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				switch resp.StatusCode {
				case http.StatusOK:
					admitted.Add(1)
				case http.StatusTooManyRequests:
					limited.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	tr.CloseIdleConnections()
	span := time.Since(start)

	got := admitted.Load()
	hi := int64(burst+span.Seconds()*rps) + 2
	lo := int64(burst + win.Seconds()*rps - 1 - rps*0.05)
	t.Logf("server: admitted %d, limited %d, span %v, window [%d, %d]", got, limited.Load(), span, lo, hi)
	if got > hi {
		t.Fatalf("admitted %d, upper bound %d", got, hi)
	}
	if got < lo {
		t.Fatalf("admitted %d, lower bound %d", got, lo)
	}
}
