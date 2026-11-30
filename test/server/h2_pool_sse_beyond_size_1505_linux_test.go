//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1505, the pool's side of the advice: a route marked .Async() runs an
// HTTP/2 stream on the h2 worker pool, a process-wide pool of 4 x GOMAXPROCS
// workers that does not grow. A long SSE stream holds its worker for as long as
// it lives, so the question is what happens at pool size + 1. A stream that finds
// no parked worker runs on a goroutine of its own (internal/protocol/h2/stream,
// Submit; celeris#520, which v1.5.11 does not have: there the extra streams and
// every other async h2 request queued behind the streams until one ended). The
// advice "mark the route .Async()" is only sound if that holds end to end, so
// this test opens pool size + 1 streams and then asks for one more stream and
// for an ordinary async request, on the same and on a new connection.
//
// The pool is sized when the process starts, from GOMAXPROCS, and is not
// configurable, so the test runs itself again in a child process with GOMAXPROCS=2
// (a pool of 8) rather than open 4 x GOMAXPROCS streams of a large host.

const poolChildEnv1505 = "CELERIS_H2_POOL_CHILD_1505"

func TestH2PoolBeyondSizeStreamsAndServes1505(t *testing.T) {
	if os.Getenv(poolChildEnv1505) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestH2PoolBeyondSizeStreamsAndServes1505$", "-test.count=1", "-test.v", "-test.timeout=240s")
		cmd.Env = append(os.Environ(), "GOMAXPROCS=2", poolChildEnv1505+"=1")
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		t.Logf("child with GOMAXPROCS=2:\n%s", out.String())
		if err != nil {
			t.Fatalf("the child process failed: %v", err)
		}
		return
	}

	pool := runtime.GOMAXPROCS(0) * 4
	t.Logf("GOMAXPROCS %d: the h2 worker pool has %d workers", runtime.GOMAXPROCS(0), pool)
	engs := []struct {
		name string
		kind celeris.EngineType
	}{{"epoll", celeris.Epoll}}
	if ok, p := keptProbeIOUring(t); ok {
		engs = append(engs, struct {
			name string
			kind celeris.EngineType
		}{"io_uring", celeris.IOUring})
	} else {
		t.Logf("io_uring tier=%s kernel=%s: the io_uring cell is not run (no usable ring on this kernel)", p.IOUringTier, p.KernelVersion)
	}
	engs = append(engs, struct {
		name string
		kind celeris.EngineType
	}{"adaptive", celeris.Adaptive})
	for _, e := range engs {
		t.Run(e.name, func(t *testing.T) { runPoolBeyondSize1505(t, e.kind, pool) })
	}
}

func runPoolBeyondSize1505(t *testing.T, kind celeris.EngineType, pool int) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	var ended atomic.Int32 // SSE handlers that have returned
	_, addr := startPickedPing1104(t, celeris.Config{Engine: kind, AsyncHandlers: true, Workers: 2, ShutdownTimeout: 2 * time.Second}, func(s *celeris.Server) {
		s.GET("/events", sse.New(sse.Config{
			HeartbeatInterval: -1,
			Handler: func(c *sse.Client) {
				defer ended.Add(1)
				_ = c.Send(sse.Event{Data: "hello"})
				select {
				case <-release:
				case <-c.Context().Done():
				}
			},
		})).Async()
		s.GET("/api", func(c *celeris.Context) error { return c.String(200, "ok") }).Async()
		ping1104(s)
	})
	t.Cleanup(releaseAll) // before the server's shutdown, so no stream is what it waits for

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// open starts a stream on tr and returns once its first event has arrived,
	// with the body to read on.
	open := func(tr *http.Transport) (io.Closer, error) {
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/events", nil)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := tr.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != 200 {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("status %d", resp.StatusCode)
		}
		line, err := bufio.NewReader(resp.Body).ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "data: hello") {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("first line %q: %v", line, err)
		}
		return resp.Body, nil
	}

	// The pool's worth of streams and one more (pool size + 1), spread over 4
	// connections: with that many open, no worker can be parked however the
	// streams were dispatched.
	trs := make([]*http.Transport, 4)
	for i := range trs {
		trs[i] = h2cTransport1505(addr)
		defer trs[i].CloseIdleConnections()
	}
	type opened struct {
		i    int
		body io.Closer
		err  error
	}
	results := make(chan opened, pool+1) // buffered: a stream that opens late has nowhere to block
	for i := range pool + 1 {
		go func() {
			b, err := open(trs[i%len(trs)])
			results <- opened{i, b, err}
		}()
	}
	var bodies []io.Closer
	defer func() {
		for _, b := range bodies {
			_ = b.Close()
		}
	}()
	startBy := time.After(20 * time.Second)
	for n := range pool + 1 {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("stream %d of %d: %v", r.i+1, pool+1, r.err)
			}
			bodies = append(bodies, r.body)
		case <-startBy:
			t.Fatalf("%d of %d streams were open after 20 s: a stream beyond the pool's size is not served while the others stay open", n, pool+1)
		}
	}

	// All of them are open (pool size + 1). An ordinary async request on a new
	// connection and on a connection that carries streams, and one more stream
	// (pool size + 2), are each answered while every stream above stays open.
	probe := func(what string, tr *http.Transport) {
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/api", nil)
		callCtx, cancelCall := context.WithTimeout(ctx, 10*time.Second)
		defer cancelCall()
		resp, err := tr.RoundTrip(req.WithContext(callCtx))
		if err != nil {
			t.Errorf("%s: no answer within 10 s with %d streams open: %v", what, pool+1, err)
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("%s: status %d, want 200", what, resp.StatusCode)
		}
	}
	fresh := h2cTransport1505(addr)
	defer fresh.CloseIdleConnections()
	probe("an async /api on a new h2c connection", fresh)
	probe("an async /api on a connection that carries streams", trs[0])

	extra := h2cTransport1505(addr)
	defer extra.CloseIdleConnections()
	extraDone := make(chan opened, 1)
	go func() {
		b, err := open(extra)
		extraDone <- opened{pool + 1, b, err}
	}()
	select {
	case r := <-extraDone:
		if r.err != nil {
			t.Errorf("stream %d (pool size + 2): %v", pool+2, r.err)
		} else {
			// Kept open, like the others, until the check below: closing it
			// here would end its handler and count as a stream that ended.
			bodies = append(bodies, r.body)
		}
	case <-time.After(10 * time.Second):
		t.Errorf("stream %d (pool size + 2): no first event within 10 s with %d streams open", pool+2, pool+1)
	}
	if n := ended.Load(); n != 0 {
		t.Errorf("%d streams ended while they were being measured: the figures above say nothing", n)
	}
	releaseAll()
}
