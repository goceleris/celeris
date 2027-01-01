//go:build linux

package adaptive_test

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// The idle window of the switch back, on a real io_uring (this file needs one,
// like the rest of the 98 tests: it skips where there is none, and fails under
// CELERIS_REQUIRE_UPSWITCH=1). The window is 3 s here and the floors are the
// production ones (one request and 16 KiB a second on average); everything else
// is the production controller on the epoll-start path.
//
// What each test shows:
//   - traffic above the floor holds the server on io_uring for three windows:
//     HTTP requests (which the request counter sees), an SSE stream that only
//     writes (egress bytes: BytesWritten, through the detached inline write),
//     and a WebSocket that only sends (ingress bytes: BytesRead; each frame it
//     receives also counts as a receive in the request counter);
//   - when the traffic goes quiet but the connections stay OPEN, the controller
//     switches back within a window and a few ticks, and the open connection is
//     served after the switch: a quiet WebSocket or SSE stream (under the floors)
//     does not hold the switch back, and a switch back never strands it.

const idleWindow98 = 3 * time.Second

// eventsBig98 makes /events-big send 4 KiB events (80 KiB a second) when set.
var eventsBig98 atomic.Bool

// idleRig98 is a rig on io_uring with the production floors and a 3 s window.
// The controller stays frozen until holdBusy98 thaws it.
func idleRig98(t *testing.T) *rig98 {
	t.Helper()
	r := startRig98(t)
	r.up()
	r.ae.SetIdleForTest(idleWindow98, 1, 16<<10)
	r.ae.TuneControllerForTest(0)
	return r
}

// holdBusy98 thaws the controller and requires that it does NOT switch back for d,
// with the traffic running.
func holdBusy98(t *testing.T, r *rig98, d time.Duration) {
	t.Helper()
	before := r.ae.Metrics().AdaptiveSwitches
	r.ae.UnfreezeSwitching()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if r.active() != "io_uring" || r.ae.Metrics().AdaptiveSwitches != before {
			t.Fatalf("the controller switched back under traffic above the floor: active %s, switches %d (was %d), after %v of %v",
				r.active(), r.ae.Metrics().AdaptiveSwitches, before, d-time.Until(end), d)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// waitIdleSwitchBack98 waits, with the traffic quiet and the controller thawed, for
// exactly one switch back to epoll, then freezes the controller again.
func waitIdleSwitchBack98(t *testing.T, r *rig98, within time.Duration) time.Duration {
	t.Helper()
	before := r.ae.Metrics().AdaptiveSwitches
	start := time.Now()
	for r.active() != "epoll" && time.Since(start) < within {
		time.Sleep(100 * time.Millisecond)
	}
	took := time.Since(start)
	r.ae.FreezeSwitching()
	if r.active() != "epoll" {
		t.Fatalf("the controller did not switch back within %v of the traffic going quiet: active %s, active conns %d on %d loops, switches %d (was %d)",
			within, r.active(), r.ae.ActiveEngine().Metrics().ActiveConnections, r.ae.ActiveEngine().Metrics().Workers,
			r.ae.Metrics().AdaptiveSwitches, before)
	}
	if got := r.ae.Metrics().AdaptiveSwitches; got != before+1 {
		t.Fatalf("switches %d after the idle switch back, want %d", got, before+1)
	}
	time.Sleep(hold98)
	return took
}

// Requests above the floor: four keep-alive connections, each a request every
// 50 ms (80 a second in all). Then the pumps stop and the connections stay open.
func TestIdleWindowHoldsUnderRequests98(t *testing.T) {
	r := idleRig98(t)
	var cs []class98
	for range 4 {
		cs = append(cs, &h1Class98{})
	}
	ps := openAll98(t, r, cs...)
	defer closeAll98(ps)
	served98(t, ps, "busy, before the controller is thawed")

	holdBusy98(t, r, 3*idleWindow98+2*time.Second)
	served98(t, ps, "busy, after three windows on io_uring")

	for _, p := range ps {
		p.halt() // quiet: the connections stay open
	}
	took := waitIdleSwitchBack98(t, r, idleWindow98+12*time.Second)
	t.Logf("requests: switched back %v after the traffic went quiet (window %v)", took.Round(100*time.Millisecond), idleWindow98)
	for i, p := range ps {
		if err := p.c.step(); err != nil {
			t.Fatalf("keep-alive %d not served after the idle switch back: %v", i, err)
		}
	}
}

// Egress bytes without requests: an SSE stream sends 4 KiB events 20 times a
// second (80 KiB a second) and nothing else. Then it sends one byte per event.
func TestIdleWindowHoldsUnderEgressBytes98(t *testing.T) {
	r := idleRig98(t)
	eventsBig98.Store(true)
	t.Cleanup(func() { eventsBig98.Store(false) })
	c, err := net.DialTimeout("tcp", r.addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := io.WriteString(c, "GET /events-big HTTP/1.1\r\nHost: x\r\nAccept: text/event-stream\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	var total atomic.Int64
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := c.Read(buf)
			total.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for total.Load() < 200<<10 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if total.Load() < 200<<10 {
		t.Fatalf("the stream delivered %d bytes in 5 s: the premise (80 KiB a second of egress) failed", total.Load())
	}

	holdBusy98(t, r, 3*idleWindow98+2*time.Second)

	eventsBig98.Store(false) // quiet: one byte per event, the stream stays open
	took := waitIdleSwitchBack98(t, r, idleWindow98+12*time.Second)
	t.Logf("egress bytes: switched back %v after the stream went quiet (window %v)", took.Round(100*time.Millisecond), idleWindow98)
	before := total.Load()
	time.Sleep(time.Second)
	if total.Load() <= before {
		t.Fatalf("the SSE stream stopped after the idle switch back (%d bytes before and after)", before)
	}
}

// Ingress traffic with nothing written back: a WebSocket sends 4 KiB frames 20
// times a second (80 KiB a second) to a handler that discards them, so the
// server writes nothing back. Each frame counts as a receive (the engines'
// RequestCount) and as bytes, so both floors are over: this shows that ingress
// holds the window, not that bytes alone do. Then the sender stops; the
// connection stays open and answers a ping after the switch back.
func TestIdleWindowHoldsUnderIngressBytes98(t *testing.T) {
	r := idleRig98(t)
	c, br, err := dialWS98(r, "/wsink")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	stop := make(chan struct{})
	done := make(chan struct{})
	payload := bytes.Repeat([]byte("z"), 4096)
	go func() {
		defer close(done)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			if _, err := c.Write(wsFrame98(payload)); err != nil {
				return
			}
		}
	}()

	holdBusy98(t, r, 3*idleWindow98+2*time.Second)

	close(stop)
	<-done // quiet: the WebSocket stays open
	took := waitIdleSwitchBack98(t, r, idleWindow98+12*time.Second)
	t.Logf("ingress bytes: switched back %v after the sender stopped (window %v)", took.Round(100*time.Millisecond), idleWindow98)

	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write(wsFrame98([]byte("ping"))); err != nil {
		t.Fatalf("the WebSocket does not take a frame after the idle switch back: %v", err)
	}
	got, err := readWSFrame98(br)
	if err != nil || string(got) != "pong" {
		t.Fatalf("the WebSocket did not answer the ping after the idle switch back: %q, %v", got, err)
	}
}

// dialWS98 opens a WebSocket on path and returns it after the 101.
func dialWS98(r *rig98, path string) (net.Conn, *bufio.Reader, error) {
	c, err := net.DialTimeout("tcp", r.addr, 3*time.Second)
	if err != nil {
		return nil, nil, err
	}
	br := bufio.NewReader(c)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	key := base64.StdEncoding.EncodeToString([]byte("item98-ws-key-16"))
	if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: "+key+"\r\nSec-WebSocket-Version: 13\r\n\r\n"); err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	if resp.StatusCode != 101 {
		_ = c.Close()
		return nil, nil, fmt.Errorf("upgrade status %d, want 101", resp.StatusCode)
	}
	_ = c.SetDeadline(time.Time{})
	return c, br, nil
}

// wsFrame98 is a masked client text frame of up to 65535 bytes.
func wsFrame98(payload []byte) []byte {
	mask := [4]byte{1, 2, 3, 4}
	var out []byte
	switch n := len(payload); {
	case n < 126:
		out = []byte{0x81, 0x80 | byte(n)}
	case n < 1<<16:
		out = []byte{0x81, 0x80 | 126, byte(n >> 8), byte(n)}
	default:
		panic("wsFrame98: payload too large")
	}
	out = append(out, mask[:]...)
	for i, b := range payload {
		out = append(out, b^mask[i%4])
	}
	return out
}

// readWSFrame98 reads one unmasked server frame and returns its payload.
func readWSFrame98(br *bufio.Reader) ([]byte, error) {
	h := make([]byte, 2)
	if _, err := io.ReadFull(br, h); err != nil {
		return nil, err
	}
	n := int(h[1] & 0x7f)
	switch n {
	case 126:
		e := make([]byte, 2)
		if _, err := io.ReadFull(br, e); err != nil {
			return nil, err
		}
		n = int(e[0])<<8 | int(e[1])
	case 127:
		return nil, fmt.Errorf("frame too large")
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(br, p); err != nil {
		return nil, err
	}
	return p, nil
}
