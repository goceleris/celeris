//go:build linux

package memcached

// Add of a key that is already stored is ErrNotStored on every path (celeris#1451). The binary
// protocol answers the ADD with KEY_EXISTS, which the shared binary storage translation maps to
// ErrCASConflict for a command that carries a CAS value; Add and AddBytes used to report that
// too, against their documentation and against the text protocol. The cells are the two
// protocols x the direct path (no engine) and the event-loop path (WithEngine of a server with no
// loop of its own: the driver's standalone loop), against the in-process fakes and, when
// CELERIS_MEMCACHED_ADDR is set, a real server (the CI conformance servers; the PR notes run it
// on memcached 1.6.41). Each cell also checks that a stale CAS token is still ErrCASConflict.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/internal/looptest"
)

func TestAddExistingIsNotStored(t *testing.T) {
	type target struct {
		name  string
		addr  string
		proto Protocol
	}
	targets := []target{
		{"fake/text", startFake(t).Addr(), ProtocolText},
		{"fake/binary", startFakeBinary(t).Addr(), ProtocolBinary},
	}
	if realAddr := strings.TrimSpace(os.Getenv("CELERIS_MEMCACHED_ADDR")); realAddr != "" {
		targets = append(targets,
			target{"real/text", realAddr, ProtocolText},
			target{"real/binary", realAddr, ProtocolBinary})
	}
	for _, tg := range targets {
		for _, mode := range []string{"direct", "loop"} {
			t.Run(fmt.Sprintf("%s/%s", tg.name, mode), func(t *testing.T) {
				opts := []Option{WithProtocol(tg.proto), WithDialTimeout(3 * time.Second), WithTimeout(5 * time.Second)}
				if mode == "loop" {
					opts = append(opts, WithEngine(looptest.Unstarted()))
				}
				cl, err := NewClient(tg.addr, opts...)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = cl.Close() }) // runs after the Delete cleanup below
				ctx := context.Background()

				conn, err := cl.pool.acquire(ctx, -1)
				if err != nil {
					t.Fatal(err)
				}
				if (mode == "loop") == conn.useDirect {
					t.Fatalf("mode %s: a conn with direct=%v is not the path this case is about", mode, conn.useDirect)
				}
				cl.pool.release(conn)

				key := fmt.Sprintf("add1451-%d-%s-%s", time.Now().UnixNano(), strings.ReplaceAll(tg.name, "/", "-"), mode)
				t.Cleanup(func() { _ = cl.Delete(ctx, key) })

				notStored := func(what string, err error) {
					t.Helper()
					if !errors.Is(err, ErrNotStored) {
						t.Errorf("%s of a stored key = %v, want ErrNotStored", what, err)
					}
					if errors.Is(err, ErrCASConflict) {
						t.Errorf("%s of a stored key = %v, which matches ErrCASConflict", what, err)
					}
				}

				if err := cl.Add(ctx, key, "first", time.Minute); err != nil {
					t.Fatalf("Add of a new key: %v", err)
				}
				notStored("Add", cl.Add(ctx, key, "second", time.Minute))
				notStored("AddBytes", cl.AddBytes(ctx, key, []byte("third"), time.Minute))
				if got, err := cl.Get(ctx, key); err != nil || got != "first" {
					t.Errorf("Get after the refused Adds = %q, %v; want first", got, err)
				}

				// A stale CAS token keeps its meaning.
				it, err := cl.Gets(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				ok, err := cl.CAS(ctx, key, "cas", it.CAS+1000000, time.Minute)
				if ok || !errors.Is(err, ErrCASConflict) || errors.Is(err, ErrNotStored) {
					t.Errorf("CAS with a stale token = %v, %v; want false, ErrCASConflict", ok, err)
				}
				if ok, err := cl.CAS(ctx, key, "cas", it.CAS, time.Minute); !ok || err != nil {
					t.Errorf("CAS with the current token = %v, %v; want true, nil", ok, err)
				}
			})
		}
	}
}
