//go:build linux

package iouring

import (
	"io"
	"net"
	"testing"
	"time"
)

// abandonRig is n accepted connections on one listener, whose server-side
// descriptors sit in a Worker's conn table as an engine's would.
type abandonRig struct {
	w       *Worker
	port    int
	clients []*net.TCPConn
}

func newAbandonRig(t *testing.T, n int) *abandonRig {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	r := &abandonRig{port: l.Addr().(*net.TCPAddr).Port}
	var servers []*net.TCPConn
	maxFD := 0
	for range n {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		s, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
		r.clients = append(r.clients, c.(*net.TCPConn))
		servers = append(servers, s.(*net.TCPConn))
		if fd := tcpFD(t, s.(*net.TCPConn)); fd > maxFD {
			maxFD = fd
		}
	}
	r.w = &Worker{conns: make([]*connState, maxFD+1)}
	for _, s := range servers {
		fd := tcpFD(t, s)
		r.w.setConnSlot(fd, &connState{fd: fd})
	}
	return r
}

func tcpFD(t *testing.T, c *net.TCPConn) int {
	t.Helper()
	rc, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	fd := -1
	if err := rc.Control(func(u uintptr) { fd = int(u) }); err != nil {
		t.Fatal(err)
	}
	return fd
}

// reached counts the clients whose stream has ended (their server side was
// shut down).
func (r *abandonRig) reached() int {
	n := 0
	for _, c := range r.clients {
		_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err := c.Read(make([]byte, 1)); err == io.EOF {
			n++
		}
	}
	return n
}

// TestAbandonConnsRunsEveryBatch: more connections than one batch (256) are
// all reached, so the second and third batches, and their re-read of
// connsClosing, run.
func TestAbandonConnsRunsEveryBatch(t *testing.T) {
	const n = 600
	r := newAbandonRig(t, n)
	got := r.w.abandonConns(r.port)
	if got.Conns != n {
		t.Fatalf("abandonConns shut down %d connections, want %d (batches of %d)", got.Conns, n, abandonBatch)
	}
	if reached := r.reached(); reached != n {
		t.Errorf("%d of %d clients saw the end of the stream", reached, n)
	}
}

// TestAbandonConnsStopsAtAWorkerShutdownBetweenBatches: the worker enters
// shutdown after the first batch, as one can at any time. The second batch
// reads connsClosing under connsMu, finds it set, and touches nothing: the
// slots it would read may name closed numbers that the process has reissued.
func TestAbandonConnsStopsAtAWorkerShutdownBetweenBatches(t *testing.T) {
	r := newAbandonRig(t, 600)
	abandonBatchHook = r.w.markConnsClosing
	t.Cleanup(func() { abandonBatchHook = nil })
	got := r.w.abandonConns(r.port)
	if got.Conns != abandonBatch {
		t.Fatalf("abandonConns shut down %d connections, want the first batch only (%d)", got.Conns, abandonBatch)
	}
	if reached := r.reached(); reached != abandonBatch {
		t.Errorf("%d clients saw the end of the stream, want %d", reached, abandonBatch)
	}
}

// TestAbandonConnsAfterShutdownBegan: a worker that already marked its
// shutdown is not touched at all.
func TestAbandonConnsAfterShutdownBegan(t *testing.T) {
	r := newAbandonRig(t, 300)
	r.w.markConnsClosing()
	if got := r.w.abandonConns(r.port); got.Conns != 0 || got.Listeners != 0 {
		t.Fatalf("abandonConns after the worker began its shutdown reached %+v", got)
	}
	if reached := r.reached(); reached != 0 {
		t.Errorf("%d clients saw the end of the stream, want none", reached)
	}
}
