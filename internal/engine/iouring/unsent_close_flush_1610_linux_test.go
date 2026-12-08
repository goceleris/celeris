//go:build linux

package iouring

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/engine/internal/errclass"
	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/resource"
)

// celeris#1610: a detached stream's goroutine asks how much of its response is
// unsent (StreamWriter.Unsent, the first thing a paced sse.Client does before
// each write) while the worker closes the conn because the peer left. The
// close defers behind what is queued and flushes it: with bytes in writeBuf and
// no SEND in flight, flushSend swaps writeBuf into sendBuf. detachedStreamErr
// reads both slices under detachMu, and closeConn made that swap after it had
// released the lock, so the read raced the write (the race detector caught it
// in TestClientDisconnectCancelsStream/default/io_uring/sync). The swap is now
// under the lock, as at every other flush site.
//
// The state is the one the race needs: a detached conn whose stream wrote bytes
// that are queued (the inline write found the socket full, or the conn has a
// fixed file, and the detach queue has not been drained yet), no SEND in
// flight, and the peer's FIN arriving first. The reader keeps asking from the
// moment before the leave until well after it, so asks land on both sides of
// the swap. Without the lock the race detector fails the test; with it the
// test passes, and every answer is the same figure, because the swap moves the
// bytes between the two slices without changing their sum. The detector reports
// a pair of racing accesses once per process, so with -count above 1 only the
// first run fails.
func TestUnsentOrderedWithTheCloseFlush1610(t *testing.T) {
	ring := newTestRing(t)
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Skipf("socketpair unavailable: %v", err)
	}
	local, peer := pair[0], pair[1]
	t.Cleanup(func() { _ = unix.Close(peer) })
	t.Cleanup(func() { _ = unix.Close(local) })

	w := &Worker{
		ring:        ring,
		conns:       make([]*connState, local+1),
		liveConns:   make([]int, 0, 4),
		errs:        &errclass.Counters{},
		activeConns: &atomic.Int64{},
		closeCount:  &atomic.Uint64{},
		cfg:         resource.Config{IdleTimeout: time.Second},
	}
	w.cachedNow = mono.Now()

	const queued = 300 // an event the stream wrote, waiting for the worker
	mu := &sync.Mutex{}
	h1 := conn.NewH1State()
	h1.Detached.Store(true)
	cs := &connState{
		fd:           local,
		liveIdx:      -1,
		generation:   7,
		detachMu:     mu,
		h1State:      h1,
		writeBuf:     make([]byte, queued, 4096),
		sendBuf:      make([]byte, 0, 4096),
		lastActivity: mono.Now(),
	}
	w.conns[local] = cs
	w.addLiveConn(cs)
	w.connCount = 1
	w.activeConns.Add(1)
	d := &detachedStreamErr{cs: cs, mu: mu}

	var stop atomic.Bool
	var asks atomic.Int64
	var wrong atomic.Int64 // the first answer that was not queued, plus one
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			if n := d.Unsent(); n != queued {
				wrong.CompareAndSwap(0, int64(n)+1)
			}
			asks.Add(1)
		}
	}()
	waitAsks := func(n int64) {
		deadline := time.Now().Add(10 * time.Second)
		for asks.Load() < n {
			if time.Now().After(deadline) {
				t.Fatalf("apparatus: the reader asked %d times in 10s, want %d", asks.Load(), n)
			}
			runtime.Gosched()
		}
	}
	waitAsks(1) // the stream is asking before the peer leaves

	w.closeOnRecvEnd(local, cs, errPeerClosed) // the peer's FIN: recv returned 0

	// Asks after the close; nothing the worker does from here takes detachMu,
	// so on a close that flushed without it these are unordered with the swap.
	waitAsks(asks.Load() + 64)
	stop.Store(true)
	<-done

	mu.Lock()
	closing, sending, inSend, inWrite := cs.closing, cs.sending, len(cs.sendBuf), len(cs.writeBuf)
	mu.Unlock()
	t.Logf("celeris1610 asks=%d closing=%v sending=%v sendBuf=%d writeBuf=%d", asks.Load(), closing, sending, inSend, inWrite)
	if w.conns[local] != cs || !closing {
		t.Fatalf("apparatus: closeConn did not defer the close behind the queued bytes (closing=%v, in table=%v)", closing, w.conns[local] == cs)
	}
	if !sending || inSend != queued || inWrite != 0 {
		t.Fatalf("apparatus: the close did not flush the queued bytes (sending=%v sendBuf=%d writeBuf=%d), so it never swapped", sending, inSend, inWrite)
	}
	if v := wrong.Load(); v != 0 {
		t.Errorf("Unsent answered %d while %d bytes were queued across the close's flush", v-1, queued)
	}
	if got := d.Unsent(); got != queued {
		t.Errorf("Unsent after the close = %d, want %d (the bytes are still queued, in a SEND now)", got, queued)
	}
}
