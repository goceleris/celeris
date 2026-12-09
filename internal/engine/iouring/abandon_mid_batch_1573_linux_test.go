//go:build linux

package iouring

import (
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// midBatchHandler1573 serves every route inline, on the worker thread. The
// requests are /g/N. The first request to start holds (the gate) until the test
// opens it, so that the requests of the other connections of its worker pile up
// in that worker's CQ ring and are reaped as one batch when it moves again. The
// first request that starts after the gate opened blocks (block) until the test
// releases it: its worker is then stuck in a handler in the MIDDLE of that
// batch. A request that starts after the test says Abandon has returned is
// noted in late.
type midBatchHandler1573 struct {
	n            atomic.Int64
	gateStarted  chan struct{}
	gateOpen     chan struct{}
	gateOnce     sync.Once
	opened       atomic.Bool
	blockClaimed atomic.Bool
	blockStarted chan struct{}
	blockRelease chan struct{}
	blockOnce    sync.Once
	returned     atomic.Bool
	mu           sync.Mutex
	late         map[int]bool
}

func (h *midBatchHandler1573) openGate() {
	h.gateOnce.Do(func() { h.opened.Store(true); close(h.gateOpen) })
}
func (h *midBatchHandler1573) releaseBlock() { h.blockOnce.Do(func() { close(h.blockRelease) }) }

func (h *midBatchHandler1573) HandleStream(_ context.Context, s *stream.Stream) error {
	if s.ResponseWriter == nil {
		return nil
	}
	idx, _ := strconv.Atoi(strings.TrimPrefix(s.Path, "/g/"))
	// Read before any hold: a handler that was already running when Abandon
	// returned is not a late start.
	lateStart := h.returned.Load()
	switch {
	case h.n.Add(1) == 1:
		close(h.gateStarted)
		<-h.gateOpen
	case h.opened.Load() && h.blockClaimed.CompareAndSwap(false, true):
		close(h.blockStarted)
		<-h.blockRelease
	}
	if lateStart {
		h.mu.Lock()
		h.late[idx] = true
		h.mu.Unlock()
	}
	body := []byte("served")
	return s.ResponseWriter.WriteResponse(s, 200,
		[][2]string{{"content-type", "text/plain"}, {"content-length", strconv.Itoa(len(body))}}, body)
}
func (h *midBatchHandler1573) RouteAsync(_, _ string) bool { return false }
func (h *midBatchHandler1573) HasAsyncRoutes() bool        { return false }

// TestAbandonMidBatchLateStarts1573 states the residue of Engine.Abandon on
// io_uring as a forcing cell, not as a fix. A worker stuck in a handler in the
// middle of a CQE batch dispatches the rest of that batch when the handler
// returns, whatever happened meanwhile: the loop that dispatches it
// (Worker.runLoop's `for cqHead != cqTail`, processCQE and handleRecv) reads no
// state that Abandon could have set without a data race or a new load on the
// serving path (see the ROUND 6 report), so the recv completions already in the
// batch run their handlers after Start has returned. What Abandon did before
// returning still holds for them: each connection is shut down in both
// directions, the response a handler writes goes nowhere, the worker's next
// iteration sees the mark and runs shutdown, and the client reads no byte and
// sees its connection end.
//
// K connections are open and idle. The first request holds its worker in a
// handler (the gate); the other connections send theirs, which complete into
// the CQ rings; the gate opens, the worker's next batch holds all of its
// connections' requests, and the first of them blocks (block). The test then
// cancels the context, runs Abandon, and releases the block.
//
// Asserted: zero bytes at every connection whose handler started after Abandon
// returned, and every connection ends (an orderly end of stream or a reset, not
// a hang). Counted, in the log: those late handlers. A run in which no handler
// started late is logged as such, not failed: it depends on how many
// connections the blocked worker owns and where the block fell in its batch.
func TestAbandonMidBatchLateStarts1573(t *testing.T) {
	const k = 24
	addr := freeAddr639(t)
	h := &midBatchHandler1573{
		gateStarted: make(chan struct{}), gateOpen: make(chan struct{}),
		blockStarted: make(chan struct{}), blockRelease: make(chan struct{}),
		late: make(map[int]bool),
	}
	// No TCP_DEFER_ACCEPT: the idle connections are accepted at their handshake
	// and not when they send, so that at the base tier (a single-shot accept, one
	// per ring enter) they are all registered, with their recvs armed, before the
	// gate holds; with it left on they were taken one per enter after the gate
	// opened and no recv stood behind the block in its batch.
	run := startRig1573(t, addr, h, rigOpts1573{disableDeferAccept: true, waitAddr: true}, func() { h.openGate(); h.releaseBlock() })
	defer run.reap(t)
	defer h.openGate() // before the reap: every held handler must end for Listen to return
	defer h.releaseBlock()

	conns := make([]net.Conn, k)
	for i := range conns {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("not exercised: dial %d: %v", i, err)
		}
		conns[i] = c
		defer func() { _ = c.Close() }()
	}
	time.Sleep(200 * time.Millisecond) // every connection accepted, its recv armed
	send := func(i int) {
		if _, err := conns[i].Write([]byte("GET /g/" + strconv.Itoa(i) + " HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatalf("not exercised: write %d: %v", i, err)
		}
	}
	send(0)
	select {
	case <-h.gateStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("not exercised: the gate handler never ran")
	}
	for i := 1; i < k; i++ {
		send(i)
	}
	time.Sleep(300 * time.Millisecond) // the requests complete into the CQ rings
	h.openGate()
	select {
	case <-h.blockStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("not exercised: no handler started after the gate opened")
	}

	// The shutdown has begun (the worker sees the cancel when it moves again)
	// and has run out of time.
	run.cancel()
	time.Sleep(100 * time.Millisecond)
	run.e.Abandon()
	h.returned.Store(true)
	h.releaseBlock()

	var bytesLate, timeouts int
	var lateConns []int
	got := make([]string, k)
	for i, c := range conns {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		b, err := io.ReadAll(c)
		got[i] = string(b)
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			timeouts++
		}
	}
	if _, err := run.stopped(); err != nil {
		t.Errorf("Listen returned %v", err)
	}
	h.mu.Lock()
	for i := range h.late {
		lateConns = append(lateConns, i)
		bytesLate += len(got[i])
	}
	h.mu.Unlock()
	t.Logf("%s: %d connections; %d handler(s) started after Abandon returned (connections %v); %d byte(s) at those clients; %d connection(s) left open",
		describeEngine896(run.e), k, len(lateConns), lateConns, bytesLate, timeouts)
	if bytesLate != 0 {
		t.Errorf("%d bytes reached clients whose handlers started after Abandon returned", bytesLate)
	}
	if timeouts != 0 {
		t.Errorf("%d connection(s) were left open: no end of stream or reset within 3 s", timeouts)
	}
}
