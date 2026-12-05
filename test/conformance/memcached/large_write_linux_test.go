//go:build memcached && linux && largewrite

package memcached_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	celmc "github.com/goceleris/celeris/driver/memcached"
	"github.com/goceleris/celeris/test/internal/largewrite"
)

// TestLargeWrite stores a value of 5, 32, 63 and 65 MiB with set in every row of
// the situation table (test/internal/largewrite): a client opened without
// WithEngine, and WithEngine on a server with each engine, each kind of route,
// before and after Start.
//
// A client on a driver loop (WithEngine in the cases the table names; a client
// without an engine writes on a net.Conn) accepts up to 64 MiB and refuses
// 65 MiB with an error that names the limit and matches ErrQueueFull, sending
// nothing; a client on a net.Conn has no limit. Either way the next command
// works, a refused value is not stored, and an accepted one reads back the same.
//
// The test is behind the largewrite tag, apart from the other conformance runs:
// it moves about 165 MiB through every one of the 33 clients, and it needs a
// memcached started with a larger item limit than its default 1 MiB, for
// example `memcached -I 128m -m 1024`.
func TestLargeWrite(t *testing.T) {
	largewrite.Run(t,
		func(t *testing.T, srv *celeris.Server) *celmc.Client {
			opts := []celmc.Option{celmc.WithDialTimeout(3 * time.Second), celmc.WithTimeout(90 * time.Second)}
			if srv != nil {
				opts = append(opts, celmc.WithEngine(srv))
			}
			c, err := celmc.NewClient(addrFromEnv(t), opts...)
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
		func(t *testing.T, row largewrite.Row, c *celmc.Client) {
			// Without WithEngine the memcached client writes on a net.Conn.
			onLoop := row.EngineLoop()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			for _, n := range largewrite.Sizes {
				key := uniqueKey(t, fmt.Sprintf("lw%d", n>>20))
				payload := largewrite.Payload(n)
				err := c.SetBytes(ctx, key, payload, 0)
				if onLoop && largewrite.OverLimit(n) {
					if cerr := largewrite.CheckOverLimitError(err, celmc.ErrQueueFull); cerr != nil {
						t.Fatalf("%d MiB: %v", n>>20, cerr)
					}
					if _, err := c.GetBytes(ctx, key); !errors.Is(err, celmc.ErrCacheMiss) {
						t.Fatalf("%d MiB: after the refused write GetBytes err = %v, want ErrCacheMiss (nothing stored)", n>>20, err)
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
					if err := c.Delete(ctx, key); err != nil {
						t.Fatalf("%d MiB: Delete: %v", n>>20, err)
					}
				}
				// The client is still good after a write of any size, refused or not.
				small := uniqueKey(t, "small")
				if err := c.Set(ctx, small, "ok", 0); err != nil {
					t.Fatalf("%d MiB: a small set after the write: %v", n>>20, err)
				}
				if v, err := c.Get(ctx, small); err != nil || v != "ok" {
					t.Fatalf("%d MiB: get after the small set = %q, %v", n>>20, v, err)
				}
				_ = c.Delete(ctx, small)
			}
		})
}
