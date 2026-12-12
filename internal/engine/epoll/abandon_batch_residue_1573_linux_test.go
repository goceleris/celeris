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

// batchHandler1573 answers /who with the worker's id, holds /hold1 and /hold2
// inline until released (each announces itself), and counts the starts of
// /probe.
type batchHandler1573 struct {
	started1, started2 chan struct{}
	release1, release2 chan struct{}
	probes             atomic.Int64
}

func (h *batchHandler1573) HandleStream(ctx context.Context, s *stream.Stream) error {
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
	case "/hold1":
		select {
		case h.started1 <- struct{}{}:
		default:
		}
		<-h.release1
	case "/hold2":
		select {
		case h.started2 <- struct{}{}:
		default:
		}
		<-h.release2
	case "/probe":
		h.probes.Add(1)
	}
	return s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", fmt.Sprint(len(body))}}, body)
}

// TestAbandonedLoopFinishesItsBatch1573 makes the residue visible: the loop an
// Abandon exists for is inside a long handler, in the middle of a batch, and the
// requests whose readiness was already in that batch are read, and their
// handlers started, when the handler returns, at whatever later time the loop
// moves again. The engine has no per-event state that Abandon could set (the
// dispatch loads a connection's generation and the loop's own fields, all of
// which belong to the loop thread), and the owner refuses a check per event, so
// the residue is stated, not removed. This test COUNTS the late handlers and
// logs the count, and asserts what is guaranteed: every such request's response
// reaches no client (zero bytes) and its connection is closed.
//
// Order: sixteen connections each ask /who, so the test knows which loop owns
// which. Connection H1 holds the loop L in /hold1. While L is held, H2 sends
// /hold2 and then every other connection of L sends a complete /probe: all are
// ready, in that order. /hold1 is released: L's next epoll_wait returns them in
// one batch, and L dispatches /hold2 first and is held again, with the probes
// behind it in the same batch. Engine.Shutdown and the cancel of Listen's
// context (the other loop leaves); Engine.Abandon runs, and the count of
// /probe starts is read at the mark (0). /hold2 is released: L goes on through
// the rest of its batch.
//
// Not exercised = FAIL: a hold never started; fewer than three connections
// share H1's loop; a /probe had started before the mark; Listen never returned.
func TestAbandonedLoopFinishesItsBatch1573(t *testing.T) {
	addr := freeAddr639(t)
	h := &batchHandler1573{
		started1: make(chan struct{}, 1), started2: make(chan struct{}, 1),
		release1: make(chan struct{}), release2: make(chan struct{}),
	}
	var o1, o2 sync.Once
	unblock1 := func() { o1.Do(func() { close(h.release1) }) }
	unblock2 := func() { o2.Do(func() { close(h.release2) }) }
	t.Cleanup(unblock1)
	t.Cleanup(unblock2)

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

	const nconns = 16
	type client struct {
		c   net.Conn
		who string
	}
	var all []client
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
		all = append(all, client{c, string(b)})
	}
	var onL []client
	for _, cl := range all {
		if cl.who == all[0].who {
			onL = append(onL, cl)
		}
	}
	if len(onL) < 3 {
		t.Fatalf("not exercised: %d connection(s) on H1's loop (%s) among %d, three are needed", len(onL), all[0].who, nconns)
	}
	h1, h2, probes := onL[0], onL[1], onL[2:]

	// L held in /hold1.
	if _, err := h1.c.Write([]byte("GET /hold1 HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.started1:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: /hold1 never started")
	}
	// Ready behind it, in this order: /hold2, then the probes.
	if _, err := h2.c.Write([]byte("GET /hold2 HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	for _, p := range probes {
		if _, err := p.c.Write([]byte("GET /probe HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatalf("not exercised: the probe request was not sent: %v", err)
		}
	}
	time.Sleep(100 * time.Millisecond)

	// L comes back, takes /hold2 first and is held again, the probes behind it.
	unblock1()
	select {
	case <-h.started2:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: /hold2 never started")
	}
	time.Sleep(100 * time.Millisecond)

	shutCtx, cancelShut := context.WithCancel(context.Background())
	defer cancelShut()
	_ = e.Shutdown(shutCtx)
	cancel()
	time.Sleep(200 * time.Millisecond)

	var atMark, sweeps atomic.Int64
	markHook := func() { atMark.Store(h.probes.Load()) }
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
	if n := atMark.Load(); n != 0 {
		t.Fatalf("not exercised: %d /probe handlers had started before the mark", n)
	}

	// L goes on through the rest of its batch.
	unblock2()
	cancelShut()
	select {
	case lerr := <-done:
		if lerr != nil {
			t.Errorf("Listen returned %v", lerr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Listen never returned")
	}
	late := h.probes.Load() - atMark.Load()
	t.Logf("RESIDUE: %d of %d probe requests that were ready in the held loop's batch had their handler started after Engine.Abandon ran (sweeps: %d)",
		late, len(probes), sweeps.Load())

	bytesSeen := 0
	for i, p := range probes {
		_ = p.c.SetReadDeadline(time.Now().Add(3 * time.Second))
		got, rerr := io.ReadAll(p.c)
		bytesSeen += len(got)
		if len(got) != 0 {
			t.Errorf("probe connection %d: %d bytes reached the client: %q", i, len(got), got)
		}
		if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
			t.Errorf("probe connection %d was left open: no end of stream or reset within 3 s", i)
		}
	}
	t.Logf("bytes that reached the probe clients: %d", bytesSeen)
}
