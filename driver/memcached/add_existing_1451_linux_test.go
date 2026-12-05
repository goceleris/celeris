//go:build linux

package memcached

// Add of a key that is already stored, and Replace, Append and Prepend of a key that is not, are
// ErrNotStored on every path (celeris#1451). The binary protocol answers an ADD of a stored key with
// KEY_EXISTS and a REPLACE of a missing key with KEY_NOT_FOUND; the shared binary storage translation
// mapped the first to ErrCASConflict (the meaning for a command that carries a CAS value) and the
// second to ErrCacheMiss, against the documentation and the text protocol. The cells are the two
// protocols x the direct path (no engine) and the event-loop path (WithEngine of a server with no
// loop of its own: the driver's standalone loop), against the in-process fakes and, when
// CELERIS_MEMCACHED_ADDR is set, a real server (the CI conformance servers; the PR notes run it on
// memcached 1.6.41). Each cell also checks that a stale CAS token is still ErrCASConflict, and that
// the commands documented as ErrCacheMiss for a missing key keep it.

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

type notStoredTarget struct {
	name  string
	addr  string
	proto Protocol
}

// notStoredCells runs fn once per cell: the fakes (and a real server when CELERIS_MEMCACHED_ADDR is set)
// x the protocol x the direct path and the event-loop path. fn gets an open Client and a key prefix
// that is unique to the cell.
func notStoredCells(t *testing.T, fn func(t *testing.T, cl *Client, prefix string)) {
	t.Helper()
	targets := []notStoredTarget{
		{"fake/text", startFake(t).Addr(), ProtocolText},
		{"fake/binary", startFakeBinary(t).Addr(), ProtocolBinary},
	}
	if realAddr := strings.TrimSpace(os.Getenv("CELERIS_MEMCACHED_ADDR")); realAddr != "" {
		targets = append(targets,
			notStoredTarget{"real/text", realAddr, ProtocolText},
			notStoredTarget{"real/binary", realAddr, ProtocolBinary})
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
				t.Cleanup(func() { _ = cl.Close() })
				conn, err := cl.pool.acquire(context.Background(), -1)
				if err != nil {
					t.Fatal(err)
				}
				if (mode == "loop") == conn.useDirect {
					t.Fatalf("mode %s: a conn with direct=%v is not the path this case is about", mode, conn.useDirect)
				}
				cl.pool.release(conn)
				fn(t, cl, fmt.Sprintf("ns1451-%d-%s-%s", time.Now().UnixNano(), strings.ReplaceAll(tg.name, "/", "-"), mode))
			})
		}
	}
}

// Replace, Append and Prepend of a key that is not stored are ErrNotStored, as their documentation and
// the text protocol say. The binary protocol answers a REPLACE of a missing key with KEY_NOT_FOUND,
// which used to be reported as ErrCacheMiss. The commands whose documentation says ErrCacheMiss for a
// missing key keep it.
func TestMissingKeyErrors(t *testing.T) {
	notStoredCells(t, func(t *testing.T, cl *Client, prefix string) {
		ctx := context.Background()
		key := func(n string) string { return prefix + "-" + n }
		t.Cleanup(func() {
			for _, n := range []string{"rep", "repb", "app", "pre", "get", "ctr", "ok"} {
				_ = cl.Delete(ctx, key(n))
			}
		})
		want := func(what string, err, is, not error) {
			t.Helper()
			if !errors.Is(err, is) {
				t.Errorf("%s of a missing key = %v, want %v", what, err, is)
			}
			if errors.Is(err, not) {
				t.Errorf("%s of a missing key = %v, which matches %v", what, err, not)
			}
		}
		want("Replace", cl.Replace(ctx, key("rep"), "x", time.Minute), ErrNotStored, ErrCacheMiss)
		want("ReplaceBytes", cl.ReplaceBytes(ctx, key("repb"), []byte("x"), time.Minute), ErrNotStored, ErrCacheMiss)
		want("Append", cl.Append(ctx, key("app"), "x"), ErrNotStored, ErrCacheMiss)
		want("Prepend", cl.Prepend(ctx, key("pre"), "x"), ErrNotStored, ErrCacheMiss)
		// Nothing was stored by them.
		for _, n := range []string{"rep", "repb", "app", "pre"} {
			if _, err := cl.Get(ctx, key(n)); !errors.Is(err, ErrCacheMiss) {
				t.Errorf("Get(%s) after the refused store = %v, want ErrCacheMiss", n, err)
			}
		}

		// ErrCacheMiss stays for the commands whose documentation says so.
		_, gerr := cl.Get(ctx, key("get"))
		want("Get", gerr, ErrCacheMiss, ErrNotStored)
		_, gerr = cl.GetBytes(ctx, key("get"))
		want("GetBytes", gerr, ErrCacheMiss, ErrNotStored)
		_, gerr = cl.Gets(ctx, key("get"))
		want("Gets", gerr, ErrCacheMiss, ErrNotStored)
		want("Touch", cl.Touch(ctx, key("get"), time.Minute), ErrCacheMiss, ErrNotStored)
		want("Delete", cl.Delete(ctx, key("get")), ErrCacheMiss, ErrNotStored)
		_, gerr = cl.Incr(ctx, key("ctr"), 1)
		want("Incr", gerr, ErrCacheMiss, ErrNotStored)
		_, gerr = cl.Decr(ctx, key("ctr"), 1)
		want("Decr", gerr, ErrCacheMiss, ErrNotStored)
		_, gerr = cl.CAS(ctx, key("get"), "x", 5, time.Minute)
		want("CAS", gerr, ErrCacheMiss, ErrNotStored)

		// On a stored key they succeed.
		if err := cl.Set(ctx, key("ok"), "mid", time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := cl.Append(ctx, key("ok"), "-end"); err != nil {
			t.Errorf("Append of a stored key: %v", err)
		}
		if err := cl.Prepend(ctx, key("ok"), "start-"); err != nil {
			t.Errorf("Prepend of a stored key: %v", err)
		}
		if err := cl.Replace(ctx, key("ok"), "start-mid-end", time.Minute); err != nil {
			t.Errorf("Replace of a stored key: %v", err)
		}
		if got, err := cl.Get(ctx, key("ok")); err != nil || got != "start-mid-end" {
			t.Errorf("Get = %q, %v; want start-mid-end", got, err)
		}
	})
}

func TestAddExistingIsNotStored(t *testing.T) {
	type target = notStoredTarget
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
