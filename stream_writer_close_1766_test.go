package celeris

import (
	"context"
	"errors"
	"slices"
	"testing"
	"unsafe"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#1766: what a StreamWriter does after a Close that returned nil, at the
// Context level with recording writers (the end-to-end cells, on the wire, are
// in internal/swclose1766test).

// A StreamWriter stays in its 80-byte class (compile-time pin: a size over 80
// makes the array length negative; before_send_test.go's TestStreamWriterSize
// holds the same at run time) and the Context's streamWriter word keeps its
// place: it became an atomic.Pointer in place, so the Context is the size and
// the offsets it had on main 2c937fdf (1672 bytes, streamWriter at 616).
var _ [80 - unsafe.Sizeof(StreamWriter{})]byte

// The Context pins, both directions at compile time (a size or offset other
// than main's makes one of the two array lengths negative), so that a linux
// vet or build of the package checks them for amd64 and arm64 too, not only a
// run on the machine that happens to run the tests.
var (
	zeroContext1766 Context

	_ [1672 - unsafe.Sizeof(zeroContext1766)]byte
	_ [unsafe.Sizeof(zeroContext1766) - 1672]byte
	_ [616 - unsafe.Offsetof(zeroContext1766.streamWriter)]byte
	_ [unsafe.Offsetof(zeroContext1766.streamWriter) - 616]byte
	_ [80 - unsafe.Sizeof(StreamWriter{})]byte
	_ [unsafe.Sizeof(StreamWriter{}) - 80]byte
)

func TestStreamWriterAndContextLayout1766(t *testing.T) {
	var c Context
	if n := unsafe.Sizeof(StreamWriter{}); n != 80 {
		t.Errorf("StreamWriter is %d bytes, want 80", n)
	}
	if n := unsafe.Sizeof(c.streamWriter); n != 8 {
		t.Errorf("Context.streamWriter is %d bytes, want 8", n)
	}
	if n, off, off2 := unsafe.Sizeof(c), unsafe.Offsetof(c.streamWriter), unsafe.Offsetof(c.streamTakenOnly); n != 1672 || off != 616 || off2 != 624 {
		t.Errorf("Context is %d bytes with streamWriter at %d and streamTakenOnly at %d, want 1672, 616 and 624 (main 2c937fdf)", n, off, off2)
	}
}

// closer1766 is a streamer that records what reaches the engine and answers the
// engine-side queries of StreamWriter (Unsent, WaitDrain, abortWrite,
// abortedByUs) with values a test can tell apart from the refused answers.
type closer1766 struct {
	recordingStreamer835
	closeErr error
	aborts   int
}

var errWaitDrain1766 = errors.New("engine WaitDrain answer")

func (c *closer1766) Close(s *stream.Stream) error {
	if c.closeErr != nil {
		return c.closeErr
	}
	return c.recordingStreamer835.Close(s)
}
func (c *closer1766) UnsentUse(*stream.Stream, uint64) int { return 7 }
func (c *closer1766) WaitDrainUse(context.Context, *stream.Stream, uint64, int) error {
	return errWaitDrain1766
}
func (c *closer1766) AbortWrite(*stream.Stream, uint64)      { c.aborts++ }
func (c *closer1766) AbortReset(*stream.Stream, uint64) bool { return true }

var (
	_ stream.DrainStreamer      = (*closer1766)(nil)
	_ stream.WriteAborter       = (*closer1766)(nil)
	_ stream.AbortResetReporter = (*closer1766)(nil)
)

func newCloser1766(t *testing.T) (*Context, *closer1766) {
	t.Helper()
	s, _ := newTestStream("GET", "/")
	t.Cleanup(s.Release)
	rec := &closer1766{}
	s.ResponseWriter = rec
	c := acquireContext(s)
	t.Cleanup(func() { releaseContext(c) })
	return c, rec
}

// After a Close that returned nil: Write returns (len, nil) and counts it, Flush
// and a second Close return nil, WriteHeader returns ErrStreamEnded, and nothing
// reaches the engine. A writer taken afterwards is the same. Engine-side queries
// still answer from the engine (not refused).
func TestStreamWriterClosedReturns1766(t *testing.T) {
	c, rec := newCloser1766(t)
	sw := c.StreamWriter()
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if n, err := sw.Write([]byte("first")); n != 5 || err != nil {
		t.Fatal(n, err)
	}
	drainBefore := sw.WaitDrain(context.Background(), 0)
	if err := sw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want := []string{"WriteHeader 200", "Write first", "Close"}
	check := func(who string, w *StreamWriter) {
		t.Helper()
		before := w.BytesWritten()
		if n, err := w.Write([]byte("late")); n != 4 || err != nil {
			t.Errorf("%s: Write after Close = (%d, %v), want (4, nil)", who, n, err)
		}
		if got := w.BytesWritten() - before; got != 4 {
			t.Errorf("%s: BytesWritten grew by %d, want 4", who, got)
		}
		if n, err := w.Write(nil); n != 0 || err != nil {
			t.Errorf("%s: empty Write after Close = (%d, %v)", who, n, err)
		}
		if err := w.Flush(); err != nil {
			t.Errorf("%s: Flush after Close = %v, want nil", who, err)
		}
		if err := w.Close(); err != nil {
			t.Errorf("%s: second Close = %v, want nil", who, err)
		}
		if err := w.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("%s: WriteHeader after Close = %v, want ErrStreamEnded", who, err)
		}
		if !slices.Equal(rec.streamed, want) {
			t.Errorf("%s: the engine saw %v, want %v", who, rec.streamed, want)
		}
		// The queries that are not refusals.
		if got := w.Unsent(); got != 7 {
			t.Errorf("%s: Unsent after Close = %d, want the engine's 7", who, got)
		}
		if err := w.WaitDrain(context.Background(), 0); !errors.Is(err, errWaitDrain1766) || !errors.Is(drainBefore, errWaitDrain1766) {
			t.Errorf("%s: WaitDrain after Close = %v (before Close %v), want the engine's answer both times", who, err, drainBefore)
		}
		if !w.abortedByUs() {
			t.Errorf("%s: abortedByUs after Close = false, want the engine's true", who)
		}
		aborts := rec.aborts
		w.abortWrite()
		if rec.aborts != aborts+1 {
			t.Errorf("%s: abortWrite after Close did not reach the engine", who)
		}
	}
	check("the closed writer", sw)
	sw2 := c.StreamWriter()
	if sw2 == nil {
		t.Fatal("StreamWriter after Close returned nil")
	}
	check("a writer taken after Close", sw2)
}

// A Close that returns an error ends nothing: the writer is not closed, and the
// engine sees the next calls.
func TestStreamWriterCloseErrorDoesNotClose1766(t *testing.T) {
	c, rec := newCloser1766(t)
	sw := c.StreamWriter()
	boom := errors.New("engine refused the close")
	rec.closeErr = boom
	if err := sw.Close(); !errors.Is(err, boom) {
		t.Fatalf("Close: %v", err)
	}
	if sw.refused.Load() != nil {
		t.Fatal("a Close that returned an error stored a refusal")
	}
	rec.closeErr = nil
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatalf("WriteHeader after a failed Close: %v", err)
	}
	if !slices.Equal(rec.streamed, []string{"WriteHeader 200"}) {
		t.Fatalf("the engine saw %v", rec.streamed)
	}
}

// A closed use token writer (HTTP/2 style) is the same.
func TestStreamWriterClosedReturnsWithUseToken1766(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	u := &useStreamer{}
	s.ResponseWriter = u
	c := acquireContext(s)
	defer releaseContext(c)
	sw := c.StreamWriter()
	if sw.use == nil {
		t.Fatal("want a writer with a use token")
	}
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if err := sw.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := sw.Write([]byte("late")); n != 4 || err != nil {
		t.Errorf("Write = (%d, %v)", n, err)
	}
	if err := sw.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
		t.Errorf("WriteHeader = %v", err)
	}
	if !slices.Equal(u.streamed, []string{"WriteHeader 200", "Close"}) {
		t.Errorf("the engine saw %v", u.streamed)
	}
}

// (d) After the request has ended (what the release does, endStreamWriters),
// every call on a writer that was closed returns ErrStreamEnded and sends
// nothing: the ended-request sentence wins over the closed one. While the
// request lasts they returned nil. A writer a before-send function refused keeps
// its own error.
func TestStreamWriterClosedWriterAfterTheHandlerReturned1766(t *testing.T) {
	c, rec := newCloser1766(t)
	sw := c.StreamWriter()
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if err := sw.Close(); err != nil {
		t.Fatal(err)
	}
	sw2 := c.StreamWriter() // the same writer: head, closed
	if _, err := sw2.Write([]byte("while the request lasts")); err != nil {
		t.Fatalf("Write while the request lasts: %v", err)
	}
	// A refused writer of the request, with its own error.
	boom := errors.New("before-send refusal")
	other := &StreamWriter{streamer: rec, ctx: c, prev: sw}
	other.refused.Store(&boom)
	c.streamWriter.Store(other)

	c.endStreamWriters() // the handler returned

	sent := slices.Clone(rec.streamed)
	for _, w := range []*StreamWriter{sw, sw2} {
		if n, err := w.Write([]byte("late")); n != 0 || !errors.Is(err, ErrStreamEnded) {
			t.Errorf("Write after the handler returned = (%d, %v), want (0, ErrStreamEnded)", n, err)
		}
		if err := w.Flush(); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("Flush after the handler returned = %v", err)
		}
		if err := w.Close(); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("Close after the handler returned = %v", err)
		}
		if err := w.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("WriteHeader after the handler returned = %v", err)
		}
		if w.Unsent() != 0 || w.abortedByUs() {
			t.Errorf("an ended writer answers Unsent/abortedByUs from the engine")
		}
	}
	if err := other.Close(); !errors.Is(err, boom) {
		t.Errorf("a before-send refusal was replaced: %v", err)
	}
	if !slices.Equal(rec.streamed, sent) {
		t.Errorf("calls after the handler returned reached the engine: %v", rec.streamed[len(sent):])
	}
}

// (f) Close walks the chain from the Context's head: a writer taken BEFORE the
// Close, on the same request, is refused by the Close of another one, whichever
// order; a writer taken after is born closed even if the head did not hold the
// closed value.
func TestStreamWriterCloseRefusesTheOtherWritersOfTheRequest1766(t *testing.T) {
	for _, closeOlder := range []bool{false, true} {
		name := map[bool]string{false: "newer closes", true: "older closes"}[closeOlder]
		t.Run(name, func(t *testing.T) {
			c, rec := newCloser1766(t)
			older := c.StreamWriter()
			// A second writer on the same request, taken while the first is not
			// refused: a new one, linked ahead of it.
			newer := c.StreamWriter()
			if newer == older || newer.prev != older {
				t.Fatalf("want a second writer linked ahead of the first")
			}
			closer, other := newer, older
			if closeOlder {
				closer, other = older, newer
			}
			if err := closer.WriteHeader(200, nil); err != nil {
				t.Fatal(err)
			}
			if err := closer.Close(); err != nil {
				t.Fatal(err)
			}
			if other.refused.Load() != errClosed {
				t.Fatalf("the other writer of the request holds %v, want errClosed", other.refused.Load())
			}
			if n, err := other.Write([]byte("late")); n != 4 || err != nil {
				t.Errorf("Write on the other writer = (%d, %v), want (4, nil)", n, err)
			}
			if err := other.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
				t.Errorf("WriteHeader on the other writer = %v", err)
			}
			if !slices.Equal(rec.streamed, []string{"WriteHeader 200", "Close"}) {
				t.Errorf("the engine saw %v", rec.streamed)
			}
		})
	}

	t.Run("born closed down the chain", func(t *testing.T) {
		c, rec := newCloser1766(t)
		first := c.StreamWriter()
		second := c.StreamWriter()
		// An older writer holds errClosed, the head does not (a Close that raced
		// the head's take).
		first.refused.Store(errClosed)
		third := c.StreamWriter()
		if third == second || third.refused.Load() != errClosed || third.prev != second {
			t.Fatalf("want a new head, born closed and linked ahead of the old head: %v", third.refused.Load())
		}
		if n, err := third.Write([]byte("late")); n != 4 || err != nil {
			t.Errorf("Write on a writer born closed = (%d, %v)", n, err)
		}
		if err := third.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("WriteHeader = %v", err)
		}
		if len(rec.streamed) != 0 {
			t.Errorf("the engine saw %v", rec.streamed)
		}
		c.endStreamWriters()
		if err := third.Close(); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("a writer born closed after the request ended: Close = %v", err)
		}
	})
}

// (e) A late Close, from a goroutine that kept the writer past its handler,
// does not refuse the next request's writers: the writer holds errStreamEnded
// since the release, so Close returns it at once; and the walk itself ignores a
// writer that is not in the Context's chain.
func TestStreamWriterLateCloseAfterReuseLeavesTheNextRequestAlone1766(t *testing.T) {
	c, _ := newCloser1766(t)
	stale := c.StreamWriter()
	if err := stale.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	c.endStreamWriters() // the release of the first request
	c.streamWriter.Store(nil)

	// The next request on the same Context takes its writer.
	next := c.StreamWriter()
	if next == stale || next == nil {
		t.Fatal("want a new writer for the next request")
	}
	if err := stale.Close(); !errors.Is(err, ErrStreamEnded) {
		t.Fatalf("a late Close = %v, want ErrStreamEnded", err)
	}
	if next.refused.Load() != nil {
		t.Fatalf("a late Close of the previous request's writer refused the next request's: %v", next.refused.Load())
	}
	// And the walk, called as a Close that passed the refusal check would.
	fresh := &StreamWriter{ctx: c}
	c.closeWriters(fresh)
	if next.refused.Load() != nil {
		t.Fatalf("closeWriters of a writer outside the chain refused the next request's writer: %v", next.refused.Load())
	}
	if fresh.refused.Load() != errClosed {
		t.Fatal("the closing writer itself is closed")
	}
}
