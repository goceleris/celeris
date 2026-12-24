package celeris

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#1766: what a StreamWriter does after a Close that returned nil, at the
// Context level with recording writers (the end-to-end cells, on the wire, are
// in internal/swclose1766test).

// A StreamWriter stays in its 80-byte class (compile-time pin: a size over 80
// makes the array length negative; before_send_test.go's TestStreamWriterSize
// holds the same at run time) and the Context keeps the size and the offsets it
// had on main 0f0ca768 (1672 bytes, streamWriter, a plain pointer as on main, at
// 616).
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
		t.Errorf("Context is %d bytes with streamWriter at %d and streamTakenOnly at %d, want 1672, 616 and 624 (main 0f0ca768)", n, off, off2)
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
	if sw2 == nil || sw2 == sw {
		t.Fatalf("StreamWriter after Close returned %p, want a writer of its own (the closed one is %p)", sw2, sw)
	}
	if sw2.refused.Load() != errClosed || sw2.prev != sw {
		t.Fatalf("the writer taken after Close holds %v with prev %p, want errClosed and the closed writer", sw2.refused.Load(), sw2.prev)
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
	sw2 := c.StreamWriter() // a writer of its own, born closed, linked ahead of sw
	if sw2 == sw {
		t.Fatal("want a writer of its own after Close")
	}
	if _, err := sw2.Write([]byte("while the request lasts")); err != nil {
		t.Fatalf("Write while the request lasts: %v", err)
	}
	// A refused writer of the request, with its own error, at the head.
	boom := errors.New("before-send refusal")
	other := &StreamWriter{streamer: rec, ctx: c, prev: sw2}
	other.refused.Store(&boom)
	c.streamWriter = other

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
		if third == first || third == second || third.refused.Load() != errClosed || third.prev != second {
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
	c.streamWriter = nil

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

// Three writers of one request: two taken before the Close, one after. The Close
// of the first closes the second; the third is born closed, a writer of its own,
// linked ahead of the others; none of them sends anything the engine sees but the
// first's own calls; and the request's end reaches all three.
func TestStreamWriterThreeWritersOneClose1766(t *testing.T) {
	c, rec := newCloser1766(t)
	sw1 := c.StreamWriter()
	sw2 := c.StreamWriter()
	if sw2 == sw1 || sw2.prev != sw1 {
		t.Fatal("want a second writer linked ahead of the first")
	}
	if err := sw1.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if err := sw1.Close(); err != nil {
		t.Fatal(err)
	}
	sw3 := c.StreamWriter()
	if sw3 == sw1 || sw3 == sw2 || sw3.prev != sw2 {
		t.Fatalf("want a third writer linked ahead of the second (sw3 %p sw2 %p prev %p)", sw3, sw2, sw3.prev)
	}
	all := []*StreamWriter{sw1, sw2, sw3}
	for i, w := range all {
		if r := w.refused.Load(); r != errClosed {
			t.Errorf("writer %d holds %v, want errClosed", i+1, r)
		}
		if n, err := w.Write([]byte("late")); n != 4 || err != nil {
			t.Errorf("writer %d: Write after Close = (%d, %v), want (4, nil)", i+1, n, err)
		}
		if err := w.Flush(); err != nil {
			t.Errorf("writer %d: Flush = %v", i+1, err)
		}
		if err := w.Close(); err != nil {
			t.Errorf("writer %d: Close = %v", i+1, err)
		}
		if err := w.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("writer %d: WriteHeader = %v", i+1, err)
		}
	}
	if !slices.Equal(rec.streamed, []string{"WriteHeader 200", "Close"}) {
		t.Errorf("the engine saw %v", rec.streamed)
	}
	if c.streamWriter != sw3 {
		t.Error("the born-closed writer is not the head of the chain")
	}
	c.endStreamWriters()
	for i, w := range all {
		if err := w.Close(); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("writer %d after the handler returned: Close = %v, want ErrStreamEnded", i+1, err)
		}
	}
}

// emptyCloser1766 is the native HTTP/1 writer's part of the Close answer: it
// implements stream.EmptyAnswerCloser as the adapter does (not begun: record the
// answer and mark the response begun; begun: false) and records what it was given.
type emptyCloser1766 struct {
	closer1766
	begun   bool
	head    bool // a HEAD request: Write stages nothing
	staged  int  // body bytes staged, the adapter's streamWritten
	swapped bool // the writer is on the detached side of its connection (the stream gate has swapped)
	answers []emptyAnswer1766

	takenCalls   int // ResponseTaken: once per request, at its first take
	pendingCalls int // AnswerPending: the cheap question every Close asks
	answerCalls  int // AnswerEmptyOnClose: the answer, built and written
}

type emptyAnswer1766 struct {
	status    int
	headers   [][2]string
	closeConn bool
}

func (e *emptyCloser1766) NeedsEmptyAnswer() {}
func (e *emptyCloser1766) WriteHeader(s *stream.Stream, status int, h [][2]string) error {
	e.begun = true
	e.staged = 0
	return e.closer1766.WriteHeader(s, status, h)
}
func (e *emptyCloser1766) ResponseTaken() { e.takenCalls++; e.staged = 0 }

// Write counts the body bytes it stages, as the adapter's chunk path does
// (streamWritten), and WriteHeader starts the count again; a HEAD response stages
// nothing (the adapter's Write returns nil for it).
func (e *emptyCloser1766) Write(s *stream.Stream, data []byte) error {
	if !e.head {
		e.staged += len(data)
	}
	return e.closer1766.Write(s, data)
}

func (e *emptyCloser1766) AnswerPending() (pending, detached bool) {
	e.pendingCalls++
	// As the adapter: not begun and no byte of the response staged.
	return !e.begun && e.staged == 0, e.swapped
}
func (e *emptyCloser1766) AnswerEmptyOnClose(_ *stream.Stream, status int, h [][2]string, closeConn bool) (bool, error) {
	e.answerCalls++
	if e.begun || e.staged != 0 {
		return false, nil
	}
	e.begun = true
	e.answers = append(e.answers, emptyAnswer1766{status, slices.Clone(h), closeConn || e.swapped})
	return true, nil
}

var _ stream.EmptyAnswerCloser = (*emptyCloser1766)(nil)

func newEmptyCloser1766(t *testing.T, method string) (*Context, *emptyCloser1766) {
	t.Helper()
	s, _ := newTestStream(method, "/")
	t.Cleanup(s.Release)
	rec := &emptyCloser1766{head: method == "HEAD"}
	s.ResponseWriter = rec
	c := acquireContext(s)
	t.Cleanup(func() { releaseContext(c) })
	return c, rec
}

func hasHeader1766(h [][2]string, k, v string) bool {
	return slices.Contains(h, [2]string{k, v})
}

// A Close before any WriteHeader on the native HTTP/1 writer is answered with the
// empty answer of the handler-return path: status 200 recorded, the headers the
// handler (middleware) set, content-length 0 (a HEAD keeps the size the handler
// declared); the engine's own Close is not called for it; a second Close sends
// nothing more.
func TestStreamWriterCloseBeforeHeadAnswersLikeTheHandlerReturn1766(t *testing.T) {
	t.Run("GET: headers, content-length 0, status 200", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		c.SetHeader("x-mw", "1")
		c.SetHeader("content-length", "42") // dropped: two framings differ
		c.statusCode = 500                  // what a failed earlier step left behind
		sw := c.StreamWriter()
		if err := sw.Close(); err != nil {
			t.Fatal(err)
		}
		if len(rec.answers) != 1 {
			t.Fatalf("answers %v, want one", rec.answers)
		}
		a := rec.answers[0]
		if a.status != 200 || a.closeConn || !hasHeader1766(a.headers, "x-mw", "1") || !hasHeader1766(a.headers, "content-length", "0") || hasHeader1766(a.headers, "content-length", "42") {
			t.Errorf("the answer is %+v, want 200 with x-mw and content-length 0, no connection close", a)
		}
		if c.StatusCode() != 200 {
			t.Errorf("c.StatusCode() = %d after the answer, want 200 (what the logger and metrics record)", c.StatusCode())
		}
		if len(rec.streamed) != 0 {
			t.Errorf("the engine's Close ran as well: %v", rec.streamed)
		}
		if err := sw.Close(); err != nil || len(rec.answers) != 1 || len(rec.streamed) != 0 {
			t.Errorf("a second Close = %v, answers %d, engine %v", err, len(rec.answers), rec.streamed)
		}
		if n, err := sw.Write([]byte("late")); n != 4 || err != nil {
			t.Errorf("Write after the answer = (%d, %v)", n, err)
		}
	})
	t.Run("HEAD keeps the declared content-length", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "HEAD")
		c.SetHeader("content-length", "42")
		if err := c.StreamWriter().Close(); err != nil {
			t.Fatal(err)
		}
		if len(rec.answers) != 1 || !hasHeader1766(rec.answers[0].headers, "content-length", "42") || hasHeader1766(rec.answers[0].headers, "content-length", "0") {
			t.Errorf("answers %v, want one with the declared content-length 42", rec.answers)
		}
	})
	t.Run("a response written before the take is not answered again", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		if err := c.String(200, "x"); err != nil {
			t.Fatal(err)
		}
		sw := c.StreamWriter()
		if err := sw.Close(); err != nil {
			t.Fatal(err)
		}
		if len(rec.answers) != 0 {
			t.Errorf("a Close after a whole response was answered: %v", rec.answers)
		}
	})
	t.Run("a begun response is closed the ordinary way", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		sw := c.StreamWriter()
		if err := sw.WriteHeader(200, nil); err != nil {
			t.Fatal(err)
		}
		if err := sw.Close(); err != nil {
			t.Fatal(err)
		}
		if len(rec.answers) != 0 || !slices.Equal(rec.streamed, []string{"WriteHeader 200", "Close"}) {
			t.Errorf("answers %v, engine %v, want none and the ordinary Close", rec.answers, rec.streamed)
		}
	})
	// celeris#1770: a Flush sends the implicit 200 head, as net/http's does, so
	// the response has begun and the Close ends it the ordinary way.
	t.Run("after a Flush the response has begun and is closed", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		sw := c.StreamWriter()
		if err := sw.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := sw.Close(); err != nil || len(rec.answers) != 0 || !slices.Equal(rec.streamed, []string{"WriteHeader 200", "Flush", "Close"}) {
			t.Errorf("Close = %v, answers %v, engine %v, want no answer and the ordinary Close", err, rec.answers, rec.streamed)
		}
	})
	t.Run("a writer that is not the native HTTP/1 one is not answered here", func(t *testing.T) {
		c, rec := newCloser1766(t)
		if err := c.StreamWriter().Close(); err != nil || !slices.Equal(rec.streamed, []string{"Close"}) {
			t.Errorf("Close = %v, engine %v", err, rec.streamed)
		}
	})
}

// A detached native HTTP/1 connection serves one response: the answer of a Close
// before the head carries Connection: close; and a done() that comes after the
// handler's return (handlerReturned here) and finds the response
// not begun (the StreamWriter taken, nothing sent) writes the empty answer once,
// with Connection: close, and records 200; a writer that began its response, one
// whose Close answered, and a detached Context that took no writer (the WebSocket
// upgrade writes its own bytes) get nothing from done().
func TestStreamWriterDetachedAnswerOnClose1766(t *testing.T) {
	t.Run("Close answers with connection close", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		sw := c.StreamWriter()
		done := c.Detach()
		rec.swapped = true // what Detach's hook does to the adapter's gate
		c.statusCode = 500
		if err := sw.Close(); err != nil {
			t.Fatal(err)
		}
		done()
		if len(rec.answers) != 1 || !rec.answers[0].closeConn {
			t.Errorf("answers %+v, want one with closeConn", rec.answers)
		}
		// The goroutine of a detached request does not write the Context's status
		// field: the handler goroutine's middleware read it after Next.
		if c.statusCode != 500 {
			t.Errorf("a detached Close wrote c.statusCode = %d", c.statusCode)
		}
	})
	t.Run("done answers a response that never began", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		c.SetHeader("x-mw", "1")
		c.statusCode = 500
		_ = c.StreamWriter()
		done := c.Detach()
		c.handlerReturned()
		done()
		if len(rec.answers) != 1 || !rec.answers[0].closeConn || rec.answers[0].status != 200 || !hasHeader1766(rec.answers[0].headers, "x-mw", "1") {
			t.Errorf("answers %+v, want one empty 200 with the middleware header and closeConn", rec.answers)
		}
		if c.detachSnap == nil || c.detachSnap.status != 200 {
			t.Errorf("the done snapshot records %+v, want status 200", c.detachSnap)
		}
	})
	t.Run("done writes nothing for a response that began", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		sw := c.StreamWriter()
		done := c.Detach()
		c.handlerReturned()
		if err := sw.WriteHeader(200, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := sw.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		done()
		if len(rec.answers) != 0 {
			t.Errorf("done answered a response that began: %+v", rec.answers)
		}
	})
	t.Run("done writes nothing after a Close that answered", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		sw := c.StreamWriter()
		done := c.Detach()
		c.handlerReturned()
		if err := sw.Close(); err != nil {
			t.Fatal(err)
		}
		done()
		if len(rec.answers) != 1 {
			t.Errorf("answers %+v, want the Close's only", rec.answers)
		}
	})
	t.Run("done writes nothing for a detached Context that took no writer", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		done := c.Detach()
		c.handlerReturned()
		done()
		if len(rec.answers) != 0 {
			t.Errorf("done answered a request that took no StreamWriter: %+v", rec.answers)
		}
	})
}

// The common Close, a response that began (an SSE stream, a chunked body), asks the
// writer one cheap question and builds nothing: no answer, no header list (the
// handler's headers are not read), no status write.
func TestStreamWriterCloseOfABegunResponseBuildsNoAnswer1766(t *testing.T) {
	c, rec := newEmptyCloser1766(t, "GET")
	c.SetHeader("x-mw", "1")
	c.statusCode = 500
	sw := c.StreamWriter()
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if err := sw.Close(); err != nil {
		t.Fatal(err)
	}
	if rec.pendingCalls != 1 || rec.answerCalls != 0 || len(rec.answers) != 0 {
		t.Errorf("AnswerPending asked %d times and AnswerEmptyOnClose %d (answers %v), want 1 and 0", rec.pendingCalls, rec.answerCalls, rec.answers)
	}
	if c.statusCode != 500 {
		t.Errorf("a Close of a begun response wrote c.statusCode = %d", c.statusCode)
	}
	// A writer that is not the native HTTP/1 one is not even asked.
	c2, rec2 := newCloser1766(t)
	if err := c2.StreamWriter().Close(); err != nil || !slices.Equal(rec2.streamed, []string{"Close"}) {
		t.Errorf("Close = %v, engine %v", err, rec2.streamed)
	}
}

// A second done() (a misuse, which panics at the close of the channel) writes no
// answer, and neither does a done() that comes after the Context was released
// (and may belong to another request by then): the answer goes into this
// request's connection or nowhere.
func TestStreamWriterDoneAnswersOnlyOnce1766(t *testing.T) {
	t.Run("a second done", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		_ = c.StreamWriter()
		done := c.Detach()
		c.handlerReturned()
		done()
		if len(rec.answers) != 1 {
			t.Fatalf("the first done answered %d times, want 1", len(rec.answers))
		}
		func() {
			defer func() { _ = recover() }() // close of closed channel: the existing misuse
			done()
		}()
		if len(rec.answers) != 1 {
			t.Errorf("a second done answered again: %+v", rec.answers)
		}
	})
	t.Run("a done after the release", func(t *testing.T) {
		c, rec := newEmptyCloser1766(t, "GET")
		_ = c.StreamWriter()
		done := c.Detach()
		c.handlerReturned()
		releaseContext(c) // the Context is back in the pool (or taken by another request)
		done()
		if len(rec.answers) != 0 {
			t.Errorf("a done after the release answered: %+v", rec.answers)
		}
	})
}

// The handler's return answers a native HTTP/1 response that has not begun on the
// wire. A Flush begins it (celeris#1770: it sends the implicit 200 head, as
// net/http's does), so after a Flush there is nothing to answer: the response is
// ended, or cut after an error, by the engine. HandleStream is driven with a
// writer that answers like the adapter.
func TestHandlerReturnAnswersAWriterThatSentNothing1766(t *testing.T) {
	cases := []struct {
		name    string
		handler HandlerFunc
		answers int
		resp    string // WriteResponse calls
		stream  string // streamed calls
	}{
		{"flush then return", func(c *Context) error {
			sw := c.StreamWriter()
			_ = sw.Flush()
			return nil
		}, 0, "", "WriteHeader 200|Flush"},
		{"flush then error", func(c *Context) error {
			sw := c.StreamWriter()
			_ = sw.Flush()
			return errors.New("after a flush")
		}, 0, "", "WriteHeader 200|Flush"},
		{"taken and returned (the unused writer is reclaimed: the handler-return answer as before)", func(c *Context) error {
			_ = c.StreamWriter()
			return nil
		}, 0, "200 ", ""},
		{"head sent then return", func(c *Context) error {
			sw := c.StreamWriter()
			_ = sw.WriteHeader(200, nil)
			_ = sw.Flush()
			return nil
		}, 0, "", "WriteHeader 200|Flush"},
		{"closed (answered at Close)", func(c *Context) error {
			sw := c.StreamWriter()
			_ = sw.Close()
			return nil
		}, 1, "", ""},
		{"written whole then taken", func(c *Context) error {
			_ = c.String(200, "whole")
			sw := c.StreamWriter()
			_ = sw.Flush()
			return nil
		}, 0, "200 whole", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{})
			s.GET("/x", tc.handler)
			adapter := &routerAdapter{server: s}
			st := stream.NewStream(1)
			defer st.Release()
			st.Headers = [][2]string{{":method", "GET"}, {":path", "/x"}, {":scheme", "http"}, {":authority", "localhost"}}
			rw := &emptyCloser1766{}
			st.ResponseWriter = rw
			if err := adapter.HandleStream(context.Background(), st); err != nil {
				t.Fatalf("HandleStream: %v", err)
			}
			if len(rw.answers) != tc.answers || strings.Join(rw.responses, "|") != tc.resp || strings.Join(rw.streamed, "|") != tc.stream {
				t.Errorf("answers %d, responses %q, streamed %q; want %d, %q, %q", len(rw.answers), strings.Join(rw.responses, "|"), strings.Join(rw.streamed, "|"), tc.answers, tc.resp, tc.stream)
			}
			if tc.answers == 1 && len(rw.answers) == 1 && (rw.answers[0].status != 200 || rw.answers[0].closeConn) {
				t.Errorf("the answer is %+v, want an empty 200 on a keep-alive connection", rw.answers[0])
			}
		})
	}
}

// A writer taken after a response that was written whole is born closed (the
// response is over): WriteHeader is ErrStreamEnded, Write (len, nil) and counted,
// Flush and Close nil, and nothing reaches the engine. A second take on a request
// whose first take found nothing written is not this.
func TestStreamWriterTakenAfterAWholeResponseIsClosed1766(t *testing.T) {
	c, rec := newCloser1766(t)
	if err := c.String(200, "whole"); err != nil {
		t.Fatal(err)
	}
	sw := c.StreamWriter()
	if sw == nil || sw.refused.Load() != errClosed {
		t.Fatalf("the writer taken after a whole response holds %v, want errClosed", sw.refused.Load())
	}
	if err := sw.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
		t.Errorf("WriteHeader = %v, want ErrStreamEnded", err)
	}
	if n, err := sw.Write([]byte("y")); n != 1 || err != nil || sw.BytesWritten() != 1 {
		t.Errorf("Write = (%d, %v), BytesWritten %d, want (1, nil) and 1", n, err, sw.BytesWritten())
	}
	if err := sw.Flush(); err != nil {
		t.Errorf("Flush = %v", err)
	}
	if err := sw.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
	if len(rec.streamed) != 0 {
		t.Errorf("the engine saw %v after a whole response", rec.streamed)
	}
	c.endStreamWriters()
	if err := sw.Close(); !errors.Is(err, ErrStreamEnded) {
		t.Errorf("Close after the handler returned = %v, want ErrStreamEnded", err)
	}

	// Not that: two takes of a request that wrote nothing before them.
	c2, rec2 := newCloser1766(t)
	a, b := c2.StreamWriter(), c2.StreamWriter()
	if a.refused.Load() != nil || b.refused.Load() != nil {
		t.Errorf("writers of a request that wrote nothing before the take are closed: %v %v", a.refused.Load(), b.refused.Load())
	}
	_ = rec2
}

// A take on a DETACHED Context after the stream's use has ended (HTTP/2: the
// handler returned) and before done: while the request's writers are closed the
// new one answers as they do (Write nil); when none was closed it is the ended
// writer it always was; after the request ends (done) it is ended like the others.
func TestStreamWriterTakeAfterTheUseEndedOnADetachedContext1766(t *testing.T) {
	newDetached := func(t *testing.T) (*Context, *useStreamer, *StreamWriter, func()) {
		t.Helper()
		s, _ := newTestStream("GET", "/")
		t.Cleanup(s.Release)
		u := &useStreamer{}
		s.ResponseWriter = u
		c := acquireContext(s)
		t.Cleanup(func() { releaseContext(c) })
		sw := c.StreamWriter()
		t.Cleanup(c.Detach())
		return c, u, sw, func() { s.EndUse() }
	}
	t.Run("after a Close", func(t *testing.T) {
		c, u, sw, endUse := newDetached(t)
		if err := sw.WriteHeader(200, nil); err != nil {
			t.Fatal(err)
		}
		if err := sw.Close(); err != nil {
			t.Fatal(err)
		}
		endUse() // the handler returned
		sw2 := c.StreamWriter()
		if sw2 == nil || sw2 == sw || sw2.refused.Load() != errClosed {
			t.Fatalf("the take after the Close holds %v (same writer: %v), want a writer of its own that is closed", sw2.refused.Load(), sw2 == sw)
		}
		if n, err := sw2.Write([]byte("x")); n != 1 || err != nil {
			t.Errorf("Write on the take after the Close = (%d, %v), want (1, nil)", n, err)
		}
		if err := sw2.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("WriteHeader = %v, want ErrStreamEnded", err)
		}
		if !slices.Equal(u.streamed, []string{"WriteHeader 200", "Close"}) {
			t.Errorf("the engine saw %v", u.streamed)
		}
		c.endStreamWriters() // done: the request ends
		for i, w := range []*StreamWriter{sw, sw2} {
			if n, err := w.Write([]byte("x")); n != 0 || !errors.Is(err, ErrStreamEnded) {
				t.Errorf("writer %d after done: Write = (%d, %v), want (0, ErrStreamEnded)", i+1, n, err)
			}
		}
	})
	t.Run("without a Close", func(t *testing.T) {
		c, _, _, endUse := newDetached(t)
		endUse()
		sw2 := c.StreamWriter()
		if n, err := sw2.Write([]byte("x")); n != 0 || !errors.Is(err, ErrStreamEnded) {
			t.Errorf("Write = (%d, %v), want (0, ErrStreamEnded)", n, err)
		}
	})
}

// The common Close of a response that began and wrote bytes (an SSE stream, a
// chunked body) asks the writer nothing: bytesWritten is not zero, so there is no
// AnswerPending, no answer, no header list; the writer is closed, and the done of
// a detached request with such a writer asks nothing either.
func TestStreamWriterCloseOfAWrittenResponseAsksNothing1766(t *testing.T) {
	c, rec := newEmptyCloser1766(t, "GET")
	c.SetHeader("x-mw", "1")
	sw := c.StreamWriter()
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sw.Write([]byte("part")); err != nil {
		t.Fatal(err)
	}
	if err := sw.Close(); err != nil {
		t.Fatal(err)
	}
	if rec.pendingCalls != 0 || rec.answerCalls != 0 {
		t.Errorf("a Close of a written response asked AnswerPending %d times and AnswerEmptyOnClose %d, want 0 and 0", rec.pendingCalls, rec.answerCalls)
	}
	if sw.refused.Load() != errClosed {
		t.Errorf("the writer holds %v after Close, want errClosed", sw.refused.Load())
	}
	if !slices.Equal(rec.streamed, []string{"WriteHeader 200", "Write part", "Close"}) {
		t.Errorf("the engine saw %v", rec.streamed)
	}
	// The done of a detached request whose writer wrote bytes.
	c2, rec2 := newEmptyCloser1766(t, "GET")
	sw2 := c2.StreamWriter()
	done := c2.Detach()
	if err := sw2.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sw2.Write([]byte("part")); err != nil {
		t.Fatal(err)
	}
	done()
	if rec2.pendingCalls != 0 || len(rec2.answers) != 0 {
		t.Errorf("the done of a written response asked %d times and answered %v, want nothing", rec2.pendingCalls, rec2.answers)
	}
}

// A Close of a response that began, with two writers on the request, refuses the
// other one (the chain walk): the single-writer fast path and the walk give the
// same state, either order, a stale writer outside the chain refuses nothing.
func TestStreamWriterCloseOfABegunResponseWithTwoWriters1766(t *testing.T) {
	for _, closeOlder := range []bool{false, true} {
		t.Run(map[bool]string{false: "newer closes", true: "older closes"}[closeOlder], func(t *testing.T) {
			c, rec := newEmptyCloser1766(t, "GET")
			older := c.StreamWriter()
			newer := c.StreamWriter()
			if older == newer || newer.prev != older {
				t.Fatal("want two writers linked")
			}
			closer, other := newer, older
			if closeOlder {
				closer, other = older, newer
			}
			if err := closer.WriteHeader(200, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := closer.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if err := closer.Close(); err != nil {
				t.Fatal(err)
			}
			if closer.refused.Load() != errClosed || other.refused.Load() != errClosed {
				t.Errorf("closer holds %v, the other writer %v, want errClosed for both", closer.refused.Load(), other.refused.Load())
			}
			if n, err := other.Write([]byte("late")); n != 4 || err != nil {
				t.Errorf("Write on the other writer = (%d, %v), want (4, nil)", n, err)
			}
			if !slices.Equal(rec.streamed, []string{"WriteHeader 200", "Write x", "Close"}) {
				t.Errorf("the engine saw %v", rec.streamed)
			}
		})
	}
	t.Run("single writer equals the walk", func(t *testing.T) {
		// The same one-writer chain twice: closed through closeWriters (the fast
		// path) and through the walk called directly. The outcomes must be equal,
		// and a fast path that left the writer unrefused fails both comparisons.
		fast, _ := newEmptyCloser1766(t, "GET")
		fastW := fast.StreamWriter()
		walk, _ := newEmptyCloser1766(t, "GET")
		walkW := walk.StreamWriter()
		for _, w := range []*StreamWriter{fastW, walkW} {
			if w.refused.Load() != nil || w.prev != nil {
				t.Fatalf("setup: writer holds %v, prev %p", w.refused.Load(), w.prev)
			}
		}
		fast.closeWriters(fastW)
		walk.closeWritersWalk(walkW, walk.streamWriter)
		if fastW.refused.Load() != errClosed {
			t.Errorf("the fast path left the writer holding %v, want errClosed", fastW.refused.Load())
		}
		if walkW.refused.Load() != errClosed {
			t.Errorf("the walk left the writer holding %v, want errClosed", walkW.refused.Load())
		}
		if fastW.refused.Load() != walkW.refused.Load() || fast.streamWriter != fastW || walk.streamWriter != walkW || fastW.prev != walkW.prev {
			t.Errorf("fast path and walk differ: refused %v / %v, head %p / %p, prev %p / %p",
				fastW.refused.Load(), walkW.refused.Load(), fast.streamWriter, walk.streamWriter, fastW.prev, walkW.prev)
		}
		// And through Close, on a begun response.
		c, _ := newEmptyCloser1766(t, "GET")
		only := c.StreamWriter()
		if err := only.WriteHeader(200, nil); err != nil {
			t.Fatal(err)
		}
		if err := only.Close(); err != nil {
			t.Fatal(err)
		}
		if only.refused.Load() != errClosed || c.streamWriter != only || only.prev != nil {
			t.Errorf("single writer: refused %v, head %p, prev %p", only.refused.Load(), c.streamWriter, only.prev)
		}
		// A writer that already holds a refusal keeps it: no store over it.
		boom := errors.New("before-send refusal")
		c2, _ := newEmptyCloser1766(t, "GET")
		w := c2.StreamWriter()
		w.refused.Store(&boom)
		c2.closeWriters(w)
		if r := w.refused.Load(); r == nil || *r != boom {
			t.Errorf("closeWriters replaced a refusal: %v", r)
		}
		// A stale writer outside the chain refuses nothing of the request's.
		c3, _ := newEmptyCloser1766(t, "GET")
		live := c3.StreamWriter()
		stale := &StreamWriter{ctx: c3}
		c3.closeWriters(stale)
		if live.refused.Load() != nil {
			t.Errorf("a stale writer's closeWriters refused the live one: %v", live.refused.Load())
		}
	})
}

// ResponseTaken (the native HTTP/1 writer forgets the body count of its earlier
// response) is called once per request, at its FIRST take, whether or not a
// response was written before it, and not at a second take (a bare chunk the
// first writer staged stays counted).
func TestStreamWriterResponseTakenOncePerRequest1766(t *testing.T) {
	c, rec := newEmptyCloser1766(t, "GET")
	_ = c.StreamWriter()
	_ = c.StreamWriter()
	if rec.takenCalls != 1 {
		t.Errorf("ResponseTaken ran %d times for two takes, want 1", rec.takenCalls)
	}
	c2, rec2 := newEmptyCloser1766(t, "GET")
	if err := c2.String(200, "whole"); err != nil {
		t.Fatal(err)
	}
	_ = c2.StreamWriter()
	if rec2.takenCalls != 1 {
		t.Errorf("ResponseTaken ran %d times for a take after a whole response, want 1", rec2.takenCalls)
	}
	// A request that takes no writer never calls it.
	c3, rec3 := newEmptyCloser1766(t, "GET")
	if err := c3.String(200, "x"); err != nil {
		t.Fatal(err)
	}
	if rec3.takenCalls != 0 {
		t.Errorf("ResponseTaken ran for a request that took no writer")
	}
}

// A Write with no WriteHeader sends the implicit head and then the chunk
// (celeris#1770; the fake counts staged bytes as the adapter's streamWritten):
// nothing of the answer path is added behind it, by the handler's return, a Close
// or a done; a HEAD request stages no body bytes for such a Write.
func TestBareChunkIsNotAnsweredBehindAtTheRoot1766(t *testing.T) {
	for _, method := range []string{"GET", "HEAD"} {
		t.Run(method+"/return", func(t *testing.T) {
			s := New(Config{})
			s.GET("/x", func(c *Context) error {
				sw := c.StreamWriter()
				_, _ = sw.Write([]byte("x"))
				return nil
			})
			s.HEAD("/x", func(c *Context) error {
				sw := c.StreamWriter()
				_, _ = sw.Write([]byte("x"))
				return nil
			})
			adapter := &routerAdapter{server: s}
			st := stream.NewStream(1)
			defer st.Release()
			st.Headers = [][2]string{{":method", method}, {":path", "/x"}, {":scheme", "http"}, {":authority", "localhost"}}
			rw := &emptyCloser1766{head: method == "HEAD"}
			st.ResponseWriter = rw
			if err := adapter.HandleStream(context.Background(), st); err != nil {
				t.Fatal(err)
			}
			if len(rw.answers) != 0 || len(rw.responses) != 0 {
				t.Errorf("%s: an answer was added behind a bare chunk: answers %v, responses %v", method, rw.answers, rw.responses)
			}
			wantStaged := 1
			if method == "HEAD" {
				wantStaged = 0
			}
			if rw.staged != wantStaged {
				t.Errorf("%s: staged %d body bytes, want %d", method, rw.staged, wantStaged)
			}
		})
		t.Run(method+"/close", func(t *testing.T) {
			c, rec := newEmptyCloser1766(t, method)
			sw := c.StreamWriter()
			if _, err := sw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if err := sw.Close(); err != nil {
				t.Fatal(err)
			}
			if len(rec.answers) != 0 {
				t.Errorf("%s: a Close answered behind a bare chunk: %v", method, rec.answers)
			}
			if !slices.Equal(rec.streamed, []string{"WriteHeader 200", "Write x", "Close"}) {
				t.Errorf("%s: the engine saw %v", method, rec.streamed)
			}
		})
		t.Run(method+"/done", func(t *testing.T) {
			c, rec := newEmptyCloser1766(t, method)
			sw := c.StreamWriter()
			done := c.Detach()
			if _, err := sw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			done()
			if len(rec.answers) != 0 {
				t.Errorf("%s: done answered behind a bare chunk: %v", method, rec.answers)
			}
		})
	}
}
