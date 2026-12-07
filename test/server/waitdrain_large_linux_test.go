//go:build linux

package celeris_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// TestWaitDrainLargeStreams: a detached stream whose writer paces itself with
// StreamWriter.Unsent and WaitDrain, sent to a client that reads slowly, on the
// native engines. Without -race it is 256 MiB and 1 GiB, which is what the
// 64 MiB limit of ErrStreamRefused made impossible to stream to a slow client
// (the "Large responses at full size, no race" job runs it); under -race or
// coverage (lean761) it is one 64 MiB stream, which still passes the old limit.
// Every stream completes, and what the engine holds unsent never passes the
// writer's high mark by more than one chunk.
func TestWaitDrainLargeStreams(t *testing.T) {
	if testing.Short() {
		t.Skip("streams up to 1.25 GiB through loopback")
	}
	sizes := []int64{256 << 20, 1 << 30}
	if lean761() {
		sizes = []int64{64 << 20}
	}
	for _, total := range sizes {
		t.Run(fmt.Sprintf("%dMiB", total>>20), func(t *testing.T) {
			for _, e := range []celeris.EngineType{celeris.Epoll, celeris.IOUring, celeris.Adaptive} {
				t.Run(e.String(), func(t *testing.T) { runWaitDrainLarge(t, e, total) })
			}
		})
	}
}

type waitDrainResult struct {
	err       error
	sent      int64
	maxUnsent int
	waits     int
}

func runWaitDrainLarge(t *testing.T, e celeris.EngineType, total int64) {
	if e == celeris.IOUring {
		if ok, p := keptProbeIOUring(t); !ok {
			if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
				t.Fatalf("io_uring tier=%s kernel=%s, and CELERIS_REQUIRE_IOURING_WORKERS=1 forbids skipping", p.IOUringTier, p.KernelVersion)
			}
			t.Skipf("io_uring tier=%s kernel=%s: no usable io_uring", p.IOUringTier, p.KernelVersion)
		}
	}
	const chunk, high, low = 256 << 10, 8 << 20, 1 << 20
	res := make(chan waitDrainResult, 1)
	addr := startServerConfig761(t, celeris.Config{Engine: e, Workers: 2}, func(s *celeris.Server) {
		s.GET("/big", func(c *celeris.Context) error {
			sw := c.StreamWriter()
			done := c.Detach()
			go func() {
				var out waitDrainResult
				defer func() { done(); res <- out }()
				buf := make([]byte, chunk)
				if out.err = sw.WriteHeader(200, nil); out.err != nil {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer cancel()
				for out.sent < total && out.err == nil {
					var n int
					if n, out.err = sw.Write(buf); out.err != nil {
						return
					}
					out.sent += int64(n)
					u := sw.Unsent()
					out.maxUnsent = max(out.maxUnsent, u)
					if u > high {
						out.waits++
						if out.err = sw.WaitDrain(ctx, low); out.err != nil {
							return
						}
					}
				}
				out.err = sw.Close()
			}()
			return nil
		}).Async()
	})
	start := time.Now()
	cl := &http.Client{Timeout: 10 * time.Minute, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := cl.Get("http://" + addr + "/big")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var got int64
	buf := make([]byte, 1<<20)
	for {
		n, rerr := resp.Body.Read(buf)
		got += int64(n)
		if rerr != nil {
			if rerr != io.EOF {
				t.Fatalf("client read after %d bytes: %v", got, rerr)
			}
			break
		}
		time.Sleep(5 * time.Millisecond) // about 200 MB/s at most
	}
	var out waitDrainResult
	select {
	case out = <-res:
	case <-time.After(time.Minute):
		t.Fatal("the writer did not finish")
	}
	if got != total || out.err != nil {
		t.Fatalf("client got %d of %d bytes, writer error %v", got, total, out.err)
	}
	if bound := high + chunk + 4096; out.maxUnsent > bound {
		t.Errorf("unsent reached %d MiB, want at most %d KiB (high mark plus one chunk)", out.maxUnsent>>20, bound>>10)
	}
	t.Logf("%v: %d MiB in %v, %d waits, max unsent %d MiB", e, total>>20, time.Since(start).Round(time.Millisecond), out.waits, out.maxUnsent>>20)
}
