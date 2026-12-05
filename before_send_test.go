package celeris

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goceleris/celeris/internal/ctxkit"
)

// The before-send function (ctxkit.BeforeSend) runs once, before the first byte
// of a response can leave, from every way a response is sent.

// beforeSendProbe registers a function on c that counts its calls and, when
// fail is set, refuses the send.
type beforeSendProbe struct {
	calls   int
	fail    error
	headers int // c.ResponseHeaders() length seen at the call
	c       *Context
}

func (p *beforeSendProbe) fn() error {
	p.calls++
	p.headers = len(p.c.ResponseHeaders())
	return p.fail
}

func registerProbe(c *Context) *beforeSendProbe {
	p := &beforeSendProbe{c: c}
	ctxkit.BeforeSend(c, p.fn)
	return p
}

func TestBeforeSendRunsBeforeEveryResponseMethod(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(file, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		send func(c *Context) error
	}{
		{"String", func(c *Context) error { return c.String(200, "x") }},
		{"JSON", func(c *Context) error { return c.JSON(200, map[string]int{"a": 1}) }},
		{"Blob", func(c *Context) error { return c.Blob(200, "text/plain", []byte("x")) }},
		{"NoContent", func(c *Context) error { return c.NoContent(204) }},
		{"Redirect", func(c *Context) error { return c.Redirect(302, "/x") }},
		{"File", func(c *Context) error { return c.File(file) }},
		{"StreamReader", func(c *Context) error { return c.StreamReader(200, "text/plain", strings.NewReader("x")) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, rw := newTestStream("GET", "/")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)
			p := registerProbe(c)
			c.SetHeader("x-before", "1")
			if err := tc.send(c); err != nil {
				t.Fatal(err)
			}
			if p.calls != 1 {
				t.Fatalf("before-send ran %d times, want 1", p.calls)
			}
			// File sets validators of its own before it sends.
			if p.headers < 1 {
				t.Fatalf("before-send saw %d response headers, want the one set before the call", p.headers)
			}
			if rw.status == 0 {
				t.Fatal("nothing was written")
			}
			// A second response is refused before the function is asked again.
			if err := c.String(200, "again"); !errors.Is(err, ErrResponseWritten) {
				t.Fatalf("second write: %v", err)
			}
			if p.calls != 1 {
				t.Fatalf("before-send ran %d times after a second write, want 1", p.calls)
			}
		})
	}
}

// A function that refuses the send leaves the response unwritten, returns its
// error from the method, and is asked again by the next write.
func TestBeforeSendRefusalWritesNothingAndIsAskedAgain(t *testing.T) {
	boom := errors.New("store down")
	s, rw := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	p := registerProbe(c)
	p.fail = boom

	if err := c.String(200, "x"); !errors.Is(err, boom) {
		t.Fatalf("String: %v, want the refusal", err)
	}
	if c.IsWritten() || rw.status != 0 || c.StatusCode() != 200 {
		t.Fatalf("a refused send left written=%v status=%d", c.IsWritten(), rw.status)
	}
	if err := c.Redirect(302, "/x"); !errors.Is(err, boom) {
		t.Fatalf("Redirect: %v, want the refusal", err)
	}
	if got := c.respHeader("location"); got != "" {
		t.Fatalf("a refused Redirect left Location %q behind", got)
	}
	if p.calls != 2 {
		t.Fatalf("before-send ran %d times, want 2 (asked again)", p.calls)
	}

	// The store is back: the same Context answers.
	p.fail = nil
	if err := c.String(503, "answer"); err != nil {
		t.Fatal(err)
	}
	if rw.status != 503 || string(rw.body) != "answer" {
		t.Fatalf("answer: %d %q", rw.status, rw.body)
	}
	if p.calls != 3 {
		t.Fatalf("before-send ran %d times, want 3", p.calls)
	}
}

// A response a middleware holds back with BufferResponse has not left: the
// function runs when it is flushed, not when it is captured.
func TestBeforeSendWaitsForFlushOfBufferedResponse(t *testing.T) {
	s, rw := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	p := registerProbe(c)

	c.BufferResponse()
	if err := c.String(200, "held"); err != nil {
		t.Fatal(err)
	}
	if p.calls != 0 || rw.status != 0 {
		t.Fatalf("a buffered response ran before-send %d times, wrote %d", p.calls, rw.status)
	}
	if err := c.FlushResponse(); err != nil {
		t.Fatal(err)
	}
	if p.calls != 1 || rw.status != 200 {
		t.Fatalf("after the flush: before-send %d times, wrote %d", p.calls, rw.status)
	}
}

// A Context that registered nothing, and one reused after a release, run no
// function.
func TestBeforeSendClearedOnRelease(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	p := registerProbe(c)
	releaseContext(c)
	if c.beforeSend != nil {
		t.Fatal("beforeSend survived the release")
	}
	if p.calls != 0 {
		t.Fatalf("release ran before-send %d times", p.calls)
	}
}

// The first use of a StreamWriter runs the function; a refusal leaves the
// writer unused, so the error is still answered (celeris#835).
func TestBeforeSendStreamWriterFirstUse(t *testing.T) {
	boom := errors.New("store down")
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	rec := &recordingStreamer835{}
	s.ResponseWriter = rec
	c := acquireContext(s)
	defer releaseContext(c)
	p := registerProbe(c)
	p.fail = boom

	sw := c.StreamWriter()
	if sw == nil {
		t.Fatal("no StreamWriter")
	}
	if p.calls != 0 {
		t.Fatalf("taking the writer ran before-send %d times", p.calls)
	}
	if err := sw.WriteHeader(200, nil); !errors.Is(err, boom) {
		t.Fatalf("WriteHeader: %v, want the refusal", err)
	}
	if _, err := sw.Write([]byte("a")); !errors.Is(err, boom) {
		t.Fatalf("Write: %v, want the refusal", err)
	}
	if len(rec.streamed) != 0 {
		t.Fatalf("a refused writer sent %v", rec.streamed)
	}
	if !c.reclaimUnusedStreamWriter() {
		t.Fatal("the refused writer should still be unused, so the error can be answered")
	}

	// A second writer, the store back: the first use runs the function, once.
	p.fail = nil
	sw = c.StreamWriter()
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sw.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := sw.Flush(); err != nil {
		t.Fatal(err)
	}
	if p.calls != 3 {
		t.Fatalf("before-send ran %d times, want 3 (two refusals, one success)", p.calls)
	}
	if len(rec.streamed) != 3 {
		t.Fatalf("streamed %v", rec.streamed)
	}
}

// A function registered after the writer was taken (a handler that takes the
// writer, then changes its session) still runs at the first use.
func TestBeforeSendRegisteredAfterStreamWriterTaken(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	s.ResponseWriter = &recordingStreamer835{}
	c := acquireContext(s)
	defer releaseContext(c)

	sw := c.StreamWriter()
	if sw == nil {
		t.Fatal("no StreamWriter")
	}
	p := registerProbe(c)
	if err := sw.WriteHeader(200, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sw.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if p.calls != 1 {
		t.Fatalf("before-send ran %d times, want 1", p.calls)
	}
}

// Registering a function allocates nothing for a request with no StreamWriter:
// a session request pays no allocation for it.
func TestBeforeSendRegistrationDoesNotAllocate(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	fn := func() error { return nil }
	if n := testing.AllocsPerRun(100, func() { c.setBeforeSend(fn) }); n != 0 {
		t.Fatalf("setBeforeSend allocated %v times", n)
	}
}
