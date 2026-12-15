//go:build redis && linux && largewrite

package redis_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	celredis "github.com/goceleris/celeris/driver/redis"
	"github.com/goceleris/celeris/test/internal/largewrite"
)

// TestLargeWrite writes a value of 5, 32, 63 and 65 MiB with SET in every row
// of the situation table (test/internal/largewrite): a client opened without
// WithEngine, and WithEngine on a server with each engine, each kind of route,
// before and after Start.
//
// A client on a driver loop accepts up to 64 MiB (a value of 63 MiB and its
// framing fit) and refuses 65 MiB with an error that names the limit and
// matches ErrQueueFull, sending nothing; a client on a net.Conn has no limit.
// Either way the next command works, a refused value is not stored, and an
// accepted one reads back the same.
//
// The test is behind the largewrite tag, apart from the other conformance runs:
// it moves about 165 MiB through every one of the 33 clients. It needs a Redis
// that takes 65 MiB bulks (the default takes 512 MiB).
func TestLargeWrite(t *testing.T) {
	largewrite.Run(t,
		func(t *testing.T, srv *celeris.Server) *celredis.Client {
			opts := append(clientOpts(), celredis.WithReadTimeout(90*time.Second), celredis.WithWriteTimeout(90*time.Second))
			if srv != nil {
				opts = append(opts, celredis.WithEngine(srv))
			}
			c, err := celredis.NewClient(addrFromEnv(t), opts...)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			t.Cleanup(func() { _ = c.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := c.Ping(ctx); err != nil {
				t.Fatalf("Ping: %v", err)
			}
			return c
		},
		func(t *testing.T, row largewrite.Row, c *celredis.Client) {
			// Without WithEngine the Redis client is on the driver's own loop.
			onLoop := row.Standalone || row.EngineLoop()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			for _, n := range largewrite.Sizes {
				key := uniqueKey(t, fmt.Sprintf("lw%d", n>>20))
				payload := largewrite.Payload(n)
				err := c.SetBytes(ctx, key, payload, 0)
				if onLoop && largewrite.OverLimit(n) {
					if cerr := largewrite.CheckOverLimitError(err, celredis.ErrQueueFull); cerr != nil {
						t.Fatalf("%d MiB: %v", n>>20, cerr)
					}
					if exists, err := c.DoInt(ctx, "EXISTS", key); err != nil || exists != 0 {
						t.Fatalf("%d MiB: after the refused write EXISTS = %d, %v; want 0 (nothing stored)", n>>20, exists, err)
					}
				} else {
					if err != nil {
						t.Fatalf("%d MiB: SetBytes: %v", n>>20, err)
					}
					got, err := c.GetBytes(ctx, key)
					if err != nil {
						t.Fatalf("%d MiB: GetBytes: %v", n>>20, err)
					}
					if !bytes.Equal(got, payload) {
						t.Fatalf("%d MiB: GetBytes returned %d bytes that differ from the %d written", n>>20, len(got), n)
					}
					if _, err := c.Del(ctx, key); err != nil {
						t.Fatalf("%d MiB: Del: %v", n>>20, err)
					}
				}
				// The client is still good after a write of any size, refused or not.
				if err := c.Ping(ctx); err != nil {
					t.Fatalf("%d MiB: Ping after the write: %v", n>>20, err)
				}
				small := uniqueKey(t, "small")
				if err := c.Set(ctx, small, "ok", 0); err != nil {
					t.Fatalf("%d MiB: a small SET after the write: %v", n>>20, err)
				}
				if v, err := c.Get(ctx, small); err != nil || v != "ok" {
					t.Fatalf("%d MiB: GET after the small SET = %q, %v", n>>20, v, err)
				}
				_, _ = c.Del(ctx, small)
			}
		})
}
