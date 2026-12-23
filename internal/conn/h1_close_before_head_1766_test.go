package conn

import (
	"errors"
	"strings"
	"testing"
)

// celeris#1766: the native HTTP/1 writer's part of a Close made before any
// WriteHeader. StreamWriter.Close builds the empty answer as the handler-return
// path does (status 200, the handler's headers, content-length 0 or the declared
// one for a HEAD) and the adapter writes it through AnswerEmptyOnClose, whole and
// at once, and marks the response ended; the adapter's own Close with no
// WriteHeader stages nothing (not a bare last chunk, which a client reads as the
// start of the next response, and not a second head behind a response that
// another path wrote whole).
func TestH1AnswerEmptyOnClose1766(t *testing.T) {
	for _, tc := range []struct {
		name    string
		head    bool
		headers [][2]string
		want    string // a header line the answer must carry
	}{
		{"GET", false, [][2]string{{"content-length", "0"}}, "content-length: 0\r\n"},
		{"middleware header", false, [][2]string{{"x-mw", "1"}, {"content-length", "0"}}, "x-mw: 1\r\n"},
		{"HEAD keeps the declared size", true, [][2]string{{"content-length", "42"}}, "content-length: 42\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out []byte
			a := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: true, isHEAD: tc.head}
			done, err := a.AnswerEmptyOnClose(nil, 200, tc.headers, false)
			if !done || err != nil {
				t.Fatalf("AnswerEmptyOnClose = %v, %v, want true, nil", done, err)
			}
			got := string(out)
			if !strings.HasPrefix(got, "HTTP/1.1 200 OK\r\n") || !strings.HasSuffix(got, "\r\n\r\n") ||
				!strings.Contains(got, tc.want) || strings.Contains(strings.ToLower(got), "transfer-encoding") ||
				strings.Contains(strings.ToLower(got), "connection: close") || strings.Count(got, "\r\n\r\n") != 1 {
				t.Fatalf("the answer is %q, want one empty 200 head with %q and no connection: close", got, tc.want)
			}
			if !a.streamBegun || a.streamOpen {
				t.Fatalf("after the answer streamBegun=%v streamOpen=%v, want a begun response that is over", a.streamBegun, a.streamOpen)
			}
			n := len(out)
			// A second answer, Close, Write and Flush stage nothing.
			if done, err := a.AnswerEmptyOnClose(nil, 200, tc.headers, false); done || err != nil {
				t.Fatalf("a second AnswerEmptyOnClose = %v, %v, want false, nil", done, err)
			}
			if err := a.Close(nil); err != nil {
				t.Fatalf("Close after the answer: %v", err)
			}
			if err := a.Write(nil, []byte("late")); err != nil {
				t.Fatalf("Write after the answer: %v", err)
			}
			if err := a.Flush(nil); err != nil {
				t.Fatalf("Flush after the answer: %v", err)
			}
			if len(out) != n {
				t.Fatalf("a second answer, Close, Write and Flush staged %q more", out[n:])
			}
		})
	}
}

// Close of the adapter with no WriteHeader and no answer stages nothing: neither
// the bare terminator of main nor a head (the answer is StreamWriter.Close's),
// and a response begun by WriteHeader is closed as before.
func TestH1CloseWithoutHeadStagesNothing1766(t *testing.T) {
	var out []byte
	a := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: true}
	if err := a.Close(nil); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := a.Close(nil); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Close with no WriteHeader staged %q, want nothing", out)
	}
	// With a head: the last chunk, once.
	b := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: true}
	if err := b.WriteHeader(nil, 200, nil); err != nil {
		t.Fatal(err)
	}
	n := len(out)
	if err := b.Close(nil); err != nil || string(out[n:]) != "0\r\n\r\n" {
		t.Fatalf("Close after WriteHeader: %v, staged %q, want the last chunk", err, out[n:])
	}
	if err := b.Close(nil); err != nil || len(out) != n+5 {
		t.Fatalf("second Close staged %q more (%v)", out[n+5:], err)
	}
}

// closeConn (a detached connection serves one response): the answer carries
// Connection: close, as every head of a closing connection does.
func TestH1AnswerEmptyOnCloseClosing1766(t *testing.T) {
	var out []byte
	a := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: true}
	if done, err := a.AnswerEmptyOnClose(nil, 200, [][2]string{{"content-length", "0"}}, true); !done || err != nil {
		t.Fatalf("AnswerEmptyOnClose = %v, %v", done, err)
	}
	if !strings.Contains(string(out), "connection: close\r\n") || a.keepAlive {
		t.Fatalf("staged %q (keepAlive %v), want a connection: close line", out, a.keepAlive)
	}
	// A connection that is closing anyway says so too.
	out = nil
	b := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: false}
	if done, err := b.AnswerEmptyOnClose(nil, 200, [][2]string{{"content-length", "0"}}, false); !done || err != nil {
		t.Fatalf("AnswerEmptyOnClose = %v, %v", done, err)
	}
	if !strings.Contains(string(out), "connection: close\r\n") {
		t.Fatalf("staged %q, want a connection: close line", out)
	}
}

// The refusal arm: an answer that would take the unsent bytes past the engine's
// limit is not staged and its error is returned (the engine marks the connection
// closing in its own query); the response is still marked ended, so a second
// Close returns nil and stages nothing. A latched error of the connection is
// returned the same way, and a closed connection is reported.
func TestH1AnswerEmptyOnCloseRefusal1766(t *testing.T) {
	t.Run("over the limit", func(t *testing.T) {
		staged := 0
		q := &fakeQuery884{staged: &staged, limit: 10}
		a := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q}
		done, err := a.AnswerEmptyOnClose(nil, 200, [][2]string{{"content-length", "0"}}, false)
		if !done || !errors.Is(err, ErrWriteRefused) || staged != 0 {
			t.Fatalf("AnswerEmptyOnClose = %v, %v with %d staged, want true, ErrWriteRefused and nothing staged", done, err, staged)
		}
		hdrs := [][2]string{{"content-length", "0"}}
		if got := q.asked; len(got) != 1 || got[0] != emptyAnswerBound(hdrs) {
			t.Fatalf("the query was asked %v, want [%d]", got, emptyAnswerBound(hdrs))
		}
		if err := a.Close(nil); err != nil || staged != 0 {
			t.Fatalf("second Close = %v with %d staged, want nil and nothing", err, staged)
		}
	})
	t.Run("the connection is closed", func(t *testing.T) {
		staged := 0
		q := &fakeQuery884{staged: &staged, limit: 100, closed: true}
		a := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q}
		done, err := a.AnswerEmptyOnClose(nil, 200, [][2]string{{"content-length", "0"}}, false)
		if !done || !errors.Is(err, ErrConnClosed) || staged != 0 {
			t.Fatalf("AnswerEmptyOnClose = %v, %v with %d staged, want true, ErrConnClosed and nothing staged", done, err, staged)
		}
		if err := a.Close(nil); err != nil {
			t.Fatalf("second Close = %v, want nil", err)
		}
	})
	t.Run("a latched error", func(t *testing.T) {
		staged := 0
		a := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, werr: ErrWriteRefused}
		done, err := a.AnswerEmptyOnClose(nil, 200, nil, false)
		if !done || !errors.Is(err, ErrWriteRefused) || staged != 0 {
			t.Fatalf("AnswerEmptyOnClose = %v, %v with %d staged", done, err, staged)
		}
	})
}

// The query is asked with a size that covers the headers the answer carries: a
// head with a 300-byte header of the handler's is refused where the fixed part
// alone would have fitted, and staged where the limit leaves room for it.
func TestH1AnswerEmptyOnCloseAsksForTheHeadersToo1766(t *testing.T) {
	big := [][2]string{{"x-mw", strings.Repeat("v", 300)}, {"content-length", "0"}}
	if n := emptyAnswerBound(big); n < 300+emptyAnswerFixed {
		t.Fatalf("emptyAnswerBound = %d for a 300-byte header, want at least %d", n, 300+emptyAnswerFixed)
	}
	t.Run("refused", func(t *testing.T) {
		staged := 0
		q := &fakeQuery884{staged: &staged, limit: 300} // the fixed part alone (128) would fit
		a := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q}
		done, err := a.AnswerEmptyOnClose(nil, 200, big, false)
		if !done || !errors.Is(err, ErrWriteRefused) || staged != 0 {
			t.Fatalf("AnswerEmptyOnClose = %v, %v with %d staged, want true, ErrWriteRefused and nothing staged", done, err, staged)
		}
		if len(q.asked) != 1 || q.asked[0] < 300 {
			t.Fatalf("the query was asked %v, want a size of at least 300", q.asked)
		}
	})
	t.Run("staged", func(t *testing.T) {
		staged := 0
		q := &fakeQuery884{staged: &staged, limit: 1000}
		a := &h1ResponseAdapter{write: func(p []byte) { staged += len(p) }, keepAlive: true, writeErr: q}
		done, err := a.AnswerEmptyOnClose(nil, 200, big, false)
		if !done || err != nil || staged < 300 {
			t.Fatalf("AnswerEmptyOnClose = %v, %v with %d staged, want true, nil and the whole head", done, err, staged)
		}
	})
}

// AnswerPending is the cheap question every Close asks: the writer's own state
// and nothing else; the detached side is the gate's swap.
func TestH1AnswerPending1766(t *testing.T) {
	var out []byte
	a := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: true}
	if p, d := a.AnswerPending(); !p || d {
		t.Fatalf("AnswerPending of a fresh writer = %v, %v, want true, false", p, d)
	}
	if err := a.WriteHeader(nil, 200, nil); err != nil {
		t.Fatal(err)
	}
	if p, _ := a.AnswerPending(); p {
		t.Fatal("AnswerPending after WriteHeader = true, want false")
	}
	b := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: true}
	b.holdStream()
	b.switchStream(func(p []byte) { out = append(out, p...) }, nil)
	b.releaseStream(true)
	if p, d := b.AnswerPending(); !p || !d {
		t.Fatalf("AnswerPending of a detached writer = %v, %v, want true, true", p, d)
	}
	// A writer on the detached side answers with Connection: close by itself.
	out = nil
	if done, err := b.AnswerEmptyOnClose(nil, 200, [][2]string{{"content-length", "0"}}, false); !done || err != nil {
		t.Fatalf("AnswerEmptyOnClose = %v, %v", done, err)
	}
	if !strings.Contains(string(out), "connection: close\r\n") {
		t.Fatalf("the detached writer's answer %q has no connection: close", out)
	}
}

// A Write with no WriteHeader stages a bare chunk and leaves the response not
// begun (main's wire). Nothing may be appended behind it as an answer: AnswerPending
// says no and AnswerEmptyOnClose writes nothing; a Close ends it with the last
// chunk, as on main, and a second Close stages nothing; the count is reset when
// the Close ends it, so it is not the next request's.
func TestH1BareChunkIsNotAnsweredBehind1766(t *testing.T) {
	var out []byte
	a := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: true}
	if err := a.Write(nil, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if string(out) != "1\r\nx\r\n" {
		t.Fatalf("a Write with no head staged %q, want the bare chunk", out)
	}
	if p, _ := a.AnswerPending(); p {
		t.Fatal("AnswerPending after a bare chunk = true, want false")
	}
	if done, err := a.AnswerEmptyOnClose(nil, 200, [][2]string{{"content-length", "0"}}, false); done || err != nil || string(out) != "1\r\nx\r\n" {
		t.Fatalf("AnswerEmptyOnClose = %v, %v, wire %q, want false, nil and the chunk alone", done, err, out)
	}
	if err := a.Close(nil); err != nil || string(out) != "1\r\nx\r\n0\r\n\r\n" {
		t.Fatalf("Close = %v, wire %q, want the chunk and the last chunk (main's wire)", err, out)
	}
	n := len(out)
	if err := a.Close(nil); err != nil || len(out) != n {
		t.Fatalf("second Close = %v, staged %q more", err, out[n:])
	}
	if p, _ := a.AnswerPending(); !p {
		t.Fatal("after the bare chunk's Close the count must be reset: AnswerPending = false")
	}
}

// The body count of an earlier response is not this request's: a bare chunk that
// was never closed leaves the count set; the first take of the next request
// (ResponseTaken) clears it, so that request's writer is answered if it sends
// nothing, and the earlier chunk keeps main's wire (nothing was appended to it).
func TestH1ResponseTakenClearsTheCountOfTheEarlierResponse1766(t *testing.T) {
	var out []byte
	a := &h1ResponseAdapter{write: func(p []byte) { out = append(out, p...) }, keepAlive: true}
	if err := a.Write(nil, []byte("x")); err != nil { // request 1: a bare chunk, never closed
		t.Fatal(err)
	}
	if string(out) != "1\r\nx\r\n" {
		t.Fatalf("request 1 staged %q, want the bare chunk alone", out)
	}
	if p, _ := a.AnswerPending(); p {
		t.Fatal("request 1: AnswerPending = true behind a bare chunk")
	}
	a.ResponseTaken() // request 2 takes its first writer
	if p, _ := a.AnswerPending(); !p {
		t.Fatal("request 2: AnswerPending = false: the earlier response's count is stale")
	}
	n := len(out)
	if done, err := a.AnswerEmptyOnClose(nil, 200, [][2]string{{"content-length", "0"}}, false); !done || err != nil || !strings.HasPrefix(string(out[n:]), "HTTP/1.1 200 OK\r\n") {
		t.Fatalf("request 2: AnswerEmptyOnClose = %v, %v, staged %q", done, err, out[n:])
	}
}
