package celeris

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ---- from before_send_test.go ----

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

// ---- from context_response_test.go ----

func TestContextJSON(t *testing.T) {
	s, rw := newTestStream("GET", "/json")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	data := map[string]string{"hello": "world"}
	if err := c.JSON(200, data); err != nil {
		t.Fatal(err)
	}

	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}

	var result map[string]string
	if err := json.Unmarshal(rw.body, &result); err != nil {
		t.Fatal(err)
	}
	if result["hello"] != "world" {
		t.Fatalf("expected world, got %s", result["hello"])
	}
}

func TestContextString(t *testing.T) {
	s, rw := newTestStream("GET", "/str")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if err := c.String(200, "hello %s", "world"); err != nil {
		t.Fatal(err)
	}
	if string(rw.body) != "hello world" {
		t.Fatalf("expected 'hello world', got '%s'", string(rw.body))
	}
}

func TestContextBlob(t *testing.T) {
	s, rw := newTestStream("GET", "/blob")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if err := c.Blob(201, "application/octet-stream", []byte{0x01, 0x02}); err != nil {
		t.Fatal(err)
	}
	if rw.status != 201 {
		t.Fatalf("expected 201, got %d", rw.status)
	}
	if len(rw.body) != 2 {
		t.Fatalf("expected 2 bytes, got %d", len(rw.body))
	}
}

func TestContextNoContent(t *testing.T) {
	s, rw := newTestStream("DELETE", "/item")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if err := c.NoContent(204); err != nil {
		t.Fatal(err)
	}
	if rw.status != 204 {
		t.Fatalf("expected 204, got %d", rw.status)
	}
	if len(rw.body) != 0 {
		t.Fatalf("expected empty body, got %d bytes", len(rw.body))
	}
}

func TestContextStatusCode(t *testing.T) {
	s, _ := newTestStream("GET", "/status")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if c.StatusCode() != 200 {
		t.Fatalf("expected default 200, got %d", c.StatusCode())
	}

	_ = c.String(201, "created")
	if c.StatusCode() != 201 {
		t.Fatalf("expected 201, got %d", c.StatusCode())
	}
}

func TestContextRedirect(t *testing.T) {
	s, rw := newTestStream("GET", "/old")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if err := c.Redirect(302, "/new"); err != nil {
		t.Fatal(err)
	}

	if rw.status != 302 {
		t.Fatalf("expected 302, got %d", rw.status)
	}

	var found bool
	for _, h := range rw.headers {
		if h[0] == "location" && h[1] == "/new" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected location: /new header")
	}
}

func TestContextRedirectCRLFInjection(t *testing.T) {
	s, rw := newTestStream("GET", "/redirect-crlf")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// Simulate user-controlled redirect target with CRLF.
	_ = c.Redirect(302, "/safe\r\nX-Injected: bad")

	for _, h := range rw.headers {
		if h[0] == "x-injected" {
			t.Fatal("CRLF injection via Redirect")
		}
	}
}

func TestRedirectInvalidCode(t *testing.T) {
	s, _ := newTestStream("GET", "/bad-redirect")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// 200 is not a valid redirect code.
	err := c.Redirect(200, "/dest")
	if err == nil {
		t.Fatal("expected error for non-3xx redirect code")
	}
	if !errors.Is(err, ErrInvalidRedirectCode) {
		t.Fatalf("expected ErrInvalidRedirectCode, got %v", err)
	}

	// 404 is not a valid redirect code.
	err = c.Redirect(404, "/dest")
	if err == nil {
		t.Fatal("expected error for 404 redirect code")
	}
	if !errors.Is(err, ErrInvalidRedirectCode) {
		t.Fatalf("expected ErrInvalidRedirectCode, got %v", err)
	}
}

func TestContextSetHeaderCRLFInjection(t *testing.T) {
	s, rw := newTestStream("GET", "/crlf")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// Attempt header injection via \r\n in value.
	c.SetHeader("location", "http://evil.com\r\nSet-Cookie: admin=true")
	_ = c.NoContent(302)

	// The injected \r\n must be stripped — no Set-Cookie header should appear.
	for _, h := range rw.headers {
		if h[0] == "set-cookie" {
			t.Fatal("CRLF injection: Set-Cookie header was injected via location value")
		}
	}

	// Verify the location value has CRLF stripped.
	for _, h := range rw.headers {
		if h[0] == "location" {
			if h[1] != "http://evil.comSet-Cookie: admin=true" {
				t.Fatalf("expected CRLF stripped, got %q", h[1])
			}
			return
		}
	}
	t.Fatal("expected location header")
}

func TestContextSetHeaderLowercase(t *testing.T) {
	s, rw := newTestStream("GET", "/headers")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.SetHeader("Content-Type", "application/json")
	c.SetHeader("X-Custom-Header", "value")
	_ = c.NoContent(200)

	for _, h := range rw.headers {
		if h[0] == "Content-Type" {
			t.Fatal("Content-Type should be lowercased to content-type")
		}
		if h[0] == "X-Custom-Header" {
			t.Fatal("X-Custom-Header should be lowercased to x-custom-header")
		}
	}

	var found bool
	for _, h := range rw.headers {
		if h[0] == "content-type" && h[1] == "application/json" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected lowercased content-type header")
	}
}

func TestContextSetHeaderReplaces(t *testing.T) {
	s, rw := newTestStream("GET", "/replace")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.SetHeader("x-foo", "a")
	c.SetHeader("x-foo", "b")
	_ = c.NoContent(200)

	count := 0
	var val string
	for _, h := range rw.headers {
		if h[0] == "x-foo" {
			count++
			val = h[1]
		}
	}
	if count != 1 {
		t.Fatalf("expected 1 x-foo header, got %d", count)
	}
	if val != "b" {
		t.Fatalf("expected value 'b', got %q", val)
	}
}

func TestContextAddHeaderAppends(t *testing.T) {
	s, rw := newTestStream("GET", "/append")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.AddHeader("set-cookie", "a=1")
	c.AddHeader("set-cookie", "b=2")
	_ = c.NoContent(200)

	count := 0
	for _, h := range rw.headers {
		if h[0] == "set-cookie" {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("expected 2 set-cookie headers, got %d", count)
	}
}

func TestContextDoubleWriteGuard(t *testing.T) {
	s, _ := newTestStream("GET", "/double")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// First write should succeed.
	err := c.JSON(200, map[string]string{"ok": "true"})
	if err != nil {
		t.Fatalf("first write should succeed, got %v", err)
	}

	// Second write should return ErrResponseWritten.
	err = c.JSON(200, map[string]string{"bad": "true"})
	if err != ErrResponseWritten {
		t.Fatalf("expected ErrResponseWritten, got %v", err)
	}

	// NoContent should also be guarded.
	err = c.NoContent(204)
	if err != ErrResponseWritten {
		t.Fatalf("expected ErrResponseWritten from NoContent, got %v", err)
	}
}

func TestContextDoubleWriteStringBlob(t *testing.T) {
	s, _ := newTestStream("GET", "/double2")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	err := c.String(200, "first")
	if err != nil {
		t.Fatal(err)
	}

	err = c.Blob(200, "text/plain", []byte("second"))
	if err != ErrResponseWritten {
		t.Fatalf("expected ErrResponseWritten, got %v", err)
	}
}

func TestXMLResponse(t *testing.T) {
	s, rw := newTestStream("GET", "/xml")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	type Item struct {
		Name string `xml:"name"`
	}
	err := c.XML(200, Item{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}

	var ctFound bool
	for _, h := range rw.headers {
		if h[0] == "content-type" && h[1] == "application/xml" {
			ctFound = true
			break
		}
	}
	if !ctFound {
		t.Fatal("expected content-type: application/xml")
	}

	if !strings.Contains(string(rw.body), "<name>test</name>") {
		t.Fatalf("expected XML body, got %s", string(rw.body))
	}
}

func TestCaptureResponseJSON(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.CaptureResponse()
	err := c.JSON(200, map[string]string{"hello": "world"})
	if err != nil {
		t.Fatal(err)
	}

	body := c.ResponseBody()
	if body == nil {
		t.Fatal("expected captured body")
	}
	if c.ResponseContentType() != "application/json" {
		t.Fatalf("expected application/json, got %q", c.ResponseContentType())
	}
	var m map[string]string
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	if m["hello"] != "world" {
		t.Fatal("captured body mismatch")
	}
}

func TestCaptureResponseDisabled(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	err := c.JSON(200, map[string]string{"hello": "world"})
	if err != nil {
		t.Fatal(err)
	}
	if c.ResponseBody() != nil {
		t.Fatal("expected nil when capture not enabled")
	}
}

func TestBufferResponseCompress(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.BufferResponse()
	if err := c.JSON(200, map[string]string{"msg": "hello"}); err != nil {
		t.Fatal(err)
	}

	// Response should be buffered, not written
	if c.IsWritten() {
		t.Fatal("response should be buffered, not written")
	}
	if rw.status != 0 {
		t.Fatal("wire should not have been written")
	}

	// Read buffered body, "transform" it
	body := c.ResponseBody()
	if body == nil {
		t.Fatal("expected buffered body")
	}
	transformed := bytes.ToUpper(body)
	c.SetResponseBody(transformed)

	if err := c.FlushResponse(); err != nil {
		t.Fatal(err)
	}

	if !c.IsWritten() {
		t.Fatal("response should be written after flush")
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	if !bytes.Equal(rw.body, transformed) {
		t.Fatalf("expected transformed body, got %s", rw.body)
	}
}

func TestBufferResponseETag304(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	s.Headers = append(s.Headers, [2]string{"if-none-match", `"abc123"`})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.BufferResponse()
	if err := c.JSON(200, map[string]string{"data": "value"}); err != nil {
		t.Fatal(err)
	}

	// Simulate ETag middleware: compute hash, set header, replace with 304
	c.SetHeader("etag", `"abc123"`)
	ifNoneMatch := c.Header("if-none-match")
	if ifNoneMatch == `"abc123"` {
		// Replace buffered response with 304
		c.capturedStatus = 304
		c.capturedBody = nil
		c.capturedType = ""
	}

	if err := c.FlushResponse(); err != nil {
		t.Fatal(err)
	}

	if rw.status != 304 {
		t.Fatalf("expected 304, got %d", rw.status)
	}
	if len(rw.body) != 0 {
		t.Fatal("304 should have no body")
	}
}

func TestBufferResponseComposition(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// Outer middleware buffers
	c.BufferResponse()
	// Inner middleware buffers
	c.BufferResponse()

	if err := c.Blob(200, "text/plain", []byte("original")); err != nil {
		t.Fatal(err)
	}

	// Inner middleware transforms
	c.SetResponseBody([]byte("inner-transformed"))

	// Inner FlushResponse — depth goes from 2 to 1, no write
	if err := c.FlushResponse(); err != nil {
		t.Fatal(err)
	}
	if c.IsWritten() {
		t.Fatal("should still be buffered at depth 1")
	}

	// Outer middleware reads transformed body from inner
	body := c.ResponseBody()
	if string(body) != "inner-transformed" {
		t.Fatalf("expected inner-transformed, got %s", body)
	}
	c.SetResponseBody([]byte("outer-transformed"))

	// Outer FlushResponse — depth goes from 1 to 0, writes
	if err := c.FlushResponse(); err != nil {
		t.Fatal(err)
	}
	if !c.IsWritten() {
		t.Fatal("should be written at depth 0")
	}
	if string(rw.body) != "outer-transformed" {
		t.Fatalf("expected outer-transformed, got %s", rw.body)
	}
}

func TestBufferResponseAutoFlush(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.BufferResponse()
	if err := c.Blob(200, "text/plain", []byte("autoflush")); err != nil {
		t.Fatal(err)
	}

	// Simulate safety net: middleware forgot to flush
	if c.buffered && !c.written {
		c.bufferDepth = 1
		_ = c.FlushResponse()
	}

	if !c.IsWritten() {
		t.Fatal("auto-flush should have written")
	}
	if string(rw.body) != "autoflush" {
		t.Fatalf("expected autoflush body, got %s", rw.body)
	}
}

func TestBufferResponseNoContent(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.BufferResponse()
	c.SetHeader("location", "/new")
	if err := c.NoContent(302); err != nil {
		t.Fatal(err)
	}

	if c.IsWritten() {
		t.Fatal("should be buffered")
	}
	if c.ResponseStatus() != 302 {
		t.Fatalf("expected 302, got %d", c.ResponseStatus())
	}

	if err := c.FlushResponse(); err != nil {
		t.Fatal(err)
	}
	if rw.status != 302 {
		t.Fatalf("expected 302 on wire, got %d", rw.status)
	}
}

func TestBufferResponseNotUsed(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// No BufferResponse — Blob should write directly
	if err := c.Blob(200, "text/plain", []byte("direct")); err != nil {
		t.Fatal(err)
	}
	if !c.IsWritten() {
		t.Fatal("should be written immediately")
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	if string(rw.body) != "direct" {
		t.Fatalf("expected direct, got %s", rw.body)
	}
}

func TestFlushResponseExtraCalls(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// FlushResponse without BufferResponse should be a safe no-op.
	err := c.FlushResponse()
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	// bufferDepth should not go negative.
	if c.bufferDepth != 0 {
		t.Fatalf("expected bufferDepth 0, got %d", c.bufferDepth)
	}

	// After a normal write, extra FlushResponse returns ErrResponseWritten.
	_ = c.Blob(200, "text/plain", []byte("ok"))
	err = c.FlushResponse()
	if err != ErrResponseWritten {
		t.Fatalf("expected ErrResponseWritten, got %v", err)
	}
}

func TestStreamReaderOverflow(t *testing.T) {
	s, _ := newTestStream("GET", "/stream")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// Create a reader that exceeds 100MB.
	big := make([]byte, maxStreamBodySize+1)
	err := c.StreamReader(200, "application/octet-stream", bytes.NewReader(big))
	if err == nil {
		t.Fatal("expected error for stream overflow")
	}
	if !strings.Contains(err.Error(), "100MB") {
		t.Fatalf("expected 100MB error, got %v", err)
	}
}

func TestStreamWriterNilWithoutStreamer(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	sw := c.StreamWriter()
	if sw != nil {
		t.Fatal("expected nil StreamWriter from mock response writer")
	}
}

// --- File serving tests ---

func TestContextFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.txt")
	_ = os.WriteFile(path, []byte("hello file"), 0644)

	s, rw := newTestStream("GET", "/file")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if err := c.File(path); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	if string(rw.body) != "hello file" {
		t.Fatalf("expected 'hello file', got '%s'", string(rw.body))
	}
}

func TestContextFileMissing(t *testing.T) {
	s, _ := newTestStream("GET", "/file")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	err := c.File("/nonexistent/file.txt")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestContextFileContentType(t *testing.T) {
	tests := []struct {
		name    string
		ext     string
		wantCT  string
		content string
	}{
		{"html", ".html", "text/html", "<h1>Hello</h1>"},
		{"css", ".css", "text/css", "body {}"},
		{"json", ".json", "application/json", `{"a":1}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "file"+tt.ext)
			_ = os.WriteFile(path, []byte(tt.content), 0644)

			st, rw := newTestStream("GET", "/file")
			defer st.Release()

			c := acquireContext(st)
			defer releaseContext(c)

			if err := c.File(path); err != nil {
				t.Fatal(err)
			}

			var ct string
			for _, h := range rw.headers {
				if h[0] == "content-type" {
					ct = h[1]
					break
				}
			}
			if !strings.HasPrefix(ct, tt.wantCT) {
				t.Fatalf("expected content-type starting with %s, got %s", tt.wantCT, ct)
			}
		})
	}
}

func TestContextFileRange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "range.txt")
	_ = os.WriteFile(path, []byte("0123456789"), 0644)

	s, rw := newTestStream("GET", "/file")
	s.Headers = append(s.Headers, [2]string{"range", "bytes=2-5"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if err := c.File(path); err != nil {
		t.Fatal(err)
	}
	if rw.status != 206 {
		t.Fatalf("expected 206, got %d", rw.status)
	}
	if string(rw.body) != "2345" {
		t.Fatalf("expected '2345', got '%s'", string(rw.body))
	}

	var cr string
	for _, h := range rw.headers {
		if h[0] == "content-range" {
			cr = h[1]
			break
		}
	}
	if cr != "bytes 2-5/10" {
		t.Fatalf("expected 'bytes 2-5/10', got %q", cr)
	}
}

func TestContextStreamReader(t *testing.T) {
	s, rw := newTestStream("GET", "/stream")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	r := bytes.NewReader([]byte("streamed data"))
	if err := c.StreamReader(200, "text/plain", r); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	if string(rw.body) != "streamed data" {
		t.Fatalf("expected 'streamed data', got '%s'", string(rw.body))
	}
}

func TestContextFileFromDir(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hello"), 0644)

	s, rw := newTestStream("GET", "/files/file.txt")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if err := c.FileFromDir(dir, "file.txt"); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	if string(rw.body) != "hello" {
		t.Fatalf("expected hello, got %s", string(rw.body))
	}
}

func TestContextFileFromDirTraversal(t *testing.T) {
	dir := t.TempDir()

	s, _ := newTestStream("GET", "/files/../../../etc/passwd")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	err := c.FileFromDir(dir, "../../../etc/passwd")
	if err == nil {
		t.Fatal("expected error for traversal attempt")
	}
	var he *HTTPError
	if !errors.As(err, &he) || he.Code != 400 {
		t.Fatalf("expected HTTPError 400, got %v", err)
	}
}

func TestNegotiateJSON(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	s.Headers = append(s.Headers, [2]string{"accept", "application/json"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	got := c.Negotiate("application/json", "application/xml")
	if got != "application/json" {
		t.Fatalf("expected application/json, got %q", got)
	}
}

func TestNegotiateXML(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	s.Headers = append(s.Headers, [2]string{"accept", "application/xml"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	got := c.Negotiate("application/json", "application/xml")
	if got != "application/xml" {
		t.Fatalf("expected application/xml, got %q", got)
	}
}

func TestNegotiateWildcard(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	s.Headers = append(s.Headers, [2]string{"accept", "*/*"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	got := c.Negotiate("application/json", "text/plain")
	if got != "application/json" {
		t.Fatalf("expected first offer, got %q", got)
	}
}

func TestNegotiateQuality(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	s.Headers = append(s.Headers, [2]string{"accept", "text/plain;q=0.9, application/json;q=1.0"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	got := c.Negotiate("application/json", "text/plain")
	if got != "application/json" {
		t.Fatalf("expected application/json (higher q), got %q", got)
	}
}

func TestNegotiateNoAccept(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	got := c.Negotiate("application/json", "text/plain")
	if got != "application/json" {
		t.Fatalf("expected first offer as default, got %q", got)
	}
}

func TestNegotiateTieBreakAcceptOrder(t *testing.T) {
	// RFC 7231: equal quality values should prefer Accept header order.
	s, _ := newTestStream("GET", "/test")
	s.Headers = append(s.Headers, [2]string{"accept", "application/xml, application/json"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	// Both have q=1.0, but XML appears first in Accept header.
	best := c.Negotiate("application/json", "application/xml")
	if best != "application/xml" {
		t.Fatalf("expected application/xml (first in Accept), got %q", best)
	}
}

func TestRespondJSON(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	s.Headers = append(s.Headers, [2]string{"accept", "application/json"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	err := c.Respond(200, map[string]string{"key": "val"})
	if err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	var hasJSON bool
	for _, h := range rw.headers {
		if h[0] == "content-type" && h[1] == "application/json" {
			hasJSON = true
		}
	}
	if !hasJSON {
		t.Fatal("expected application/json content-type")
	}
}

func TestRespondXML(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	s.Headers = append(s.Headers, [2]string{"accept", "application/xml"})
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	type item struct {
		Name string
	}
	err := c.Respond(200, item{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 {
		t.Fatalf("expected 200, got %d", rw.status)
	}
	var hasXML bool
	for _, h := range rw.headers {
		if h[0] == "content-type" && h[1] == "application/xml" {
			hasXML = true
		}
	}
	if !hasXML {
		t.Fatal("expected application/xml content-type")
	}
}

func TestContextSetCookieDeleteExpired(t *testing.T) {
	s, rw := newTestStream("GET", "/cookie-delete")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.SetCookie(&Cookie{
		Name:   "session",
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})
	_ = c.NoContent(200)

	var cookieHeader string
	for _, h := range rw.headers {
		if h[0] == "set-cookie" {
			cookieHeader = h[1]
			break
		}
	}

	expected := "session=; Path=/; Max-Age=0"
	if cookieHeader != expected {
		t.Fatalf("expected %q, got %q", expected, cookieHeader)
	}
}

func TestContextSetCookieDomainAndSameSite(t *testing.T) {
	s, rw := newTestStream("GET", "/cookie-domain")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.SetCookie(&Cookie{
		Name:     "session",
		Value:    "abc",
		Path:     "/",
		Domain:   "example.com",
		MaxAge:   3600,
		HTTPOnly: true,
		Secure:   true,
		SameSite: SameSiteStrictMode,
	})
	_ = c.NoContent(200)

	var cookieHeader string
	for _, h := range rw.headers {
		if h[0] == "set-cookie" {
			cookieHeader = h[1]
			break
		}
	}

	expected := "session=abc; Path=/; Domain=example.com; Max-Age=3600; HttpOnly; Secure; SameSite=Strict"
	if cookieHeader != expected {
		t.Fatalf("expected %q, got %q", expected, cookieHeader)
	}
}

func TestContextSetCookieSameSiteLax(t *testing.T) {
	s, rw := newTestStream("GET", "/cookie-lax")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.SetCookie(&Cookie{
		Name:     "pref",
		Value:    "dark",
		Path:     "/",
		SameSite: SameSiteLaxMode,
	})
	_ = c.NoContent(200)

	var cookieHeader string
	for _, h := range rw.headers {
		if h[0] == "set-cookie" {
			cookieHeader = h[1]
			break
		}
	}

	expected := "pref=dark; Path=/; SameSite=Lax"
	if cookieHeader != expected {
		t.Fatalf("expected %q, got %q", expected, cookieHeader)
	}
}

func TestContextSetCookieSameSiteNone(t *testing.T) {
	s, rw := newTestStream("GET", "/cookie-none")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.SetCookie(&Cookie{
		Name:     "track",
		Value:    "x",
		Path:     "/",
		Secure:   true,
		SameSite: SameSiteNoneMode,
	})
	_ = c.NoContent(200)

	var cookieHeader string
	for _, h := range rw.headers {
		if h[0] == "set-cookie" {
			cookieHeader = h[1]
			break
		}
	}

	expected := "track=x; Path=/; Secure; SameSite=None"
	if cookieHeader != expected {
		t.Fatalf("expected %q, got %q", expected, cookieHeader)
	}
}

func TestHijackNotSupported(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	conn, err := c.Hijack()
	if conn != nil {
		t.Fatal("expected nil conn")
	}
	if !errors.Is(err, ErrHijackNotSupported) {
		t.Fatalf("expected ErrHijackNotSupported, got %v", err)
	}
}

func TestHijackAfterWrite(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	_ = c.Blob(200, "text/plain", []byte("hello"))
	conn, err := c.Hijack()
	if conn != nil {
		t.Fatal("expected nil conn after write")
	}
	if err == nil || err.Error() != "celeris: cannot hijack after response written" {
		t.Fatalf("expected hijack-after-write error, got %v", err)
	}
}

func TestHijackWithHijacker(t *testing.T) {
	s := stream.NewStream(1)
	s.Headers = [][2]string{
		{":method", "GET"},
		{":path", "/ws"},
		{":scheme", "http"},
		{":authority", "localhost"},
	}
	defer s.Release()

	// Create a mock hijacker response writer
	hijacked := false
	rw := &mockHijackerResponseWriter{
		mockResponseWriter: mockResponseWriter{},
		hijackFn: func(_ *stream.Stream) (net.Conn, error) {
			hijacked = true
			// Return a pipe connection for testing
			c1, _ := net.Pipe()
			return c1, nil
		},
	}
	s.ResponseWriter = rw

	c := acquireContext(s)
	defer releaseContext(c)

	conn, err := c.Hijack()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if conn == nil {
		t.Fatal("expected non-nil conn")
	}
	_ = conn.Close()
	if !hijacked {
		t.Fatal("expected hijackFn to be called")
	}
	if !c.IsWritten() {
		t.Fatal("expected written=true after hijack")
	}
}

func TestIsWritten(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if c.IsWritten() {
		t.Fatal("should be false before response")
	}
	_ = c.Blob(200, "text/plain", []byte("hello"))
	if !c.IsWritten() {
		t.Fatal("should be true after response")
	}
}

func TestBytesWritten(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	data := []byte(`{"key":"value"}`)
	_ = c.Blob(200, "application/json", data)
	if c.BytesWritten() != len(data) {
		t.Fatalf("expected %d bytes, got %d", len(data), c.BytesWritten())
	}
}

func TestBytesWrittenNoContent(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	_ = c.NoContent(204)
	if c.BytesWritten() != 0 {
		t.Fatalf("expected 0 bytes for NoContent, got %d", c.BytesWritten())
	}
}

func TestResponseStatus(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.BufferResponse()
	_ = c.JSON(201, map[string]string{"id": "1"})

	if c.ResponseStatus() != 201 {
		t.Fatalf("expected 201, got %d", c.ResponseStatus())
	}

	_ = c.FlushResponse()
	if rw.status != 201 {
		t.Fatalf("expected 201 on wire, got %d", rw.status)
	}
}

// --- Convenience method tests ---

func TestAttachment(t *testing.T) {
	s, rw := newTestStream("GET", "/download")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.Attachment("report.pdf")
	_ = c.Blob(200, "application/pdf", []byte("content"))

	var cd string
	for _, h := range rw.headers {
		if h[0] == "content-disposition" {
			cd = h[1]
			break
		}
	}
	if cd != `attachment; filename="report.pdf"` {
		t.Fatalf("expected attachment with filename, got %q", cd)
	}
}

func TestAttachmentQuotedFilename(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		want     string
	}{
		{"filename with quotes", `report "final".pdf`, `attachment; filename="report \"final\".pdf"`},
		{"filename with backslash", `path\to\file.pdf`, `attachment; filename="path\\to\\file.pdf"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, rw := newTestStream("GET", "/download")
			defer s.Release()

			c := acquireContext(s)
			defer releaseContext(c)

			c.Attachment(tt.filename)
			_ = c.Blob(200, "application/pdf", []byte("content"))

			var cd string
			for _, h := range rw.headers {
				if h[0] == "content-disposition" {
					cd = h[1]
					break
				}
			}
			if cd != tt.want {
				t.Fatalf("expected %q, got %q", tt.want, cd)
			}
		})
	}
}

func TestAttachmentNoFilename(t *testing.T) {
	s, rw := newTestStream("GET", "/download")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.Attachment("")
	_ = c.Blob(200, "application/pdf", []byte("content"))

	var cd string
	for _, h := range rw.headers {
		if h[0] == "content-disposition" {
			cd = h[1]
			break
		}
	}
	if cd != "attachment" {
		t.Fatalf("expected 'attachment', got %q", cd)
	}
}

func TestInline(t *testing.T) {
	s, rw := newTestStream("GET", "/view")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.Inline("image.png")
	_ = c.Blob(200, "image/png", []byte("content"))

	var cd string
	for _, h := range rw.headers {
		if h[0] == "content-disposition" {
			cd = h[1]
			break
		}
	}
	if cd != `inline; filename="image.png"` {
		t.Fatalf("expected inline with filename, got %q", cd)
	}
}

func TestInlineQuotedFilename(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		want     string
	}{
		{"filename with quotes", `doc "v2".pdf`, `inline; filename="doc \"v2\".pdf"`},
		{"filename with backslash", `path\to\file.pdf`, `inline; filename="path\\to\\file.pdf"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, rw := newTestStream("GET", "/view")
			defer s.Release()

			c := acquireContext(s)
			defer releaseContext(c)

			c.Inline(tt.filename)
			_ = c.Blob(200, "image/png", []byte("content"))

			var cd string
			for _, h := range rw.headers {
				if h[0] == "content-disposition" {
					cd = h[1]
					break
				}
			}
			if cd != tt.want {
				t.Fatalf("expected %q, got %q", tt.want, cd)
			}
		})
	}
}

func TestInlineNoFilename(t *testing.T) {
	s, rw := newTestStream("GET", "/view")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.Inline("")
	_ = c.Blob(200, "image/png", []byte("content"))

	var cd string
	for _, h := range rw.headers {
		if h[0] == "content-disposition" {
			cd = h[1]
			break
		}
	}
	if cd != "inline" {
		t.Fatalf("expected 'inline', got %q", cd)
	}
}

func TestContextResponseHeaders(t *testing.T) {
	s, _ := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	if len(c.ResponseHeaders()) != 0 {
		t.Fatal("expected empty response headers")
	}

	c.SetHeader("x-custom", "value1")
	c.SetHeader("x-other", "value2")

	hdrs := c.ResponseHeaders()
	if len(hdrs) != 2 {
		t.Fatalf("expected 2 headers, got %d", len(hdrs))
	}
	if hdrs[0][0] != "x-custom" || hdrs[0][1] != "value1" {
		t.Fatalf("unexpected header[0]: %v", hdrs[0])
	}
	if hdrs[1][0] != "x-other" || hdrs[1][1] != "value2" {
		t.Fatalf("unexpected header[1]: %v", hdrs[1])
	}
}

func TestContextDeleteCookie(t *testing.T) {
	s, rw := newTestStream("GET", "/test")
	defer s.Release()

	c := acquireContext(s)
	defer releaseContext(c)

	c.DeleteCookie("session", "/")
	if err := c.NoContent(200); err != nil {
		t.Fatal(err)
	}

	var setCookie string
	for _, h := range rw.headers {
		if h[0] == "set-cookie" {
			setCookie = h[1]
			break
		}
	}
	if setCookie == "" {
		t.Fatal("expected set-cookie header")
	}
	if !strings.Contains(setCookie, "session=") {
		t.Fatalf("expected cookie name 'session', got %q", setCookie)
	}
	if !strings.Contains(setCookie, "Max-Age=0") {
		t.Fatalf("expected Max-Age=0 (delete), got %q", setCookie)
	}
	if !strings.Contains(setCookie, "Path=/") {
		t.Fatalf("expected Path=/, got %q", setCookie)
	}
}

// TestJSONFastPathNested checks byte-identity for nested shapes: maps
// containing slices, slices containing maps, etc. These are the
// realistic list+envelope shapes of production API traffic, where the
// fast path saves the most allocations vs encoding/json.
func TestJSONFastPathNested(t *testing.T) {
	cases := []any{
		map[string]any{
			"data": []any{
				map[string]string{"id": "1", "name": "alice"},
				map[string]string{"id": "2", "name": "bob"},
			},
			"total": int64(2),
		},
		map[string]any{
			"items": []string{"a", "b", "c"},
			"ok":    true,
		},
		[]any{
			map[string]string{"k": "v"},
			"bare",
			int64(42),
			nil,
			true,
		},
	}
	for _, v := range cases {
		stream, rw := newTestStream("GET", "/test")
		c := acquireContext(stream)
		if err := c.JSON(200, v); err != nil {
			t.Fatalf("JSON(%v): %v", v, err)
		}
		got := string(rw.body)
		want, _ := stdlibJSONEncode(v)
		if got != want {
			t.Fatalf("JSON(%v): got %q, want %q", v, got, want)
		}
		releaseContext(c)
		stream.Release()
	}
}

// TestJSONFastPathSliceString checks byte-identity of the []string
// fast path against stdlib encoding/json for safe inputs.
func TestJSONFastPathSliceString(t *testing.T) {
	cases := [][]string{
		nil,
		{},
		{"a"},
		{"one", "two", "three"},
		{"", "middle", ""},
	}
	for _, s := range cases {
		stream, rw := newTestStream("GET", "/test")
		c := acquireContext(stream)
		if err := c.JSON(200, s); err != nil {
			t.Fatalf("JSON(%v): %v", s, err)
		}
		got := string(rw.body)
		want, _ := stdlibJSONEncode(s)
		if got != want {
			t.Fatalf("JSON(%v): got %q, want %q", s, got, want)
		}
		releaseContext(c)
		stream.Release()
	}
}

// TestJSONFastPathFloats verifies the float format matches stdlib's
// 1e-6/1e21 mode switch + exponent cleanup byte-for-byte. NaN/Inf
// must continue to bail (stdlib returns an error for those).
func TestJSONFastPathFloats(t *testing.T) {
	cases := []any{
		map[string]any{"zero": 0.0},
		map[string]any{"one": 1.0},
		map[string]any{"neg": -1.5},
		map[string]any{"pi": 3.14},
		map[string]any{"small": 1e-7},
		map[string]any{"big": 1e20},
		map[string]any{"mixed": []any{1e-7, 1e20, 0.5, -3.14}},
		map[string]any{"f32": float32(2.5)},
	}
	for _, v := range cases {
		stream, rw := newTestStream("GET", "/test")
		c := acquireContext(stream)
		if err := c.JSON(200, v); err != nil {
			t.Fatalf("JSON(%v): %v", v, err)
		}
		got := string(rw.body)
		want, _ := stdlibJSONEncode(v)
		if got != want {
			t.Fatalf("JSON(%v): got %q, want %q", v, got, want)
		}
		releaseContext(c)
		stream.Release()
	}
}

// TestJSONFastPathPrimitiveSlices verifies []int, []int64, []uint64,
// []bool fast paths against stdlib byte output.
func TestJSONFastPathPrimitiveSlices(t *testing.T) {
	cases := []any{
		[]int(nil),
		[]int{},
		[]int{1, 2, 3},
		[]int{-1, 0, 1},
		[]int64{0, -9223372036854775808, 9223372036854775807}, // extremes
		[]uint64{0, 1, 18446744073709551615},                  // max uint64
		[]bool(nil),
		[]bool{},
		[]bool{true, false, true},
		map[string]any{"ids": []int{1, 2, 3}, "flags": []bool{true, false}},
	}
	for _, v := range cases {
		stream, rw := newTestStream("GET", "/test")
		c := acquireContext(stream)
		if err := c.JSON(200, v); err != nil {
			t.Fatalf("JSON(%v): %v", v, err)
		}
		got := string(rw.body)
		want, _ := stdlibJSONEncode(v)
		if got != want {
			t.Fatalf("JSON(%v): got %q, want %q", v, got, want)
		}
		releaseContext(c)
		stream.Release()
	}
}

// TestJSONFastPathEscapedStrings verifies the in-place escape emitter
// handles every byte stdlib escapes under SetEscapeHTML(false):
// ", \, control chars with short forms (\b \t \n \f \r), control
// chars without short forms (\u000b etc.), and U+2028/U+2029.
func TestJSONFastPathEscapedStrings(t *testing.T) {
	cases := []any{
		map[string]string{"msg": "she said \"hi\""},
		map[string]string{"path": "C:\\Users\\alice"},
		map[string]string{"tab": "a\tb"},
		map[string]string{"newline": "line1\nline2"},
		map[string]string{"cr": "a\rb"},
		map[string]string{"bell": "a\bb"},
		map[string]string{"ff": "a\fb"},
		map[string]string{"vt": "a\x0Bb"}, // no short form → \u000b
		map[string]string{"null": "a\x00b"},
		map[string]string{"ls": "\u2028"},
		map[string]string{"ps": "\u2029"},
		map[string]string{"mix": "\"\\\n\u2028café😀"},
		[]string{"plain", "with \"quote\"", "back\\slash"},
	}
	for _, v := range cases {
		stream, rw := newTestStream("GET", "/test")
		c := acquireContext(stream)
		if err := c.JSON(200, v); err != nil {
			t.Fatalf("JSON(%v): %v", v, err)
		}
		got := string(rw.body)
		want, _ := stdlibJSONEncode(v)
		if got != want {
			t.Fatalf("JSON(%v): got %q, want %q", v, got, want)
		}
		releaseContext(c)
		stream.Release()
	}
}

// TestJSONFastPathUTF8 verifies the fast path emits valid UTF-8
// strings (non-ASCII bytes) byte-identically to stdlib. After the
// widened jsonIsSafeASCII check, common international content —
// accented latin, Japanese, emoji — stays on the fast path.
func TestJSONFastPathUTF8(t *testing.T) {
	cases := []any{
		map[string]string{"name": "café"},
		map[string]string{"city": "東京"},
		map[string]string{"mood": "😀✨"},
		[]string{"α", "β", "γ"},
	}
	for _, v := range cases {
		stream, rw := newTestStream("GET", "/test")
		c := acquireContext(stream)
		if err := c.JSON(200, v); err != nil {
			t.Fatalf("JSON(%v): %v", v, err)
		}
		got := string(rw.body)
		want, _ := stdlibJSONEncode(v)
		if got != want {
			t.Fatalf("JSON(%v): got %q, want %q", v, got, want)
		}
		releaseContext(c)
		stream.Release()
	}
}

// TestJSONFastPathFallbacks checks that values the fast path cannot
// emit byte-identically fall through to stdlib encoding/json rather
// than being emitted incorrectly by the fast path.
func TestJSONFastPathFallbacks(t *testing.T) {
	// Every case below still takes the fast path now (float/escaped
	// strings/nested slices are all supported). The test still serves
	// as a byte-identity regression guard for the edge-case shapes we
	// claim to handle.
	cases := []any{
		map[string]any{"pi": 3.14},
		map[string]any{"big": 1e20},
		map[string]string{"msg": "she said \"hi\""},
		map[string]string{"path": "C:\\Users"},
		map[string]string{"ln": "line1\nline2"},
		map[string]string{"sep": "\u2028line"},
		map[string]string{"sep2": "para\u2029break"},
		map[string]any{"list": []int{1, 2}},
	}
	for _, v := range cases {
		s, rw := newTestStream("GET", "/test")
		c := acquireContext(s)
		if err := c.JSON(200, v); err != nil {
			t.Fatalf("JSON(%v): %v", v, err)
		}
		got := string(rw.body)
		want, _ := stdlibJSONEncode(v)
		if got != want {
			t.Fatalf("JSON(%v): got %q, want %q", v, got, want)
		}
		releaseContext(c)
		s.Release()
	}
}

// TestJSONFastPathMapAny checks byte-identity of the map[string]any
// primitive fast-path against stdlib encoding/json for safe inputs.
func TestJSONFastPathMapAny(t *testing.T) {
	cases := []map[string]any{
		{},
		{"status": "ok"},
		{"ok": true, "count": int64(42), "name": "alice"},
		{"n": nil, "s": "str", "b": false, "i": int64(-7), "u": uint32(1000)},
	}
	for _, m := range cases {
		s, rw := newTestStream("GET", "/test")
		c := acquireContext(s)
		if err := c.JSON(200, m); err != nil {
			t.Fatalf("JSON(%v): %v", m, err)
		}
		got := string(rw.body)
		want, _ := stdlibJSONEncode(m)
		if got != want {
			t.Fatalf("JSON(%v): got %q, want %q", m, got, want)
		}
		releaseContext(c)
		s.Release()
	}
}

// TestJSONFastPathMapString checks byte-identity of the map[string]string
// fast-path against stdlib encoding/json. Any drift here is a bug —
// the fast path exists to save allocations, not to produce different
// output.
func TestJSONFastPathMapString(t *testing.T) {
	cases := []map[string]string{
		{},
		{"status": "ok"},
		{"a": "1", "b": "2", "c": "3"},
		{"message": "hello world"},
		{"key": "value with spaces"},
	}
	for _, m := range cases {
		s, _ := newTestStream("GET", "/test")
		c := acquireContext(s)
		if err := c.JSON(200, m); err != nil {
			t.Fatalf("JSON(%v): %v", m, err)
		}
		got := string(s.ResponseWriter.(*mockResponseWriter).body)

		want, _ := stdlibJSONEncode(m)
		if got != want {
			t.Fatalf("JSON(%v): got %q, want %q", m, got, want)
		}
		releaseContext(c)
		s.Release()
	}
}

func stdlibJSONEncode(v any) (string, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return "", err
	}
	out := b.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return string(out), nil
}

// ---- from flush_empty_content_type_1155_test.go ----

// celeris#1155: FlushResponse read an empty captured Content-Type as "this was
// a NoContent response" and sent a buffered Blob(code, "", body) with no body.
// c.Blob(200, "", data) is what Adapt and AdaptFunc write for a net/http
// handler that sets no Content-Type, so it was lost behind any middleware that
// buffers.

func TestFlushResponseKeepsBodyWithEmptyContentType1155(t *testing.T) {
	for _, tc := range []struct {
		name       string
		write      func(c *Context) error
		wantStatus int
		wantBody   string
		wantCT     string // the captured Content-Type the flush replays
	}{
		{"blob-with-type", func(c *Context) error { return c.Blob(200, "text/plain", []byte("BLOB")) }, 200, "BLOB", "text/plain"},
		{"blob-empty-type", func(c *Context) error { return c.Blob(200, "", []byte("BLOB")) }, 200, "BLOB", ""},
		{"blob-empty-type-201", func(c *Context) error { return c.Blob(201, "", []byte("made")) }, 201, "made", ""},
		{"blob-empty-type-one-byte", func(c *Context) error { return c.Blob(200, "", []byte("x")) }, 200, "x", ""},
		// A response with no body at all stays bodyless.
		{"nocontent", func(c *Context) error { return c.NoContent(204) }, 204, "", ""},
		{"nocontent-200", func(c *Context) error { return c.NoContent(200) }, 200, "", ""},
		{"blob-empty-type-empty-body", func(c *Context) error { return c.Blob(200, "", nil) }, 200, "", ""},
		{"blob-with-type-empty-body", func(c *Context) error { return c.Blob(200, "text/plain", nil) }, 200, "", "text/plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, rw := newTestStream("GET", "/x")
			defer s.Release()
			c := acquireContext(s)
			defer releaseContext(c)

			c.BufferResponse()
			if err := tc.write(c); err != nil {
				t.Fatal(err)
			}
			if c.IsWritten() {
				t.Fatal("the response reached the wire before FlushResponse")
			}
			if err := c.FlushResponse(); err != nil {
				t.Fatal(err)
			}
			if rw.status != tc.wantStatus || string(rw.body) != tc.wantBody {
				t.Fatalf("wire = %d %q, want %d %q", rw.status, rw.body, tc.wantStatus, tc.wantBody)
			}
			var ct string
			for _, h := range rw.headers {
				if h[0] == "content-type" {
					ct = h[1]
				}
			}
			if ct != tc.wantCT {
				t.Fatalf("content-type on the wire = %q, want %q", ct, tc.wantCT)
			}
		})
	}
}

// Nested BufferResponse layers: the body survives the inner flush (a depth
// decrement) and the outer one (the write).
func TestFlushResponseNestedKeepsBodyWithEmptyContentType1155(t *testing.T) {
	s, rw := newTestStream("GET", "/x")
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)

	c.BufferResponse()
	c.BufferResponse()
	if err := c.Blob(200, "", []byte("nested")); err != nil {
		t.Fatal(err)
	}
	if err := c.FlushResponse(); err != nil {
		t.Fatal(err)
	}
	if c.IsWritten() {
		t.Fatal("the inner FlushResponse wrote")
	}
	if err := c.FlushResponse(); err != nil {
		t.Fatal(err)
	}
	if rw.status != 200 || string(rw.body) != "nested" {
		t.Fatalf("wire = %d %q, want 200 \"nested\"", rw.status, rw.body)
	}
}

// ---- from flush_response_empty_test.go ----

var errKept = errors.New("kept")

// TestOnErrorAnswerAfterAFlushWithNothingBuffered pins the answer of a custom
// OnError handler behind a middleware that buffers, finds nothing to send and
// flushes (cache, etag, idempotency, singleflight): it reaches the wire.
func TestOnErrorAnswerAfterAFlushWithNothingBuffered(t *testing.T) {
	buffering := func(c *Context) error {
		c.BufferResponse()
		err := c.Next()
		if ferr := c.FlushResponse(); ferr != nil && err == nil {
			return ferr
		}
		return err
	}
	s := New(Config{Engine: Std})
	s.OnError(func(c *Context, err error) {
		if errors.Is(err, errKept) {
			if got := string(c.ResponseBody()); got != "problem" {
				t.Errorf("/kept: ResponseBody %q in OnError, want %q", got, "problem")
			}
			_ = c.FlushResponse()
			return
		}
		_ = c.String(418, "custom: %s", err.Error())
	})
	s.GET("/one", func(*Context) error { return errors.New("broke") }).Use(buffering)
	s.GET("/two", func(*Context) error { return errors.New("broke") }).Use(buffering, buffering)
	// A response the handler buffered and nothing flushed stays for the
	// OnError handler to send or read.
	s.GET("/kept", func(c *Context) error {
		if err := c.String(409, "problem"); err != nil {
			return err
		}
		return errKept
	}).Use(func(c *Context) error {
		c.BufferResponse()
		return c.Next()
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })

	client := &http.Client{Timeout: 5 * time.Second}
	for path, want := range map[string]struct {
		status int
		body   string
	}{"/one": {418, "custom: broke"}, "/two": {418, "custom: broke"}, "/kept": {409, "problem"}} {
		resp, err := client.Get("http://" + ln.Addr().String() + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != want.status || string(body) != want.body {
			t.Errorf("%s: status %d body %q err %v, want %d %q", path, resp.StatusCode, body, err, want.status, want.body)
		}
	}
}
