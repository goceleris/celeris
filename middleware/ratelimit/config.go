package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/goceleris/celeris"
)

// Store defines the interface for pluggable rate limit storage backends
// (e.g., Redis). The store handles its own rate/burst logic; Config.RPS
// and Config.Burst are ignored when Store is set.
type Store interface {
	// Allow checks if the request identified by key is allowed.
	// Returns whether the request is allowed, the remaining token count,
	// and the time at which the bucket resets.
	Allow(key string) (allowed bool, remaining int, resetAt time.Time, err error)
}

// StoreUndo is an optional interface that Store implementations may
// satisfy to support token refunds. Used by SkipFailedRequests and
// SkipSuccessfulRequests.
type StoreUndo interface {
	Undo(key string) error
}

// Config defines the rate limit middleware configuration.
type Config struct {
	// Skip defines a function to skip this middleware for certain requests.
	Skip func(c *celeris.Context) bool

	// Store, when set, replaces the built-in sharded limiter with an
	// external storage backend (e.g., Redis). The store is responsible
	// for its own rate and burst logic; RPS, Burst, Shards, and
	// CleanupInterval are ignored.
	Store Store

	// RPS is the refill rate in requests per second per key. Default: 10.
	//
	// When neither SkipFailedRequests nor SkipSuccessfulRequests is set, the
	// default token bucket admits at most Burst + RPS*t requests per key in
	// any interval of length t, and at Burst 1 consecutive requests are at
	// least 1/RPS apart. With either set, a refund gives capacity back that
	// later requests can use, and no bound holds.
	RPS float64

	// Burst is the maximum tokens (burst capacity). Default: 20.
	Burst int

	// Rate is a human-readable rate string (e.g., "100-M" for 100 per minute).
	// Supported units: S (second), M (minute), H (hour), D (day).
	// Takes precedence over RPS/Burst when set. If Burst is also set
	// explicitly, the user's Burst is preserved (Rate only overrides RPS).
	Rate string

	// RateFunc, when set, is called per-request to determine the rate.
	// Returns a rate string in the same format as Rate (e.g., "100-M").
	// Falls back to the static Rate/RPS/Burst when it returns an empty string.
	// Parsed via ParseRate.
	RateFunc func(c *celeris.Context) (rate string, err error)

	// KeyFunc extracts the rate limit key from the request. Default:
	// c.ClientIP(). Without [celeris.Config].TrustedProxies, ClientIP()
	// is the connection's peer address and ignores X-Forwarded-For and
	// X-Real-Ip, so behind a reverse proxy every client shares the proxy's
	// bucket. To key on the real client, configure TrustedProxies or install
	// the proxy middleware (Server.Pre(proxy.New(...))) so ClientIP() reads
	// the forwarding headers only from trusted hops, and verify the chain
	// before relying on the default.
	KeyFunc func(c *celeris.Context) string

	// SkipPaths lists paths to skip (exact match).
	SkipPaths []string

	// Shards is the number of lock shards. Default: runtime.NumCPU().
	// Rounded up to the next power of 2.
	Shards int

	// CleanupInterval is how often expired buckets are cleaned. Default: 1 minute.
	CleanupInterval time.Duration

	// CleanupContext, if set, controls cleanup goroutine lifetime.
	// When the context is cancelled, the cleanup goroutine stops.
	// If nil, cleanup runs until the process exits.
	CleanupContext context.Context

	// DisableHeaders disables X-RateLimit-* response headers.
	DisableHeaders bool

	// SlidingWindow, when true, uses a sliding window counter instead
	// of the default token bucket algorithm. The sliding window tracks
	// the previous and current window counts, weighted by the elapsed
	// fraction of the current window. This provides smoother rate limiting
	// near window boundaries.
	//
	// The sliding window admits the configured limit (Burst) per window of
	// Burst/RPS seconds under steady demand. Being an approximation from two
	// counters, it admits at most twice the limit in any window-long interval
	// per key, and it does not guarantee a minimum spacing between two
	// requests. With SkipFailedRequests or SkipSuccessfulRequests set, a
	// refund returns the request to the window that counted it while that
	// window is current or previous, so kept requests per fixed window never
	// exceed the limit and the twice-the-limit bound still holds; a refund for
	// an older window is dropped.
	SlidingWindow bool

	// SkipFailedRequests, when true, refunds the token for requests
	// whose downstream handler returns a status >= 400, or panics. The
	// token is refunded after c.Next() completes, which can be after the
	// response has been sent: with a store whose Undo is slow, a client that
	// retries at once can still be refused. See the test
	// TestAfterNextLeaves_RefundFollowsResponseOnSlowStore (celeris#1546).
	SkipFailedRequests bool

	// SkipSuccessfulRequests, when true, refunds the token for requests
	// whose downstream handler returns a status < 400. The token is
	// refunded after c.Next() completes, which can be after the response has
	// been sent: with a store whose Undo is slow, a client that retries at
	// once can still be refused. See the test
	// TestAfterNextLeaves_RefundFollowsResponseOnSlowStore (celeris#1546).
	SkipSuccessfulRequests bool

	// ErrorHandler is called when a request is rate-limited. The err
	// argument is the sentinel [ErrTooManyRequests] so callers can
	// distinguish the cause from other middleware errors via
	// errors.Is. If nil, the middleware returns [ErrTooManyRequests]
	// (429 Too Many Requests).
	ErrorHandler func(c *celeris.Context, err error) error

	// MaxDynamicLimiters caps the number of distinct rate strings cached
	// when RateFunc is used. When exceeded, new rate strings are rejected
	// with an error. Default: 1024.
	MaxDynamicLimiters int
}

var defaultConfig = Config{
	RPS:             10,
	Burst:           20,
	Shards:          runtime.NumCPU(),
	CleanupInterval: time.Minute,
}

func applyDefaults(cfg Config) Config {
	if cfg.Rate != "" {
		rps, burst, err := ParseRate(cfg.Rate)
		if err != nil {
			panic(fmt.Sprintf("ratelimit: invalid Rate: %v", err))
		}
		cfg.RPS = rps
		// Only override Burst if the user did not set it explicitly (issue #10).
		if cfg.Burst <= 0 {
			cfg.Burst = burst
		}
	}
	if cfg.RPS <= 0 {
		cfg.RPS = defaultConfig.RPS
	}
	if cfg.Burst <= 0 {
		cfg.Burst = defaultConfig.Burst
	}
	if cfg.KeyFunc == nil {
		cfg.KeyFunc = func(c *celeris.Context) string {
			return c.ClientIP()
		}
	}
	if cfg.Shards <= 0 {
		cfg.Shards = defaultConfig.Shards
	}
	if cfg.CleanupInterval <= 0 {
		cfg.CleanupInterval = defaultConfig.CleanupInterval
	}
	if cfg.MaxDynamicLimiters <= 0 {
		cfg.MaxDynamicLimiters = 1024
	}
	return cfg
}

// ValidateConfig checks the configuration for errors without panicking.
// Returns nil if the configuration is valid. Users loading config from
// files or untrusted sources can call this before New() to check their
// config safely.
func ValidateConfig(cfg Config) error {
	var errs []error

	if cfg.Rate != "" {
		if _, _, err := ParseRate(cfg.Rate); err != nil {
			errs = append(errs, fmt.Errorf("rate: %w", err))
		}
	}
	if cfg.Rate == "" && cfg.RPS < 0 {
		errs = append(errs, fmt.Errorf("rps must be non-negative, got %g", cfg.RPS))
	}
	if cfg.Rate == "" && !math.IsInf(cfg.RPS, 0) && math.IsNaN(cfg.RPS) {
		errs = append(errs, errors.New("rps must not be NaN"))
	}
	if cfg.Burst < 0 {
		errs = append(errs, fmt.Errorf("burst must be non-negative, got %d", cfg.Burst))
	}
	if cfg.Shards < 0 {
		errs = append(errs, fmt.Errorf("shards must be non-negative, got %d", cfg.Shards))
	}
	if cfg.CleanupInterval < 0 {
		errs = append(errs, fmt.Errorf("cleanupInterval must be non-negative, got %v", cfg.CleanupInterval))
	}
	if cfg.MaxDynamicLimiters < 0 {
		errs = append(errs, fmt.Errorf("maxDynamicLimiters must be non-negative, got %d", cfg.MaxDynamicLimiters))
	}
	return errors.Join(errs...)
}

// ParseRate parses a human-readable rate string into RPS and burst values.
// Format: "<count>-<unit>" where unit is S (second), M (minute), H (hour), D (day).
// Examples: "100-M" (100 per minute), "1000-H" (1000 per hour), "5-S" (5 per second).
// The burst is set equal to the count.
func ParseRate(s string) (rps float64, burst int, err error) {
	s = strings.TrimSpace(s)
	idx := strings.LastIndexByte(s, '-')
	if idx < 1 || idx >= len(s)-1 {
		return 0, 0, fmt.Errorf("ratelimit: invalid Rate format (use <count>-<unit>, e.g. \"100-M\"): %s", s)
	}
	countStr := strings.TrimSpace(s[:idx])
	unit := strings.ToUpper(strings.TrimSpace(s[idx+1:]))

	count, parseErr := strconv.ParseFloat(countStr, 64)
	if parseErr != nil || count <= 0 {
		return 0, 0, fmt.Errorf("ratelimit: invalid Rate count: %s", s)
	}

	var seconds float64
	switch unit {
	case "S":
		seconds = 1
	case "M":
		seconds = 60
	case "H":
		seconds = 3600
	case "D":
		seconds = 86400
	default:
		return 0, 0, fmt.Errorf("ratelimit: invalid Rate unit (use S, M, H, or D): %s", s)
	}

	return count / seconds, int(count), nil
}
