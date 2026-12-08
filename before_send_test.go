package celeris

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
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
	f       func() error // p.fn, held where ctxkit.BeforeSend can point at it
}

func (p *beforeSendProbe) fn() error {
	p.calls++
	p.headers = len(p.c.ResponseHeaders())
	return p.fail
}

func registerProbe(c *Context) *beforeSendProbe {
	p := &beforeSendProbe{c: c}
	p.f = p.fn
	ctxkit.BeforeSend(c, &p.f)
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
	if c.beforeSend.Load() != nil {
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

	// A second writer, the store back: its first use asks again, once.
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
	if p.calls != 2 {
		t.Fatalf("before-send ran %d times, want 2 (one refusal, which the first writer then kept, and one success)", p.calls)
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
	if n := testing.AllocsPerRun(100, func() {
		c.setBeforeSend(&fn)
		c.beforeSend.Store(nil)
		c.beforeSendChain = nil
	}); n != 0 {
		t.Fatalf("setBeforeSend allocated %v times", n)
	}
}

// Registrations compose: they run in registration order, each exactly once; the
// first error refuses the send and stops the chain, and the next send asks the
// refused function and those after it again.
func TestBeforeSendChainOrderOnceAndRefusal(t *testing.T) {
	boom := errors.New("second down")
	s, rw := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	var log []string
	var fail error
	mk := func(name string, err *error) *func() error {
		f := func() error {
			log = append(log, name)
			if err != nil {
				return *err
			}
			return nil
		}
		return &f
	}
	ctxkit.BeforeSend(c, mk("a", nil))
	ctxkit.BeforeSend(c, mk("b", &fail))
	ctxkit.BeforeSend(c, mk("c", nil))
	fail = boom

	if err := c.String(200, "x"); !errors.Is(err, boom) {
		t.Fatalf("String: %v, want the second function's refusal", err)
	}
	if got := strings.Join(log, ""); got != "ab" {
		t.Fatalf("ran %q, want ab (c is not run for a refused send)", got)
	}
	if rw.status != 0 {
		t.Fatal("a refused send wrote")
	}
	fail = nil
	if err := c.String(200, "x"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(log, ""); got != "abbc" {
		t.Fatalf("ran %q, want abbc (a once, b asked again, c after it)", got)
	}
	if rw.status != 200 {
		t.Fatal("the send did not go out")
	}
	// Nothing is pending after the send.
	if c.beforeSend.Load() != nil || c.beforeSendChain != nil {
		t.Fatal("a chain survived its send")
	}
}

// A function registered after an earlier chain ran starts a new one.
func TestBeforeSendRegisterAfterRun(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	n := 0
	f := func() error { n++; return nil }
	ctxkit.BeforeSend(c, &f)
	ctxkit.BeforeSend(c, &f)
	if err := c.runBeforeSend(); err != nil || n != 2 {
		t.Fatalf("first chain: n=%d err=%v", n, err)
	}
	ctxkit.BeforeSend(c, &f)
	ctxkit.BeforeSend(c, &f)
	if err := c.runBeforeSend(); err != nil || n != 4 {
		t.Fatalf("second chain: n=%d err=%v", n, err)
	}
}

// A StreamWriter whose first use was refused stays refused: a retry with
// headers captured earlier cannot send what the function refused.
func TestBeforeSendStreamWriterRefusalIsSticky(t *testing.T) {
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
	if err := sw.WriteHeader(200, nil); !errors.Is(err, boom) {
		t.Fatalf("first: %v", err)
	}
	p.fail = nil // the function would now let a send through
	if err := sw.WriteHeader(200, nil); !errors.Is(err, boom) {
		t.Fatalf("retry on the same writer: %v, want the same refusal", err)
	}
	if _, err := sw.Write([]byte("a")); !errors.Is(err, boom) {
		t.Fatalf("Write after the refusal: %v", err)
	}
	if err := sw.Flush(); !errors.Is(err, boom) {
		t.Fatalf("Flush after the refusal: %v", err)
	}
	if err := sw.Close(); !errors.Is(err, boom) {
		t.Fatalf("Close after the refusal: %v", err)
	}
	if len(rec.streamed) != 0 {
		t.Fatalf("a refused writer sent %v", rec.streamed)
	}
	// The response is still the handler's to answer.
	if !c.reclaimUnusedStreamWriter() {
		t.Fatal("the refused writer should count as unused")
	}
}

// A StreamWriter is allocated per streamed response, session or not: it must
// stay in the 80-byte class it had before the before-send function. It is 80
// bytes exactly since celeris#1598 (refused became one atomic word, and prev
// took the word it freed): no field may be added to it.
func TestStreamWriterSize(t *testing.T) {
	if n := unsafe.Sizeof(StreamWriter{}); n > 80 {
		t.Fatalf("StreamWriter is %d bytes, want at most 80", n)
	}
}

// useStreamer is an HTTP/2 style writer: its calls present the stream's use
// token.
type useStreamer struct{ recordingStreamer835 }

func (u *useStreamer) WriteHeaderUse(s *stream.Stream, _ uint64, status int, h [][2]string) error {
	return u.WriteHeader(s, status, h)
}

func (u *useStreamer) WriteUse(s *stream.Stream, _ uint64, data []byte) error {
	return u.Write(s, data)
}

func (u *useStreamer) CloseUse(s *stream.Stream, _ uint64) error { return u.Close(s) }

var _ stream.UseStreamer = (*useStreamer)(nil)

// A first call on a StreamWriter made after its HTTP/2 stream's use ended, and
// after its Context went back to the pool, is refused before it touches the
// Context: it must not mark the pooled Context's writer as used, which the next
// request that gets the Context would read as "already sent" and skip its
// before-send functions. The check comes first, with no function pending too.
func TestLateFirstStreamWriterCallLeavesPooledContextClean(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "no function pending", true: "function pending on the next request"}[pending], func(t *testing.T) {
			s, _ := newTestStream("GET", "/")
			defer s.Release()
			s.ResponseWriter = &useStreamer{}
			c := acquireContext(s)
			sw := c.StreamWriter()
			if sw == nil || sw.use == nil {
				t.Fatal("want a writer that presents the stream's use")
			}
			releaseContext(c) // the handler returned: the Context is pooled, its flag reset
			s.EndUse()        // and the stream's use is over

			// The Context is now whatever request takes it next; here it is
			// ours to look at.
			var p *beforeSendProbe
			if pending {
				p = registerProbe(c)
			}
			if err := sw.WriteHeader(200, nil); !errors.Is(err, stream.ErrStreamEnded) {
				t.Fatalf("late first call: %v, want ErrStreamEnded", err)
			}
			if _, err := sw.Write([]byte("x")); err == nil {
				t.Fatal("late Write succeeded")
			}
			if c.streamUsed.Load() {
				t.Fatal("a late call marked the pooled Context's writer as used")
			}
			if p != nil && p.calls != 0 {
				t.Fatalf("a late call ran the next request's before-send function %d times", p.calls)
			}
		})
	}
}

// Once a StreamWriter's first use was refused, asking the Context for a writer
// again hands back the same refused one: a second writer cannot send what the
// first was refused.
func TestBeforeSendRefusedStreamWriterIsHandedBack(t *testing.T) {
	boom := errors.New("store down")
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	rec := &recordingStreamer835{}
	s.ResponseWriter = rec
	c := acquireContext(s)
	defer releaseContext(c)
	p := registerProbe(c)
	p.fail = boom

	first := c.StreamWriter()
	if err := first.WriteHeader(200, nil); !errors.Is(err, boom) {
		t.Fatalf("first: %v", err)
	}
	p.fail = nil
	second := c.StreamWriter()
	if second != first {
		t.Fatal("a second StreamWriter after the refusal is not the refused one")
	}
	if err := second.WriteHeader(200, nil); !errors.Is(err, boom) {
		t.Fatalf("second writer: %v, want the same refusal", err)
	}
	if len(rec.streamed) != 0 {
		t.Fatalf("sent %v", rec.streamed)
	}
	// Given back, the response can be taken again.
	if !c.reclaimUnusedStreamWriter() {
		t.Fatal("reclaim")
	}
	third := c.StreamWriter()
	if third == first {
		t.Fatal("a writer taken after the response was given back is still the refused one")
	}
	if err := third.WriteHeader(200, nil); err != nil {
		t.Fatalf("third writer: %v", err)
	}
}
