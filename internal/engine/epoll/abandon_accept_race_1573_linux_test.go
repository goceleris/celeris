//go:build linux

package epoll

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/engine/internal/abandon"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/resource"
)

// raceHandler1573 answers "ok", except /busy, which holds the loop that runs it
// (an inline handler) until the test releases it.
type raceHandler1573 struct {
	started chan struct{}
	release chan struct{}
	served  atomic.Int64 // requests other than /busy that reached the handler
}

func (h *raceHandler1573) HandleStream(_ context.Context, s *stream.Stream) error {
	if s.ResponseWriter == nil {
		return nil
	}
	if s.Path == "/busy" {
		select {
		case h.started <- struct{}{}:
		default:
		}
		<-h.release
	} else {
		h.served.Add(1)
	}
	return s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", "2"}}, []byte("ok"))
}

// TestAbandonWhileTheDrainAcceptsAConnection1573 forces the order of the
// reader's R4.2 on epoll: a connection reaches a loop's accept queue while
// Engine.Abandon runs, and the loop, which saw the shutdown only when it came
// out of a long handler at the deadline, then accepts it in its drain's accept
// pass (drainQueueAtShutdown), registers it, closes the listener and used to
// answer it at once, synchronously, with Abandon unable to reach it. The mark
// Abandon raises first makes the drain shut it down instead.
//
// Order: two loops; connection B holds the loop it landed on in /busy;
// Engine.Shutdown (a graceful drain) and the cancel of Listen's context; the
// free loop drains and leaves. Abandon runs and is held by a seam; client X
// connects and sends its request, and queues on the held loop's listener (the
// free loop's listener is closed); /busy is released, so the loop drains and
// accepts X. The client's side is asserted: zero bytes, and the connection ends
// (a reset or a close, not a hang). The marked drain's count of connections
// shut is logged (the window, read from CI) and asserted to be at least one:
// the drain must be what took X.
//
// Two cells. "listeners_open": the seam is right after the mark and before
// Abandon shuts anything, so the listener is still open for X (Abandon now
// shuts the listeners directly, before it reads any set). "walk_only": the
// listener is one Abandon's direct step does not reach (a loop's published
// listener is dropped, as it is for a listener re-created after a pause), and
// the seam is after the walk's read of the epoll set, the original order.
func TestAbandonWhileTheDrainAcceptsAConnection1573(t *testing.T) {
	for _, cell := range []string{"listeners_open", "walk_only"} {
		t.Run(cell, func(t *testing.T) { abandonDrainCell1573(t, cell) })
	}
}

func abandonDrainCell1573(t *testing.T, cell string) {
	addr := freeAddr639(t)
	h := &raceHandler1573{started: make(chan struct{}, 1), release: make(chan struct{})}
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

	// B holds one loop in /busy.
	b, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if _, err := b.Write([]byte("GET /busy HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.started:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: /busy never started")
	}

	// The shutdown has begun (graceful, so the drain accepts what is queued);
	// the free loop leaves; the busy one has not seen it.
	shutCtx, cancelShut := context.WithCancel(context.Background())
	defer cancelShut()
	_ = e.Shutdown(shutCtx)
	cancel()
	time.Sleep(200 * time.Millisecond)

	// What the marked paths shut down, from the product's test hook.
	var drainShut, sweepShut atomic.Int64
	counter := func(site string, n int) {
		if site == "drain" {
			drainShut.Add(int64(n))
		} else {
			sweepShut.Add(int64(n))
		}
	}
	testHookMarked.Store(&counter)
	t.Cleanup(func() { testHookMarked.Store(nil) })

	// Abandon, held at the seam of the cell.
	reached := make(chan struct{})
	releaseHook := make(chan struct{})
	var hookOnce sync.Once
	hook := func() {
		hookOnce.Do(func() {
			close(reached)
			<-releaseHook
		})
	}
	switch cell {
	case "listeners_open":
		testHookAbandonMarked.Store(&hook)
		t.Cleanup(func() { testHookAbandonMarked.Store(nil) })
	default:
		for _, l := range e.loopSnapshot() {
			l.listenRef.Store(nil)
		}
		abandon.AfterEpollSetRead.Store(&hook)
		t.Cleanup(func() { abandon.AfterEpollSetRead.Store(nil) })
	}
	abandoned := make(chan struct{})
	go func() {
		e.Abandon()
		close(abandoned)
	}()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("not exercised: Abandon never reached the seam")
	}

	// X connects after the read and sends its request: it queues on the busy
	// loop's listener.
	x, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("not exercised: the connection while Abandon was held: %v", err)
	}
	defer func() { _ = x.Close() }()
	if _, err := x.Write([]byte("GET /plain HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatalf("not exercised: %v", err)
	}
	time.Sleep(150 * time.Millisecond)

	// The busy loop comes out of /busy: its drain accepts X.
	unblock()
	time.Sleep(300 * time.Millisecond)
	close(releaseHook)
	select {
	case <-abandoned:
	case <-time.After(10 * time.Second):
		t.Fatal("Abandon did not return")
	}

	_ = x.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, rerr := io.ReadAll(x)
	t.Logf("cell=%s: client X read %d bytes %q (err %v); the handler served %d non-/busy requests; the marked drain shut %d connection(s), the marked sweep %d",
		cell, len(got), got, rerr, h.served.Load(), drainShut.Load(), sweepShut.Load())
	if drainShut.Load() < 1 {
		t.Errorf("not exercised: the marked drain shut no connection, so it was not the drain that took X")
	}
	if len(got) != 0 {
		t.Errorf("%d bytes reached the client of a connection accepted while Abandon ran: %q", len(got), got)
	}
	if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
		t.Errorf("the connection accepted after the abandon was left open: no end of stream or reset within 3 s")
	}
	cancelShut()
	select {
	case lerr := <-done:
		if lerr != nil {
			t.Errorf("Listen returned %v", lerr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Listen never returned")
	}
}
