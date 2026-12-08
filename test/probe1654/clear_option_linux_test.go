//go:build linux

package probe1654

// TestClearOption1654 is STEP 1 of celeris#1654's form C (bot
// msg_5dbd4c2a6f8e): after the loop socket is bound and listening beside the
// handed socket h, does CLEARING SO_REUSEPORT on h stop the kernel routing new
// connections to h? The predictions were written in the builder report before
// this file.
//
// h is accepted on from the start (it answers "1"), as the engine drains it; a
// loop socket answers "2". A client opens a connection every 2 ms throughout;
// each connection is counted under the phase read just before its dial.

import (
	"io"
	"net"
	"testing"
	"time"
)

// oneAtDial is client.one with the phase read just before the dial, not when
// the goroutine was started.
func (c *client) oneAtDial() {
	defer c.wg.Done()
	p := c.phase.Load()
	conn, err := net.DialTimeout("tcp4", c.addr, 500*time.Millisecond)
	if err != nil {
		c.record(p, "dial-"+classify(err))
		return
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	b := make([]byte, 1)
	if _, err := io.ReadFull(conn, b); err != nil {
		c.record(p, "read-"+classify(err))
		return
	}
	c.record(p, "served-by-"+string(b))
}

func (c *client) runAtDial() {
	go func() {
		for !c.stop.Load() {
			c.wg.Add(1)
			go c.oneAtDial()
			time.Sleep(2 * time.Millisecond)
		}
	}()
}

func TestClearOption1654(t *testing.T) {
	const v = "C2"
	t.Logf("PROBE1654 kernel=%q tcp_migrate_req=%s", uname(), sysctl("net.ipv4.tcp_migrate_req"))
	h, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := h.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := h.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("1"))
			_ = c.Close()
		}
	}()
	c := &client{addr: h.Addr().String(), counts: map[int32]map[string]int{}}
	c.runAtDial()
	names := []string{"h-alone", "h+SO_REUSEPORT+loop-socket", "SO_REUSEPORT-cleared-on-h(h-open)", "h-closed", "steady"}

	time.Sleep(phaseLen)
	mustThird(t, v, "0-h-alone", port)

	c.phase.Store(1)
	if err := setReusePort(h); err != nil {
		t.Fatalf("set SO_REUSEPORT on h: %v", err)
	}
	loop, err := loopListener(port)
	t.Logf("PROBE1654 %s loop-socket-bind+listen-beside-h=%s", v, errString(err))
	if err != nil {
		_ = h.Close()
		show(t, v, names, c.finish())
		t.Fatalf("the loop socket could not bind beside h: %v", err)
	}
	defer func() { _ = loop.Close() }()
	mustThird(t, v, "1-h+loop-socket", port)
	time.Sleep(phaseLen)

	c.phase.Store(2)
	err = setReusePortTo(h, 0)
	t.Logf("PROBE1654 %s clear-SO_REUSEPORT-on-listening-h=%s", v, errString(err))
	mustThird(t, v, "2-option-cleared-on-h", port)
	time.Sleep(2 * phaseLen)

	c.phase.Store(3)
	_ = h.Close()
	mustThird(t, v, "3-h-closed", port)
	time.Sleep(phaseLen)

	c.phase.Store(4)
	time.Sleep(phaseLen)
	counts := c.finish()
	show(t, v, names, counts)
	routed, total := counts[2]["served-by-1"], 0
	for _, n := range counts[2] {
		total += n
	}
	resets := 0
	for p := range counts {
		resets += counts[p]["read-reset"] + counts[p]["read-closed-unanswered"]
	}
	t.Logf("PROBE1654 %s ANSWER routed-to-h-after-the-clear=%d of %d (0 would mean the clear stops the routing) resets-or-closed=%d",
		v, routed, total, resets)
}
