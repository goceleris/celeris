package websocket

import (
	"io"
	"testing"
	"time"
)

// closeFramesOnWire reads server frames until the connection ends and counts
// the close frames.
func closeFramesOnWire(cl *testWSClient) int {
	n := 0
	_ = cl.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var h [2]byte
		if _, err := io.ReadFull(cl.br, h[:]); err != nil {
			return n
		}
		l := int(h[1] & 0x7f)
		if _, err := io.CopyN(io.Discard, cl.br, int64(l)); err != nil {
			return n
		}
		if Opcode(h[0]&0x0f) == OpClose {
			n++
		}
	}
}

// A connection sends one close frame: a second explicit close sends nothing
// and returns nil.
func TestCloseFrameSentOnce(t *testing.T) {
	errs := make(chan [3]error, 1)
	addr, shutdown := startServer(t, Config{Handler: func(c *Conn) {
		var e [3]error
		e[0] = c.WriteControl(int(OpClose), []byte{0x03, 0xe8}, time.Now().Add(time.Second))
		e[1] = c.WriteControl(int(OpClose), []byte{0x03, 0xe8}, time.Now().Add(time.Second))
		e[2] = c.writeCloseFrame(CloseNormalClosure, "")
		errs <- e
	}})
	defer shutdown()
	cl := dialRaw(t, addr)
	defer cl.close()
	cl.upgrade(t, "/ws")
	if n := closeFramesOnWire(cl); n != 1 {
		t.Errorf("close frames on the wire = %d, want 1", n)
	}
	if e := <-errs; e != [3]error{} {
		t.Errorf("close calls returned %v, want nil, nil, nil", e)
	}
}

// The echo of the peer's close frame, sent by the read goroutine, and a close
// the application sends at the same moment put exactly one close frame on the
// wire.
func TestCloseEchoRacingUserCloseSendsOne(t *testing.T) {
	start := make(chan struct{})
	addr, shutdown := startServer(t, Config{Handler: func(c *Conn) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _, _ = c.ReadMessage() // answers the peer's close with the echo
		}()
		<-start
		_ = c.WriteControl(int(OpClose), []byte{0x03, 0xe8, 'u'}, time.Now().Add(time.Second))
		<-done
	}})
	defer shutdown()
	cl := dialRaw(t, addr)
	defer cl.close()
	cl.upgrade(t, "/ws")
	close(start)
	_ = cl.writeClientFrame(true, OpClose, []byte{0x03, 0xe8})
	if n := closeFramesOnWire(cl); n != 1 {
		t.Errorf("close frames on the wire = %d, want 1", n)
	}
}

// A close that failed to be written is reported to every later close: no
// close frame went out, and none is retried.
func TestFailedCloseIsReportedToLaterCloses(t *testing.T) {
	type result struct {
		errs     [3]error
		graceful time.Duration
		gErr     error
	}
	ch := make(chan result, 1)
	addr, shutdown := startServer(t, Config{Handler: func(c *Conn) {
		var r result
		_ = c.NetConn().Close() // the write path fails from here on
		r.errs[0] = c.WriteControl(int(OpClose), []byte{0x03, 0xe8}, time.Now().Add(time.Second))
		r.errs[1] = c.WriteControl(int(OpClose), []byte{0x03, 0xe8}, time.Now().Add(time.Second))
		r.errs[2] = c.writeCloseFrame(CloseNormalClosure, "")
		start := time.Now()
		r.gErr = c.GracefulClose(CloseNormalClosure, "")
		r.graceful = time.Since(start)
		ch <- r
	}})
	defer shutdown()
	cl := dialRaw(t, addr)
	defer cl.close()
	cl.upgrade(t, "/ws")
	r := <-ch
	if r.errs[0] == nil {
		t.Fatal("the first close on a closed socket returned nil")
	}
	for i, err := range r.errs {
		if err == nil {
			t.Errorf("close %d returned nil although the first close failed with %v and no close frame went out", i, r.errs[0])
		}
	}
	if r.graceful > time.Second {
		t.Errorf("GracefulClose after a failed close took %v, want it to close at once", r.graceful)
	}
}
