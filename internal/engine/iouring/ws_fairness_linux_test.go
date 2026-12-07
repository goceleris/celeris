//go:build linux

package iouring_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/websocket"
)

// TestWSFairnessHotAndQuiet: a few hot WebSocket connections flood small
// messages (half pipelined 7-byte frames in 64 KiB writes, half 8184-byte
// messages, one read buffer each, back to back) and read their echoes, beside
// many quiet connections that each send one 8-byte frame every 100 to 900 ms
// and wait for its echo. Every quiet echo must come back within the bound.
//
// The loop under the flood asks for the WebSocket yield on nearly every read.
// A yield that returns to the loop without letting the kernel complete the
// recvs of the other connections (io_uring: a plain submit on a DEFER_TASKRUN
// ring, after which the loop sees completions ready and skips its wait)
// leaves the quiet connections unread while the hot ones are served; the
// quiet echo then misses the bound by seconds (the 96-connection
// backpressure test saw 10 s and more). A loop that serves every ready
// connection each iteration answers a quiet frame within one iteration plus
// the scheduling of its handler goroutine: milliseconds.
//
// The bound (WSFAIR_BOUND, default 2 s) is far above that (scheduler jitter
// under -race on a loaded runner) and below the 5 s the backpressure oracles
// call a stall (wsoRecvStall); a quiet echo that has not come back in
// WSFAIR_STALL (default 15 s) ends the run as a stall.
//
// "spread" uses the default number of loops and 16 hot connections; "one-loop"
// uses Workers 2 (the minimum) and 8 hot connections, so that every loop
// carries hot connections beside quiet ones (the connections are spread over
// the loops by the kernel's SO_REUSEPORT hash, so this is by probability: a
// loop with no hot connection has probability 2 * 2^-8, under 1%).
// WSFAIR_DURATION (default 20 s, 60 s with WSFAIR_FULL=1) is the length of each run.
func TestWSFairnessHotAndQuiet(t *testing.T) {
	if testing.Short() {
		t.Skip("a minute of loopback flood per case")
	}
	// Default (CI): the one-loop case for 20 s, which is enough to fail a
	// starving build (every quiet connection missed the bound in a 20 s run of
	// the plain-submit io_uring yield). WSFAIR_FULL=1: both cases, 60 s each.
	full := os.Getenv("WSFAIR_FULL") == "1"
	dur := fairEnvDur("WSFAIR_DURATION", 20*time.Second)
	if full {
		dur = fairEnvDur("WSFAIR_DURATION", 60*time.Second)
	}
	bound := fairEnvDur("WSFAIR_BOUND", 2*time.Second)
	stall := fairEnvDur("WSFAIR_STALL", 15*time.Second)
	for _, tc := range []struct {
		name    string
		workers int
		hot     int
		quiet   int
	}{
		{"spread", 0, 16, 96},
		{"one-loop", 2, 8, 96},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !full && tc.workers == 0 {
				t.Skip("the spread case runs with WSFAIR_FULL=1")
			}
			yields := fairYieldCounter(t)
			addr := startWSFairServer(t, tc.workers)
			yields.own(addr)
			fairRun(t, addr, tc.hot, tc.quiet, dur, bound, stall, yields)
		})
	}
}

// fairMaySkip: io_uring may be unavailable here (skipped unless
// CELERIS_REQUIRE_IOURING_WORKERS=1); epoll may not.
const fairMaySkip = true

func fairRun(t *testing.T, addr string, hot, quiet int, dur, bound, stall time.Duration, yields *fairYields) {
	ctx, cancel := context.WithTimeout(context.Background(), dur)
	defer cancel()

	// Quiet connections first, so that they are spread over the loops like the
	// hot ones and are all idle when the flood starts.
	type qconn struct {
		c  net.Conn
		br *bufio.Reader
	}
	qs := make([]qconn, quiet)
	for i := range qs {
		c, br := fairUpgrade(t, addr)
		qs[i] = qconn{c, br}
	}

	var hotEchoed atomic.Int64
	var hwg sync.WaitGroup
	pipelined := bytes.Repeat(fairFrame([]byte("hotmsg!")), 65536/13)
	big := bytes.Repeat(fairFrame(bytes.Repeat([]byte{'h'}, 8184)), 8)
	for i := range hot {
		c, br := fairUpgrade(t, addr)
		_ = c.SetDeadline(time.Time{})
		chunk := pipelined
		if i%2 == 1 {
			chunk = big
		}
		hwg.Add(2)
		go func() {
			defer hwg.Done()
			n, _ := io.Copy(io.Discard, br)
			hotEchoed.Add(n)
		}()
		go func() {
			defer hwg.Done()
			defer func() { _ = c.Close() }()
			for ctx.Err() == nil {
				if _, err := c.Write(chunk); err != nil {
					return
				}
			}
		}()
	}
	time.Sleep(200 * time.Millisecond) // the flood is under way
	y0 := yields.load()

	var mu sync.Mutex
	var lat []time.Duration
	var over, stalls, bad int
	var worst string
	var qwg sync.WaitGroup
	for i, q := range qs {
		qwg.Add(1)
		go func() {
			defer qwg.Done()
			r := rand.New(rand.NewPCG(uint64(i), 1563))
			var seq uint64
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Duration(100+r.IntN(800)) * time.Millisecond):
				}
				seq++
				var p [8]byte
				binary.BigEndian.PutUint64(p[:], seq<<16|uint64(i))
				start := time.Now()
				_ = q.c.SetDeadline(start.Add(stall))
				if _, err := q.c.Write(fairFrame(p[:])); err != nil {
					mu.Lock()
					stalls++
					worst = fmt.Sprintf("quiet conn %d: write: %v", i, err)
					mu.Unlock()
					cancel()
					return
				}
				got, err := fairReadFrame(q.br)
				d := time.Since(start)
				mu.Lock()
				switch {
				case err != nil:
					stalls++
					worst = fmt.Sprintf("quiet conn %d: no echo of frame %d within %v: %v", i, seq, stall, err)
				case !bytes.Equal(got, p[:]):
					bad++
				default:
					lat = append(lat, d)
					if d > bound {
						over++
						worst = fmt.Sprintf("quiet conn %d: echo of frame %d after %v", i, seq, d)
					}
				}
				mu.Unlock()
				if err != nil {
					cancel()
					return
				}
			}
		}()
	}
	qwg.Wait()
	cancel()
	for _, q := range qs {
		_ = q.c.Close()
	}
	hwg.Wait()
	y := yields.load()

	slices.Sort(lat)
	pct := func(p float64) time.Duration {
		if len(lat) == 0 {
			return 0
		}
		return lat[min(len(lat)-1, int(p*float64(len(lat))))]
	}
	t.Logf("FAIR hot=%d quiet=%d dur=%v bound=%v: quiet echoes=%d p50=%v p99=%v p999=%v max=%v over=%d stalls=%d bad=%d; hot bytes echoed=%d; yields in the run=%d %s",
		hot, quiet, dur, bound, len(lat), pct(0.5), pct(0.99), pct(0.999), pct(1), over, stalls, bad, hotEchoed.Load(), y-y0, fairEngineStats())
	if worst != "" {
		t.Logf("FAIR worst: %s", worst)
	}
	if stalls > 0 || over > 0 {
		t.Errorf("%d quiet echoes over %v and %d stalled (no echo within %v) beside %d hot connections: a ready connection was not served (%s)",
			over, bound, stalls, stall, hot, worst)
	}
	if bad > 0 {
		t.Errorf("%d quiet echoes carried the wrong payload", bad)
	}
	if hotEchoed.Load() < 1<<20 {
		t.Errorf("the hot connections got %d bytes back: the flood did not run", hotEchoed.Load())
	}
	if y >= 0 && y-y0 == 0 {
		t.Errorf("no yield in the run: the test did not exercise the yield")
	}
}

func startWSFairServer(t *testing.T, workers int) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback unavailable: %v", err)
	}
	addr := ln.Addr().String()
	srv := celeris.New(celeris.Config{Engine: celeris.IOUring, Protocol: celeris.HTTP1, Workers: workers})
	srv.GET("/ws", websocket.New(websocket.Config{
		CheckOrigin: func(c *celeris.Context) bool { return true },
		ReadLimit:   1 << 20,
		Handler: func(c *websocket.Conn) {
			for {
				mt, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				if err := c.WriteMessage(mt, msg); err != nil {
					return
				}
			}
		},
	}))
	var startErr atomic.Pointer[error]
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if e := srv.StartWithListenerAndContext(ctx, ln); e != nil {
			startErr.Store(&e)
		}
	}()
	deadline := time.Now().Add(30 * time.Second)
	for srv.Addr() == nil && startErr.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	fail := func(msg string) {
		cancel()
		if fairMaySkip && os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") != "1" {
			t.Skip(msg)
		}
		t.Fatal(msg)
	}
	if p := startErr.Load(); p != nil {
		fail(fmt.Sprintf("server start: %v", *p))
	}
	if srv.Addr() == nil {
		fail("server did not publish its address within 30s")
	}
	if info := srv.EngineInfo(); info == nil || info.Type != celeris.IOUring {
		fail("the engine that started is not the one asked for")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Log("server goroutine did not exit within 10s")
		}
	})
	return addr
}

func fairUpgrade(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	req := "GET /ws HTTP/1.1\r\nHost: " + addr + "\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReaderSize(c, 64<<10)
	line, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 101") {
		t.Fatalf("upgrade: %q, %v", line, err)
	}
	for {
		h, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(h) == "" {
			return c, br
		}
	}
}

// fairFrame is one masked client binary frame (FIN) in the shortest length
// form (binary: the quiet payloads carry a counter, which is not UTF-8).
func fairFrame(p []byte) []byte {
	m := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	f := []byte{0x82}
	switch n := len(p); {
	case n <= 125:
		f = append(f, 0x80|byte(n))
	case n <= 0xffff:
		f = append(f, 0x80|126)
		f = binary.BigEndian.AppendUint16(f, uint16(n))
	default:
		f = append(f, 0x80|127)
		f = binary.BigEndian.AppendUint64(f, uint64(n))
	}
	f = append(f, m[:]...)
	for i, b := range p {
		f = append(f, b^m[i%4])
	}
	return f
}

// fairReadFrame reads one unmasked server frame and returns its payload.
func fairReadFrame(br *bufio.Reader) ([]byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		return nil, err
	}
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		var e [2]byte
		if _, err := io.ReadFull(br, e[:]); err != nil {
			return nil, err
		}
		n = uint64(binary.BigEndian.Uint16(e[:]))
	case 127:
		var e [8]byte
		if _, err := io.ReadFull(br, e[:]); err != nil {
			return nil, err
		}
		n = binary.BigEndian.Uint64(e[:])
	}
	b := make([]byte, n)
	_, err := io.ReadFull(br, b)
	return b, err
}

func fairEnvDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}
