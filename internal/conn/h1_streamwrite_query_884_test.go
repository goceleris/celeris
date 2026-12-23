package conn

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// fakeQuery884 is an engine's write-error query with a limit on what is
// staged: it refuses what would take the staged bytes past limit, like the
// engines' pre-Detach query (celeris#884 item 45, #885 item 30), and reports a
// closed conn once closed is set.
type fakeQuery884 struct {
	staged *int
	limit  int
	closed bool
	asked  []int
}

func (q *fakeQuery884) StreamWriteErr(n int) error {
	q.asked = append(q.asked, n)
	if q.closed {
		return ErrConnClosed
	}
	if *q.staged+n > q.limit {
		return ErrWriteRefused
	}
	return nil
}

// The adapter asks the query with the size of the chunk before it stages it,
// stages nothing a refusal covers, and keeps the refusal for the rest of the
// response; WriteHeader starts the next one.
func TestH1StreamWriteQuery884(t *testing.T) {
	var out bytes.Buffer
	staged := 0
	q := &fakeQuery884{staged: &staged, limit: 100}
	a := &h1ResponseAdapter{write: func(p []byte) { out.Write(p); staged += len(p) }, keepAlive: true, writeErr: q}
	var s *stream.Stream

	// Chunked framing of 40 bytes: "28\r\n", the data, "\r\n" = 46.
	if err := a.Write(s, make([]byte, 40)); err != nil {
		t.Fatalf("a chunk under the limit: %v", err)
	}
	if got := q.asked; len(got) != 2 || got[0] != 46 || got[1] != 0 {
		t.Fatalf("the query was asked %v, want [46 0]: the framed size before staging, then the state after the hook", got)
	}
	if staged != 46 {
		t.Fatalf("staged %d bytes, want 46", staged)
	}

	// 46 + 60 + framing > 100: refused, and nothing of it is staged.
	err := a.Write(s, make([]byte, 60))
	if !errors.Is(err, ErrWriteRefused) {
		t.Fatalf("a chunk over the limit: %v, want ErrWriteRefused", err)
	}
	if staged != 46 {
		t.Fatalf("a refused chunk was staged: %d bytes, want 46", staged)
	}

	// The refusal is kept: a smaller chunk that would fit is not staged
	// behind the gap, and Flush and Close report it.
	asked := len(q.asked)
	if err := a.Write(s, []byte("x")); !errors.Is(err, ErrWriteRefused) {
		t.Fatalf("a Write after a refusal: %v", err)
	}
	if err := a.Flush(s); !errors.Is(err, ErrWriteRefused) {
		t.Fatalf("Flush after a refusal: %v", err)
	}
	if err := a.Close(s); !errors.Is(err, ErrWriteRefused) {
		t.Fatalf("Close after a refusal: %v", err)
	}
	if staged != 46 {
		t.Fatalf("writes after a refusal were staged: %d bytes, want 46", staged)
	}
	if len(q.asked) != asked {
		t.Fatalf("the engine was asked %d more times after the refusal, want none: the adapter keeps the answer", len(q.asked)-asked)
	}

	// The next response starts clean.
	staged, out = 0, bytes.Buffer{}
	if err := a.WriteHeader(s, 200, nil); err != nil {
		t.Fatalf("WriteHeader of the next response: %v", err)
	}
	if err := a.Write(s, []byte("ok")); err != nil {
		t.Fatalf("a Write of the next response: %v", err)
	}

	// A conn that has been torn down: a Flush before Detach asks nothing and
	// reports nothing (no call has latched an error), and the next Write
	// reports it and stages nothing.
	q.closed = true
	before, asked := staged, len(q.asked)
	if err := a.Flush(s); err != nil || len(q.asked) != asked {
		t.Fatalf("Flush on a closed conn before Detach: %v after %d queries, want nil and none", err, len(q.asked)-asked)
	}
	if err := a.Write(s, []byte("late")); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("Write on a closed conn: %v", err)
	}
	if staged != before {
		t.Fatalf("a Write on a closed conn was staged")
	}
}

// Before Detach a Flush returns only the error an earlier Write or Close
// latched and asks the engine nothing, so a close the engine made since the last
// Write is reported by the next Write or Close, and the gate is never taken.
func TestH1FlushBeforeDetachAsksNoQuery1583(t *testing.T) {
	staged := 0
	q := &fakeQuery884{staged: &staged, limit: 100}
	a := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q}
	flushQuietly := func(want error) {
		t.Helper()
		asked := len(q.asked)
		if err := a.Flush(nil); !errors.Is(err, want) {
			t.Fatalf("Flush = %v, want %v", err, want)
		}
		if len(q.asked) != asked || a.gate.Load() != 0 {
			t.Fatalf("Flush asked %d queries and left the gate at %#x, want none and 0", len(q.asked)-asked, a.gate.Load())
		}
	}

	flushQuietly(nil)
	if err := a.Write(nil, make([]byte, 40)); err != nil {
		t.Fatal(err)
	}
	flushQuietly(nil)
	if err := a.Write(nil, make([]byte, 60)); !errors.Is(err, ErrWriteRefused) {
		t.Fatalf("a chunk over the limit: %v", err)
	}
	flushQuietly(ErrWriteRefused) // the refusal is latched

	// The engine closes the conn: Flush does not see it, Close does.
	// (A response under way: a Close with no WriteHeader has nothing to stage and
	// asks nothing, celeris#1766; the answer to it is AnswerEmptyOnClose's.)
	a = &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q, streamBegun: true, streamOpen: true, streamDeclared: -1}
	q.closed = true
	flushQuietly(nil)
	if err := a.Close(nil); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("Close on a closed conn: %v, want ErrConnClosed", err)
	}
	flushQuietly(ErrConnClosed) // and it is latched now

	// A Flush does not take the gate: while a Detach holds the adapter (the
	// closing bit set), a call that counted itself would wait for the swap, and
	// this one returns at once.
	h := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q}
	h.holdStream()
	flushed := make(chan error, 1)
	go func() { flushed <- h.Flush(nil) }()
	select {
	case err := <-flushed:
		if err != nil {
			t.Errorf("Flush during a hold: %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("Flush waited for the hold to end: it takes the gate")
	}
	h.releaseStream(false)

	// After Detach the same Flush does ask the new query: it returns the close
	// and latches it, so the next Flush returns it without asking again.
	dq := &fakeQuery884{staged: &staged, limit: 100}
	d := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q}
	d.holdStream()
	d.switchStream(func(p []byte) { staged += len(p) }, dq)
	d.releaseStream(true)
	if err := d.Flush(nil); err != nil || len(dq.asked) != 1 {
		t.Fatalf("Flush after Detach on a healthy conn: %v after %d queries, want nil and one", err, len(dq.asked))
	}
	dq.closed = true
	if err := d.Flush(nil); !errors.Is(err, ErrConnClosed) || len(dq.asked) != 2 {
		t.Fatalf("Flush after Detach on a closed conn: %v after %d queries, want ErrConnClosed and two in all", err, len(dq.asked))
	}
	if err := d.Flush(nil); !errors.Is(err, ErrConnClosed) || len(dq.asked) != 2 {
		t.Fatalf("second Flush after Detach: %v after %d queries, want the latched ErrConnClosed and no new query", err, len(dq.asked))
	}
}

// The last chunk is asked for like any other write, so the edge is exact: a
// response that fits with the last chunk is closed, one that does not stages
// nothing of it and Close reports the refusal (a Close never stages bytes and
// reports them refused), and a head that does not fit is not staged.
func TestH1StreamCloseEdge884(t *testing.T) {
	for _, tc := range []struct {
		name   string
		staged int // bytes staged before Close, of a limit of 100
		ok     bool
	}{{"last chunk fits exactly", 95, true}, {"one byte over", 96, false}, {"far over", 100, false}} {
		t.Run(tc.name, func(t *testing.T) {
			staged := tc.staged
			q := &fakeQuery884{staged: &staged, limit: 100}
			// A response under way (its head was sent, the body is open): a Close with no
			// WriteHeader before it answers with the empty 200 instead of the last chunk
			// (celeris#1766), which TestH1CloseBeforeHead1766 covers.
			a := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q, streamBegun: true, streamOpen: true, streamDeclared: -1}
			err := a.Close(nil)
			if tc.ok {
				if err != nil || staged != 100 {
					t.Fatalf("Close = %v with %d staged, want nil and 100", err, staged)
				}
				if got := q.asked; len(got) != 2 || got[0] != 5 || got[1] != 0 {
					t.Fatalf("the query was asked %v, want [5 0]: the last chunk's size before staging, then the state", got)
				}
				return
			}
			if !errors.Is(err, ErrWriteRefused) {
				t.Fatalf("Close = %v, want ErrWriteRefused", err)
			}
			if staged != tc.staged {
				t.Fatalf("a refused Close staged %d bytes", staged-tc.staged)
			}
		})
	}
	t.Run("head", func(t *testing.T) {
		staged := 0
		q := &fakeQuery884{staged: &staged, limit: 10}
		a := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q}
		if err := a.WriteHeader(nil, 200, nil); !errors.Is(err, ErrWriteRefused) || staged != 0 {
			t.Fatalf("a head over the limit: %v with %d staged, want ErrWriteRefused and 0", err, staged)
		}
	})
}
