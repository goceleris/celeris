//go:build linux

package redis

// celeris#1362: raising the standalone loop's per-write cap to 64 MiB would let
// every idle Redis connection keep the encode buffer of its biggest command for
// life (a 60 MiB SET leaves a 60 MiB protocol.Writer buffer behind, which is
// 98 % of what a client holds after a write of that size). The writer drops a
// buffer above protocol.MaxRetainedBuf once the write is done. These tests
// measure what an idle connection keeps.

import (
	"bufio"
	"context"
	"errors"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/driver/redis/protocol"
)

// retainValueMiB is the size of the SET in MiB. CELERIS_RETAIN_TEST_MIB lowers
// it for a run on a small machine; the default is the 60 MiB of the issue.
func retainValueMiB(t *testing.T) int {
	t.Helper()
	if s := os.Getenv("CELERIS_RETAIN_TEST_MIB"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 5 {
			t.Fatalf("CELERIS_RETAIN_TEST_MIB=%q: want an integer of 5 or more", s)
		}
		return n
	}
	return 60
}

func retainFake(t *testing.T) *fakeRedis {
	t.Helper()
	return startFakeRedis(t, func(cmd []string, w *bufio.Writer) {
		if strings.EqualFold(cmd[0], "HELLO") {
			handleHELLO(w, 3)
			return
		}
		writeSimple(w, "OK")
	})
}

// TestIdleConnDoesNotKeepTheEncodeBuffer1362: after a big SET, the conn's
// writer buffer is within protocol.MaxRetainedBuf, and the heap in use returns
// to a small multiple of that (the 60 MiB value belongs to the test and is
// counted in the baseline).
func TestIdleConnDoesNotKeepTheEncodeBuffer1362(t *testing.T) {
	mib := retainValueMiB(t)
	fake := retainFake(t)
	cl, err := NewClient(fake.Addr(), WithPoolSize(1), WithDialTimeout(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// One small command first: the conn is dialed and has its steady-state buffer.
	if err := cl.Set(ctx, "k", "v", 0); err != nil {
		t.Fatalf("warm-up SET: %v", err)
	}
	val := make([]byte, mib<<20)
	for i := range val {
		val[i] = byte('a' + i%26)
	}
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapInuse
	}
	before := heap()

	if err := cl.SetBytes(ctx, "big", val, 0); err != nil {
		t.Fatalf("SET of %d MiB: %v", mib, err)
	}
	// A small SET after it. The fake server keeps its last command's strings
	// in a reused slice; this one overwrites the slot that held the big value,
	// so the server does not hold it either. The client's buffer is not
	// reset by it: a conn that kept the big buffer keeps it through this too.
	if err := cl.Set(ctx, "k", "v", 0); err != nil {
		t.Fatalf("small SET after the big one: %v", err)
	}

	c, err := cl.pool.acquireCmd(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	kept := cap(c.state.writer.Bytes())
	cl.pool.releaseCmd(c)
	if kept > protocol.MaxRetainedBuf {
		t.Fatalf("after a %d MiB SET the conn's encode buffer has capacity %d bytes; it keeps at most %d", mib, kept, protocol.MaxRetainedBuf)
	}

	after := heap()
	// Steady state is a few hundred bytes. 2 x MaxRetainedBuf is generous for
	// the runtime's own growth; the buffer the write left behind before the
	// fix was the size of the value.
	const bound = 2 * protocol.MaxRetainedBuf
	if after > before && after-before > bound {
		t.Fatalf("heap in use grew by %d MiB after a %d MiB SET and a GC (bound %d MiB): an idle conn keeps the encode buffer",
			(after-before)>>20, mib, bound>>20)
	}
	runtime.KeepAlive(val)
}

// TestEncodeBufferReleasedOnEveryLoopPath1362 sends a command of 8 MiB on each
// path of a client on the driver's own loop that encodes into the conn's
// writer, and checks the writer let the buffer go: the sync round trip
// (endPoll) and the async one (the writeCommand of the variadic exec, and the
// exec2 and exec3 branches), each through the command that takes it. One
// release site put back to a plain unlock fails the case of its path.
func TestEncodeBufferReleasedOnEveryLoopPath1362(t *testing.T) {
	const size = 8 << 20
	val := strings.Repeat("v", size)
	for _, tc := range []struct {
		name  string
		async bool
		run   func(ctx context.Context, cl *Client) error
	}{
		{"sync/exec3", false, func(ctx context.Context, cl *Client) error { return cl.Set(ctx, "k", val, 0) }},
		{"sync/exec2", false, func(ctx context.Context, cl *Client) error { _, err := cl.Get(ctx, val); return err }},
		{"sync/exec", false, func(ctx context.Context, cl *Client) error { _, err := cl.Do(ctx, "APPEND", "k", val); return err }},
		{"async/exec3", true, func(ctx context.Context, cl *Client) error { return cl.Set(ctx, "k", val, 0) }},
		{"async/exec2", true, func(ctx context.Context, cl *Client) error { _, err := cl.Get(ctx, val); return err }},
		{"async/writeCommand", true, func(ctx context.Context, cl *Client) error { _, err := cl.Do(ctx, "APPEND", "k", val); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := startFakeRedis(t, func(cmd []string, w *bufio.Writer) {
				switch strings.ToUpper(cmd[0]) {
				case "HELLO":
					handleHELLO(w, 3)
				case "GET":
					writeNullBulk(w)
				default:
					writeSimple(w, "OK")
				}
			})
			cl, err := NewClient(fake.Addr(), WithPoolSize(1), WithDialTimeout(2*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cl.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			c, err := cl.pool.acquireCmd(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			if c.useDirect {
				t.Fatal("fixture: the conn is direct; these are the loop paths")
			}
			if tc.async {
				// The conn takes the async branch of exec, exec2 and exec3.
				c.sync, c.syncBusy, c.useBusy = nil, nil, false
			} else if c.sync == nil && c.syncBusy == nil {
				t.Fatal("fixture: the standalone loop gave the conn no sync round trip")
			}
			cl.pool.releaseCmd(c)

			if err := tc.run(ctx, cl); err != nil && !errors.Is(err, ErrNil) {
				t.Fatalf("the command of %d MiB: %v", size>>20, err)
			}
			c, err = cl.pool.acquireCmd(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			kept := cap(c.state.writer.Bytes())
			cl.pool.releaseCmd(c)
			if kept > protocol.MaxRetainedBuf {
				t.Fatalf("after a command of %d MiB the conn's encode buffer has capacity %d bytes; it keeps at most %d", size>>20, kept, protocol.MaxRetainedBuf)
			}
		})
	}
}
