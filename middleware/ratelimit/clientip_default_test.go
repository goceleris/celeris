package ratelimit

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/goceleris/celeris/celeristest"

	"github.com/goceleris/celeris/middleware/internal/testutil"
)

// TestDefaultKeyIgnoresForwardingHeaders pins that the default key is the
// connection's peer address when no trusted proxies are configured: a client
// that writes a different X-Forwarded-For or X-Real-Ip on every request
// stays in one bucket.
func TestDefaultKeyIgnoresForwardingHeaders(t *testing.T) {
	const requests = 20
	tests := []struct {
		name   string
		header func(i int) celeristest.Option
	}{
		{"x-forwarded-for", func(i int) celeristest.Option {
			return celeristest.WithHeader("x-forwarded-for", fmt.Sprintf("198.51.100.%d", i+1))
		}},
		{"x-real-ip", func(i int) celeristest.Option {
			return celeristest.WithHeader("x-real-ip", fmt.Sprintf("198.51.100.%d", i+1))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			mw := New(Config{RPS: 0.001, Burst: 1, CleanupInterval: time.Hour, CleanupContext: ctx})

			passed := 0
			for i := range requests {
				_, err := testutil.RunMiddleware(t, mw,
					celeristest.WithRemoteAddr("203.0.113.9:4000"),
					tt.header(i),
				)
				if err == nil {
					passed++
				}
			}
			if passed != 1 {
				t.Fatalf("burst-1 limiter passed %d of %d requests from one peer, want 1", passed, requests)
			}
		})
	}
}

// TestDefaultKeyIsPeerHostWithoutPort pins that two connections from the same
// peer host on different source ports share one bucket.
func TestDefaultKeyIsPeerHostWithoutPort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mw := New(Config{RPS: 0.001, Burst: 1, CleanupInterval: time.Hour, CleanupContext: ctx})

	_, err := testutil.RunMiddleware(t, mw, celeristest.WithRemoteAddr("203.0.113.9:4000"))
	testutil.AssertNoError(t, err)
	_, err = testutil.RunMiddleware(t, mw, celeristest.WithRemoteAddr("203.0.113.9:4001"))
	testutil.AssertHTTPError(t, err, 429)
	_, err = testutil.RunMiddleware(t, mw, celeristest.WithRemoteAddr("203.0.113.10:4000"))
	testutil.AssertNoError(t, err)
}

// TestDefaultKeyWithTrustedProxies pins both directions when trusted proxies
// are configured: forwarding headers choose the key only when the peer is a
// trusted proxy.
func TestDefaultKeyWithTrustedProxies(t *testing.T) {
	const requests = 20
	run := func(t *testing.T, remote string) (passed int) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		mw := New(Config{RPS: 0.001, Burst: 1, CleanupInterval: time.Hour, CleanupContext: ctx})
		for i := range requests {
			_, err := testutil.RunMiddleware(t, mw,
				celeristest.WithTrustedProxies("10.0.0.0/8"),
				celeristest.WithRemoteAddr(remote),
				celeristest.WithHeader("x-forwarded-for", fmt.Sprintf("198.51.100.%d", i+1)),
			)
			if err == nil {
				passed++
			}
		}
		return passed
	}

	t.Run("untrusted peer", func(t *testing.T) {
		if got := run(t, "203.0.113.9:4000"); got != 1 {
			t.Fatalf("burst-1 limiter passed %d of %d requests from one untrusted peer, want 1", got, requests)
		}
	})
	t.Run("trusted peer", func(t *testing.T) {
		if got := run(t, "10.0.0.2:4000"); got != requests {
			t.Fatalf("burst-1 limiter passed %d of %d requests with distinct forwarded clients, want %d", got, requests, requests)
		}
	})
}
