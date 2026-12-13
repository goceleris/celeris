//go:build linux

package epoll

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/ctxkit"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// unreadHandler1573 answers /who with the worker's id, holds /busy inline until
// released, and counts the starts of /probe.
type unreadHandler1573 struct {
	started chan struct{}
	release chan struct{}
	probes  atomic.Int64 // handler starts of /probe
}

func (h *unreadHandler1573) HandleStream(ctx context.Context, s *stream.Stream) error {
	if s.ResponseWriter == nil {
		return nil
	}
	body := []byte("ok")
	switch s.Path {
	case "/who":
		id := int(s.WorkerID)
		if !s.WorkerIDSet {
			id, _ = ctxkit.WorkerIDFrom(ctx)
		}
		body = []byte(fmt.Sprintf("w%d", id%10))
	case "/busy":
		select {
		case h.started <- struct{}{}:
		default:
		}
		<-h.release
	case "/probe":
		h.probes.Add(1)
	}
	return s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", fmt.Sprint(len(body))}}, body)
}

// TestAbandonedLoopReadsNoSocketAndStartsNoHandler1573 forces the case the
// reader's R4.2 follow-up names: a loop that is not stuck for good, and that
// comes out of a long handler after Abandon has run, must not read a request
// that was sitting unread in the kernel when Abandon ran, nor start its handler.
//
// Order: sixteen connections are made and each asks /who, so the test knows
// which loop owns which (the handler answers with its worker id). One of them
// (B) then holds its loop (L) in /busy. Engine.Shutdown (a graceful drain) and
// the cancel of Listen's context: the other loop leaves. A complete /probe
// request is written on every other connection of L: it sits unread in the
// kernel, because L is in its handler. Engine.Abandon runs (its mark is
// recorded with the count of /probe starts at that instant), and /busy is
// released: L comes back to the top of its loop, sees the cancel and the mark,
// and must go straight to its shutdown. Asserted: zero /probe starts after the
// mark, and zero bytes on every probe connection. Not exercised = FAIL: /busy
// never started, no connection shared B's loop, Abandon never raised the mark
// before the probe count was read, the loop never swept, a probe had started
// before the mark.
//
// Expected before this commit (bc76016f, 0e86e475): L's pass finds the
// request in the receive queue (h1InProgress asks TIOCINQ), waits in the
// shutdown, and its epoll_wait delivers the edge of the probe connections, so
// drainRead reads each request and its handler starts: the count rises, the
// test fails. Expected now: poolWaitSettled answers true for the swept loop,
// shutdown runs, nothing is read.
func TestAbandonedLoopReadsNoSocketAndStartsNoHandler1573(t *testing.T) {
	addr := freeAddr639(t)
	h := &unreadHandler1573{started: make(chan struct{}, 1), release: make(chan struct{})}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(h.release) }) }
	t.Cleanup(unblock)

	e, err := New(resource.Config{
		Addr:      addr,
		Protocol:  celerisengine.HTTP1,
		Resources: resource.Resources{Workers: 2},
	}, h)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- e.Listen(ctx) }()
	if err := awaitBound(e, done, 5*time.Second); err != nil {
		t.Fatalf("engine never bound: %v", err)
	}

	// Which loop owns which connection.
	const nconns = 16
	type client struct {
		c   net.Conn
		who string
	}
	clients := make([]client, 0, nconns)
	for range nconns {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if _, err := c.Write([]byte("GET /who HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("/who: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = c.SetReadDeadline(time.Time{})
		clients = append(clients, client{c, string(b)})
	}

	// B holds its loop in /busy.
	b := clients[0]
	if _, err := b.c.Write([]byte("GET /busy HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.started:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: /busy never started")
	}

	// The shutdown has begun; the other loop leaves.
	shutCtx, cancelShut := context.WithCancel(context.Background())
	defer cancelShut()
	_ = e.Shutdown(shutCtx)
	cancel()
	time.Sleep(200 * time.Millisecond)

	// A complete request on every other connection of B's loop: unread, L is
	// in its handler.
	var probed []net.Conn
	for _, cl := range clients[1:] {
		if cl.who != b.who {
			continue
		}
		if _, err := cl.c.Write([]byte("GET /probe HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatalf("not exercised: the probe request was not sent: %v", err)
		}
		probed = append(probed, cl.c)
	}
	if len(probed) == 0 {
		t.Fatalf("not exercised: no other connection of B's loop (%s) among %d", b.who, nconns)
	}
	time.Sleep(150 * time.Millisecond)

	var atMark, marks, sweeps atomic.Int64
	markHook := func() {
		atMark.Store(h.probes.Load())
		marks.Add(1)
	}
	testHookAbandonMarked.Store(&markHook)
	t.Cleanup(func() { testHookAbandonMarked.Store(nil) })
	sweepHook := func(site string, _ int) {
		if site == "sweep" {
			sweeps.Add(1)
		}
	}
	testHookMarked.Store(&sweepHook)
	t.Cleanup(func() { testHookMarked.Store(nil) })

	e.Abandon()
	if marks.Load() != 1 {
		t.Fatalf("not exercised: Abandon raised the mark %d times before the count was read", marks.Load())
	}
	if n := atMark.Load(); n != 0 {
		t.Fatalf("not exercised: %d /probe handlers had started before the mark", n)
	}

	// L comes out of /busy after Abandon returned.
	unblock()
	time.Sleep(500 * time.Millisecond)
	late := h.probes.Load() - atMark.Load()
	cancelShut()
	select {
	case lerr := <-done:
		if lerr != nil {
			t.Errorf("Listen returned %v", lerr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Listen never returned")
	}
	late = max(late, h.probes.Load()-atMark.Load())

	t.Logf("probe connections on B's loop: %d; /probe handler starts after the mark: %d; sweeps: %d", len(probed), late, sweeps.Load())
	if sweeps.Load() == 0 {
		t.Errorf("not exercised: the loop never swept (never saw the mark)")
	}
	if late != 0 {
		t.Errorf("%d /probe handler(s) started after Engine.Abandon had run, for requests that were unread when it ran", late)
	}
	for i, c := range probed {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		got, rerr := io.ReadAll(c)
		if len(got) != 0 {
			t.Errorf("probe connection %d: %d bytes reached the client: %q", i, len(got), got)
		}
		if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
			t.Errorf("probe connection %d was left open: no end of stream or reset within 3 s", i)
		}
	}
}
